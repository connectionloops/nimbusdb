package harness

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// replyTimeout is how long a test waits for a reply. It is longer than the default requestTimeout of the server (10s),
// so a missing reply is always the server's fault.
const replyTimeout = 20 * time.Second

// DB is a client of one NimbusDb, together with direct access to the storage and the HTTP endpoints behind it.
type DB struct {
	Endpoints
	// Conn is the NATS connection of the client. It reconnects forever.
	Conn *nats.Conn
	// Storage talks to the object storage directly, bypassing NimbusDb.
	Storage *Storage
	// HTTP talks to the health, readiness and metrics endpoints.
	HTTP *HTTP
	// Shards is the shard count the server reported.
	Shards int

	// prefix starts every key that the client sends, see NewRange. It is empty for the only user of a bucket.
	prefix string
	// t is the test that owns the client.
	t testing.TB
}

// OpenShared connects to the stack that is already running. All tests use its one bucket at the same time, so the client
// has a range of keys of its own, see NewRange.
//
// params:
//   - t: The running test. The connection closes when it ends.
//
// return:
//   - *DB: A client that is ready to use.
func OpenShared(t testing.TB) *DB {
	t.Helper()
	return Connect(t, SharedStack()).NewRange()
}

// Connect connects to a NimbusDb and asks it for its shard count.
//
// params:
//   - t: The running test. The connection closes when it ends.
//   - endpoints: Where NimbusDb and its surroundings are.
//
// return:
//   - *DB: A client that is ready to use.
func Connect(t testing.TB, endpoints Endpoints) *DB {
	t.Helper()
	db := &DB{
		Endpoints: endpoints,
		Conn:      Dial(t, endpoints),
		Storage:   newStorage(t, endpoints),
		HTTP:      &HTTP{BaseURL: endpoints.HTTPURL, t: t},
		t:         t,
	}
	db.Shards = db.ShardCount()
	return db
}

// Dial opens a plain NATS connection that survives any outage of the server.
//
// params:
//   - t: The running test. The connection closes when it ends.
//   - endpoints: Where NATS is and how to log in.
//
// return:
//   - *nats.Conn: The open connection.
func Dial(t testing.TB, endpoints Endpoints) *nats.Conn {
	t.Helper()
	conn, err := dial(endpoints)
	if err != nil {
		t.Fatalf("connect to NATS at %s: %v", endpoints.NATSURL, err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// dial connects with the options every test connection uses.
func dial(endpoints Endpoints) (*nats.Conn, error) {
	options := []nats.Option{
		nats.Name("nimbusdb-e2e"), nats.MaxReconnects(-1), nats.IgnoreAuthErrorAbort(),
		nats.ReconnectWait(100 * time.Millisecond), nats.Timeout(5 * time.Second),
		nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}),
	}
	if endpoints.NATSCreds != "" {
		options = append(options, nats.UserCredentialBytes([]byte(endpoints.NATSCreds)))
	}
	return nats.Connect(endpoints.NATSURL, options...)
}

// For returns a client that reports to another test, usually a subtest. It shares the connections.
//
// params:
//   - t: The test that should fail when an assertion fails.
//
// return:
//   - *DB: The same client bound to t.
func (db *DB) For(t testing.TB) *DB {
	bound := *db
	bound.t = t
	bound.Storage = db.Storage.forTest(t)
	bound.HTTP = &HTTP{BaseURL: db.HTTP.BaseURL, t: t}
	return &bound
}

// Write stores an object through NimbusDb.
//
// params:
//   - key: The key of the object.
//   - body: The bytes to store.
//   - options: Changes to the plain request.
//
// return:
//   - *Reply: The answer.
func (db *DB) Write(key string, body []byte, options ...Option) *Reply {
	return db.Send(db.WriteRequest(key, body, options...))
}

// Read fetches an object through NimbusDb.
//
// params:
//   - key: The key of the object.
//   - options: Changes to the plain request.
//
// return:
//   - *Reply: The answer.
func (db *DB) Read(key string, options ...Option) *Reply {
	return db.Send(db.ReadRequest(key, options...))
}

// Send sends any request, waits for its reply and checks the rules that hold for every reply.
//
// params:
//   - msg: The request.
//
// return:
//   - *Reply: The answer, or the reason there is none.
func (db *DB) Send(msg *nats.Msg) *Reply {
	reply := &Reply{t: db.t, about: describe(msg)}
	started := time.Now()
	answer, err := db.Conn.RequestMsg(msg, replyTimeout)
	reply.Elapsed = time.Since(started)
	if err != nil {
		reply.Err = err
		return reply
	}
	reply.Body = answer.Data
	reply.Status, reply.Err = ParseReply(answer)
	return reply
}

// RawRequest sends a request over a plain connection without a login and returns the reply as it came, headers
// included. Client libraries hide the exact bytes.
//
// params:
//   - msg: The request.
//
// return:
//   - headerSize: The length of the header block as announced by NATS.
//   - reply: Header block and body.
func (db *DB) RawRequest(msg *nats.Msg) (headerSize int, reply string) {
	db.t.Helper()
	headerSize, reply, err := rawRequest(db.NATSURL, msg)
	if err != nil {
		db.t.Fatalf("raw request to %s: %v", msg.Subject, err)
	}
	return headerSize, reply
}

// ShardCount asks the server how many shards it has and fails the test when the answer breaks the contract.
//
// return:
//   - int: The number of shards.
func (db *DB) ShardCount() int {
	db.t.Helper()
	reply := db.Send(&nats.Msg{Subject: db.SubjectPrefix + ".config.getShardCount"})
	if reply.Err != nil || reply.Status != OK {
		db.t.Fatalf("getShardCount: status %d, body %s, error %v", reply.Status, Preview(reply.Body), reply.Err)
	}
	count, err := ParseShardCount(reply.Body)
	if err != nil {
		db.t.Fatalf("getShardCount: %v", err)
	}
	return count
}

// NewRange returns a client with a range of keys that nobody else uses. A prefix does that: the methods of the client and of
// its Storage put it in front of every key, so a test need not know about it. The options of a request don't. Whatever
// they set is sent as it is. The objects disappear when the test ends.
//
// return:
//   - *DB: The new client. It shares the connections.
func (db *DB) NewRange() *DB {
	db.t.Helper()
	ranged := db.For(db.t)
	ranged.prefix = fmt.Sprintf("%08x/", rand.Uint32())
	ranged.Storage.prefix = ranged.prefix
	db.t.Cleanup(ranged.Storage.removeRange)
	return ranged
}

// Key returns the partition key that is sent for a key of the test. Only tests that set the header themselves need it.
//
// params:
//   - key: The key as the test knows it. One leading slash stays in front.
//
// return:
//   - string: The key with the prefix of the client.
func (db *DB) Key(key string) string {
	if rest, slash := strings.CutPrefix(key, "/"); slash {
		return "/" + db.prefix + rest
	}
	return db.prefix + key
}

// describe names a request in failure messages.
func describe(msg *nats.Msg) string {
	return fmt.Sprintf("%s type=%q key=%.80q overwrite=%q (%d bytes)", msg.Subject,
		msg.Header["type"], msg.Header["partitionKey"], msg.Header["overwrite"], len(msg.Data))
}

// RandomBytes returns bytes that no encoding, trimming or parsing survives unnoticed.
//
// params:
//   - size: How many bytes to make.
//
// return:
//   - []byte: The random bytes.
func RandomBytes(size int) []byte {
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(rand.Uint32())
	}
	return body
}
