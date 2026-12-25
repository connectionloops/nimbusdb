package app

import (
	"NimbusDb/configurations"
	"NimbusDb/internal/s3fake"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// testWait is how long a test waits for something that should happen at once.
// It is only reached when a test fails.
const testWait = 10 * time.Second

// okBody is the body of a successful write.
const okBody = `{"error":"","status":200}`

// TestMain keeps the log of the code under test out of the test output.
func TestMain(m *testing.M) {
	quietLog()
	os.Exit(m.Run())
}

// quietLog discards the log but keeps the level at debug, so that every log statement runs.
func quietLog() {
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	log.Logger = zerolog.New(io.Discard)
}

// startNATS runs a NATS server inside the test process. Port 0 picks a free port.
func startNATS(t *testing.T, port int, opts *natsserver.Options) *natsserver.Server {
	t.Helper()
	opts.Host = "127.0.0.1"
	opts.Port = port
	if port == 0 {
		opts.Port = natsserver.RANDOM_PORT
	}
	opts.NoLog = true
	opts.NoSigs = true
	server, err := natsserver.NewServer(opts)
	if err != nil {
		t.Fatalf("failed to create NATS server: %v", err)
	}
	go server.Start()
	if !server.ReadyForConnections(testWait) {
		t.Fatal("NATS server did not start")
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	return server
}

// connect opens a client connection that is closed when the test ends.
func connect(t *testing.T, url string) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatalf("failed to connect to NATS: %v", err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// startS3 runs a fake S3 server with the bucket "bucket".
func startS3(t *testing.T) *s3fake.Server {
	t.Helper()
	fake := s3fake.New()
	t.Cleanup(fake.Close)
	fake.CreateBucket("bucket")
	return fake
}

// testConfig returns a configuration for the given NATS and S3 servers.
// The HTTP server gets a free port.
func testConfig(natsURL string, fake *s3fake.Server) *configurations.Config {
	cfg := &configurations.Config{ShardCount: 2, HealthPort: 0, LogLevel: "debug"}
	cfg.NATS.URL = natsURL
	cfg.NATS.SubjectPrefix = "nimbus"
	cfg.ShutdownTimeout = testWait
	cfg.Blob.Endpoint = fake.Endpoint()
	cfg.Blob.AccessKeyID = "test-key"
	cfg.Blob.SecretAccessKey = "test-secret"
	cfg.Db.WorkerCount = 4
	cfg.Db.WorkerQueueSize = 64
	cfg.Db.RequestTimeout = testWait
	return cfg
}

// environment is a running App with the servers it depends on and a client connection.
type environment struct {
	t      *testing.T
	nats   *natsserver.Server
	s3     *s3fake.Server
	cfg    *configurations.Config
	app    *App
	client *nats.Conn
}

// startApp starts NATS, S3 and an App. change may adjust the configuration first.
// The App is shut down when the test ends, unless the test has done so itself.
func startApp(t *testing.T, natsOptions *natsserver.Options, change func(cfg *configurations.Config), opts Options) *environment {
	t.Helper()
	env := &environment{t: t, nats: startNATS(t, 0, natsOptions), s3: startS3(t)}
	env.cfg = testConfig(env.nats.ClientURL(), env.s3)
	if change != nil {
		change(env.cfg)
	}
	app, err := New(t.Context(), env.cfg, opts)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	stopAtEnd(t, app)
	env.app = app
	env.client = connect(t, env.nats.ClientURL())
	return env
}

// stopAtEnd shuts the App down when the test ends, unless the test has done so itself.
// Afterwards no goroutine of the App is left that could write to the log of a later test.
func stopAtEnd(t *testing.T, app *App) {
	t.Helper()
	t.Cleanup(func() {
		if !app.stopping.Load() {
			_ = app.Shutdown()
		}
	})
}

// shardRequest builds a request for shard 0 of bucket "bucket". Its partition key
// belongs to shard 0 of the 2 shards of testConfig.
func shardRequest(operationType, fileName, body string) *nats.Msg {
	msg := nats.NewMsg("nimbus.shards.0.op")
	msg.Header.Set("type", operationType)
	msg.Header.Set("bucketName", "bucket")
	msg.Header.Set("fileName", fileName)
	msg.Header.Set("partitionKey", "tenant-8")
	msg.Data = []byte(body)
	return msg
}

// write sends a point write and returns status header and body of the reply.
func (env *environment) write(fileName, body string) (string, string) {
	env.t.Helper()
	return env.request(shardRequest("0", fileName, body))
}

// read sends a point read and returns status header and body of the reply.
func (env *environment) read(fileName string) (string, string) {
	env.t.Helper()
	return env.request(shardRequest("1", fileName, ""))
}

// request sends a message and returns status header and body of the reply.
func (env *environment) request(msg *nats.Msg) (string, string) {
	env.t.Helper()
	reply, err := env.client.RequestMsg(msg, testWait)
	if err != nil {
		env.t.Fatalf("request to %s failed: %v", msg.Subject, err)
	}
	return reply.Header.Get("nimbusStatus"), string(reply.Data)
}

// send sends a message without waiting and returns a function that waits for the reply.
func (env *environment) send(msg *nats.Msg) (await func() (string, string)) {
	env.t.Helper()
	msg.Reply = nats.NewInbox()
	inbox, err := env.client.SubscribeSync(msg.Reply)
	if err != nil {
		env.t.Fatalf("failed to subscribe to the reply inbox: %v", err)
	}
	if err := env.client.PublishMsg(msg); err != nil {
		env.t.Fatalf("failed to send: %v", err)
	}
	return func() (string, string) {
		env.t.Helper()
		reply, err := inbox.NextMsg(testWait)
		if err != nil {
			env.t.Fatalf("no reply: %v", err)
		}
		return reply.Header.Get("nimbusStatus"), string(reply.Data)
	}
}

// httpGet returns status and body of a GET on the HTTP server at the given address,
// or status 0 and the error text if there was no answer within testWait.
func httpGet(t *testing.T, address, path string) (int, string) {
	t.Helper()
	client := http.Client{Timeout: testWait}
	response, err := client.Get("http://" + dialAddress(t, address) + path)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// dialAddress turns the address a server listens on into one that reaches this very
// server. A server on all interfaces is dialled on the loopback address of the family
// it listens on: Go listens on "[::]", and another process may hold the same port
// number on an IPv4 address, in which case 127.0.0.1 would lead to that process.
func dialAddress(t *testing.T, address string) string {
	t.Helper()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("invalid address %q: %v", address, err)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip.To4() == nil && hasIPv6Loopback() {
			host = "::1"
		}
	}
	return net.JoinHostPort(host, port)
}

// hasIPv6Loopback reports whether this machine has the address ::1. Containers without
// IPv6 lack it, although a server on "[::]" still takes IPv4 connections there.
func hasIPv6Loopback() bool {
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

// eventually waits until the condition holds, checking it every few milliseconds.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// receive waits for a value on a channel and fails the test if none comes.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(testWait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// blockS3 makes object requests to the fake S3 server hang until the returned release
// function is called or the client gives up. entered gets a value for every such request.
func blockS3(t *testing.T, fake *s3fake.Server) (entered chan struct{}, release func()) {
	t.Helper()
	entered = make(chan struct{}, 10000)
	gate := make(chan struct{})
	fake.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("location") {
			return false
		}
		entered <- struct{}{}
		select {
		case <-gate:
			return false
		case <-r.Context().Done():
			return true
		}
	})
	opened := false
	release = func() {
		if !opened {
			opened = true
			close(gate)
		}
	}
	t.Cleanup(release)
	return entered, release
}
