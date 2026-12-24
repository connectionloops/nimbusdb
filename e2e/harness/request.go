package harness

import (
	"fmt"
	"strconv"

	"github.com/nats-io/nats.go"
)

// Option changes one detail of a request before it is sent.
type Option func(db *DB, msg *nats.Msg)

// OnShard sends the request to one shard. Without it, requests take turns over all shards.
//
// params:
//   - shard: The shard id, starting at 0.
//
// return:
//   - Option: The change to apply to the request.
func OnShard(shard int) Option {
	return func(db *DB, msg *nats.Msg) { msg.Subject = db.ShardSubject(shard) }
}

// Overwrite sets the overwrite header to any text, valid or not.
//
// params:
//   - value: The raw header value.
//
// return:
//   - Option: The change to apply to the request.
func Overwrite(value string) Option { return With("overwrite", value) }

// CreateOnly asks for a write that fails when the object already exists.
//
// return:
//   - Option: The change to apply to the request.
func CreateOnly() Option { return Overwrite("false") }

// With sets a request header, keeping the exact spelling of its name.
//
// params:
//   - name: The header name.
//   - value: The header value.
//
// return:
//   - Option: The change to apply to the request.
func With(name, value string) Option {
	return func(_ *DB, msg *nats.Msg) { msg.Header[name] = []string{value} }
}

// Repeated sends a header several times, in this order.
//
// params:
//   - name: The header name.
//   - values: The values.
//
// return:
//   - Option: The change to apply to the request.
func Repeated(name string, values ...string) Option {
	return func(_ *DB, msg *nats.Msg) { msg.Header[name] = values }
}

// Renamed sends a header with its value under another name.
//
// params:
//   - name: The name it normally has.
//   - other: The name to send.
//
// return:
//   - Option: The change to apply to the request.
func Renamed(name, other string) Option {
	return func(_ *DB, msg *nats.Msg) {
		msg.Header[other] = msg.Header[name]
		delete(msg.Header, name)
	}
}

// Without removes a request header.
//
// params:
//   - name: The header name.
//
// return:
//   - Option: The change to apply to the request.
func Without(name string) Option {
	return func(_ *DB, msg *nats.Msg) { delete(msg.Header, name) }
}

// ShardSubject returns the subject of one shard.
//
// params:
//   - shard: The shard id.
//
// return:
//   - string: The subject {prefix}.shards.{id}.op.
func (db *DB) ShardSubject(shard int) string {
	return fmt.Sprintf("%s.shards.%s.op", db.SubjectPrefix, strconv.Itoa(shard))
}

// WriteRequest builds a write without sending it.
//
// params:
//   - bucket: The bucketName header.
//   - file: The fileName header.
//   - body: The bytes to store.
//   - options: Changes to the plain request.
//
// return:
//   - *nats.Msg: The request message.
func (db *DB) WriteRequest(bucket, file string, body []byte, options ...Option) *nats.Msg {
	return db.request(TypeWrite, bucket, file, body, options)
}

// ReadRequest builds a read without sending it.
//
// params:
//   - bucket: The bucketName header.
//   - file: The fileName header.
//   - options: Changes to the plain request.
//
// return:
//   - *nats.Msg: The request message.
func (db *DB) ReadRequest(bucket, file string, options ...Option) *nats.Msg {
	return db.request(TypeRead, bucket, file, nil, options)
}

// request builds one operation. Header names are set directly because nats.Header is case-sensitive and so is the
// contract.
func (db *DB) request(kind, bucket, file string, body []byte, options []Option) *nats.Msg {
	msg := &nats.Msg{
		Subject: db.ShardSubject(db.nextShard()),
		Header:  nats.Header{"type": {kind}, "bucketName": {bucket}, "fileName": {file}},
		Data:    body,
	}
	for _, option := range options {
		option(db, msg)
	}
	return msg
}

// headerSize returns how many bytes the headers of a message take on the wire. NATS counts them as payload.
func headerSize(header nats.Header) int {
	size := len("NATS/1.0\r\n") + len("\r\n")
	for name, values := range header {
		for _, value := range values {
			size += len(name) + len(": ") + len(value) + len("\r\n")
		}
	}
	return size
}

// LargestWrite returns how many bytes a write of this object can carry before NATS refuses the message.
//
// params:
//   - bucket: The bucket of the write.
//   - file: The object of the write.
//
// return:
//   - int: The maximum body size in bytes.
func (db *DB) LargestWrite(bucket, file string) int {
	return int(db.Conn.MaxPayload()) - headerSize(db.WriteRequest(bucket, file, nil).Header)
}
