package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"NimbusDb/metrics"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// startNATS runs a NATS server inside the test process on a free port.
func startNATS(t testing.TB, opts *natsserver.Options) *natsserver.Server {
	t.Helper()
	opts.Host = "127.0.0.1"
	opts.Port = natsserver.RANDOM_PORT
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

// connect opens a NATS connection that is closed when the test ends.
func connect(t testing.TB, url string, opts ...nats.Option) *nats.Conn {
	t.Helper()
	// Without an error handler nats.go prints asynchronous errors to stderr.
	opts = append(opts, nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}))
	nc, err := nats.Connect(url, opts...)
	if err != nil {
		t.Fatalf("failed to connect to NATS: %v", err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// fakeStore is an in-memory Store. Its hook lets a test block, fail or panic single calls.
type fakeStore struct {
	// mu guards the fields below.
	mu sync.Mutex
	// objects maps "bucket/file" to content.
	objects map[string][]byte
	// attempts maps "bucket/file" to the attempt id the object was created with.
	attempts map[string]string
	// etags maps "bucket/file" to the etag of the object. Every write gives a new one.
	etags map[string]string
	// stored counts the writes that were carried out. The etags are made from it.
	stored int
	// calls lists every call in the order they began, as "operation bucket/file".
	calls []string
	// active counts the running calls per "bucket/file".
	active map[string]int
	// overlaps counts calls that began while another call for the same object ran.
	overlaps int
	// running and maxRunning count calls for all objects together.
	running, maxRunning int
	// writes lists every completed write in order, as "bucket/file=content".
	writes []string
	// lastMaxSize is the size limit of the latest Read.
	lastMaxSize int64
	// hook, if set, runs at the start of every call, outside the lock.
	// A non-nil error is returned as the result of the call.
	hook func(ctx context.Context, operation, bucketName, fileName string) error
	// lose, if set, selects calls that are carried out although the caller gets
	// blob.ErrUnavailable: the answer of the object store was lost on the way.
	lose func(operation, key string) bool
	// repeat, if set, selects calls of Create that are carried out twice, as if a proxy
	// had sent the request again: the caller gets the result of the second time.
	repeat func(key string) bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		objects: make(map[string][]byte), attempts: make(map[string]string), etags: make(map[string]string),
		active: make(map[string]int),
	}
}

// begin records the start of a call and runs the hook.
func (f *fakeStore) begin(ctx context.Context, operation, bucketName, fileName string) error {
	key := bucketName + "/" + fileName
	f.mu.Lock()
	f.calls = append(f.calls, operation+" "+key)
	if f.active[key] > 0 {
		f.overlaps++
	}
	f.active[key]++
	f.running++
	f.maxRunning = max(f.maxRunning, f.running)
	hook := f.hook
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		f.active[key]--
		f.running--
		f.mu.Unlock()
	}()
	if hook != nil {
		return hook(ctx, operation, bucketName, fileName)
	}
	return nil
}

func (f *fakeStore) Read(ctx context.Context, bucketName, fileName string, maxSize int64) ([]byte, error) {
	if err := f.begin(ctx, "read", bucketName, fileName); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastMaxSize = maxSize
	data, ok := f.objects[bucketName+"/"+fileName]
	if !ok {
		return nil, fmt.Errorf("%w: fake", blob.ErrNotFound)
	}
	if int64(len(data)) > maxSize {
		return nil, fmt.Errorf("%w: fake", blob.ErrTooLarge)
	}
	return data, nil
}

func (f *fakeStore) ReadWithETag(ctx context.Context, bucketName, fileName string, maxSize int64) ([]byte, string, error) {
	data, err := f.Read(ctx, bucketName, fileName, maxSize)
	if err != nil {
		return nil, "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return data, f.etags[bucketName+"/"+fileName], nil
}

func (f *fakeStore) Head(ctx context.Context, bucketName, fileName string) (string, error) {
	if err := f.begin(ctx, "head", bucketName, fileName); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.objects[bucketName+"/"+fileName]; !exists {
		return "", fmt.Errorf("%w: fake", blob.ErrNotFound)
	}
	return f.attempts[bucketName+"/"+fileName], nil
}

func (f *fakeStore) Create(ctx context.Context, bucketName, fileName string, data []byte, attempt string) error {
	if err := f.begin(ctx, "create", bucketName, fileName); err != nil {
		return err
	}
	key := bucketName + "/" + fileName
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.repeat != nil && f.repeat(key) {
		f.createLocked(key, data, attempt)
	}
	if !f.createLocked(key, data, attempt) {
		return fmt.Errorf("%w: fake", blob.ErrAlreadyExists)
	}
	return f.answer("create", key)
}

// createLocked stores an object unless it exists, and reports whether it did.
// The caller holds the lock.
func (f *fakeStore) createLocked(key string, data []byte, attempt string) bool {
	if _, exists := f.objects[key]; exists {
		return false
	}
	f.storeLocked(key, data)
	f.attempts[key] = attempt
	return true
}

// storeLocked stores an object and gives it a new etag. The caller holds the lock.
func (f *fakeStore) storeLocked(key string, data []byte) {
	f.stored++
	f.objects[key] = data
	f.etags[key] = fmt.Sprintf("etag-%d", f.stored)
	delete(f.attempts, key)
	f.writes = append(f.writes, key+"="+string(data))
}

func (f *fakeStore) Replace(ctx context.Context, bucketName, fileName string, data []byte, etag string) (string, error) {
	if err := f.begin(ctx, "replace", bucketName, fileName); err != nil {
		return "", err
	}
	key := bucketName + "/" + fileName
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.etags[key] != etag {
		return "", fmt.Errorf("%w: fake has etag %q, not %q", blob.ErrAlreadyExists, f.etags[key], etag)
	}
	f.storeLocked(key, data)
	return f.etags[key], f.answer("replace", key)
}

func (f *fakeStore) Write(ctx context.Context, bucketName, fileName string, data []byte) error {
	if err := f.begin(ctx, "write", bucketName, fileName); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.storeLocked(bucketName+"/"+fileName, data)
	return f.answer("write", bucketName+"/"+fileName)
}

func (f *fakeStore) WriteIfAbsent(ctx context.Context, bucketName, fileName string, data []byte) error {
	if err := f.begin(ctx, "write_if_absent", bucketName, fileName); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.createLocked(bucketName+"/"+fileName, data, "") {
		return fmt.Errorf("%w: fake", blob.ErrAlreadyExists)
	}
	return f.answer("write_if_absent", bucketName+"/"+fileName)
}

// answer returns the result of a call that was carried out: nil, or
// blob.ErrUnavailable if the test wants the answer to be lost. The caller holds the lock.
func (f *fakeStore) answer(operation, key string) error {
	if f.lose != nil && f.lose(operation, key) {
		return fmt.Errorf("%w: fake lost the answer", blob.ErrUnavailable)
	}
	return nil
}

// loseAnswers makes the calls that match lose their answer from now on.
func (f *fakeStore) loseAnswers(lose func(operation, key string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lose = lose
}

// put stores an object directly, as somebody else with access to the bucket would.
func (f *fakeStore) put(key, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.storeLocked(key, []byte(data))
	f.writes = f.writes[:len(f.writes)-1]
}

// remove deletes an object directly.
func (f *fakeStore) remove(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	delete(f.etags, key)
	delete(f.attempts, key)
}

// clearCalls forgets the calls made so far.
func (f *fakeStore) clearCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// repeatCreates makes the selected calls of Create happen twice from now on.
func (f *fakeStore) repeatCreates(repeat func(key string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repeat = repeat
}

// count returns how many calls of an operation were made for "bucket/file".
func (f *fakeStore) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, made := range f.calls {
		if made == call {
			total++
		}
	}
	return total
}

// setHook installs the hook for all following calls.
func (f *fakeStore) setHook(hook func(ctx context.Context, operation, bucketName, fileName string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = hook
}

// callList returns a copy of the calls made so far.
func (f *fakeStore) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// writeList returns a copy of the completed writes.
func (f *fakeStore) writeList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

// blockCalls makes every following call report its "operation bucket/file" on entered
// and then wait until release is closed. The context is ignored on purpose.
func (f *fakeStore) blockCalls() (entered chan string, release chan struct{}) {
	entered, release = make(chan string, 1000), make(chan struct{})
	f.setHook(func(_ context.Context, operation, bucketName, fileName string) error {
		entered <- operation + " " + bucketName + "/" + fileName
		<-release
		return nil
	})
	return entered, release
}

// object returns the content stored under "bucket/file".
func (f *fakeStore) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[key]
	return data, ok
}

// harness is a started Server with everything a test needs to talk to it.
type harness struct {
	t       testing.TB
	cfg     *configurations.Config
	natsURL string
	server  *Server
	store   *fakeStore
	metrics *metrics.Metrics
	// client is the connection tests send requests with. The Server has its own.
	client *nats.Conn
	// stopped is true once the test has shut the Server down itself.
	stopped bool
}

// testConfig returns a small configuration: 1 shard, 4 workers. With one shard every
// object belongs to shard 0, and NATS delivers all requests of a test in the order in
// which they were sent.
func testConfig() *configurations.Config {
	cfg := &configurations.Config{ShardCount: 1}
	cfg.NATS.SubjectPrefix = "nimbus"
	cfg.ShutdownTimeout = testWait
	cfg.Db.WorkerCount = 4
	cfg.Db.WorkerQueueSize = 16
	cfg.Db.RequestTimeout = testWait
	cfg.Db.LineReaders = 2
	cfg.Db.MaxConcurrentReads = 4
	cfg.Db.PointCacheMb = 1
	cfg.Db.ManifestCacheMb = 1
	return cfg
}

// allShards returns the state of a node that serves every shard of the configuration.
func allShards(cfg *configurations.Config) *configurations.State {
	shardIDs := make([]uint16, cfg.ShardCount)
	for i := range shardIDs {
		shardIDs[i] = uint16(i)
	}
	return configurations.NewState(shardIDs)
}

// newHarness creates a Server on a fresh NATS server without starting it.
// change may adjust the configuration first.
func newHarness(t testing.TB, change func(cfg *configurations.Config)) *harness {
	t.Helper()
	natsURL := startNATS(t, &natsserver.Options{}).ClientURL()
	return newHarnessOn(t, natsURL, change)
}

// newHarnessOn is newHarness for an existing NATS server.
func newHarnessOn(t testing.TB, natsURL string, change func(cfg *configurations.Config)) *harness {
	t.Helper()
	cfg := testConfig()
	if change != nil {
		change(cfg)
	}
	h := &harness{t: t, cfg: cfg, natsURL: natsURL, store: newFakeStore(), client: connect(t, natsURL)}
	h.metrics = metrics.New(metrics.BuildInfo{})

	server, err := NewServer(cfg, connect(t, natsURL), h.store, h.metrics, allShards(cfg))
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	h.server = server
	// Tests of failing writes should not wait between the tries
	server.writeRetryPause = 0
	return h
}

// start starts the Server and stops it again when the test ends.
func (h *harness) start() *harness {
	h.t.Helper()
	if err := h.server.Start(); err != nil {
		h.t.Fatalf("Start failed: %v", err)
	}
	h.t.Cleanup(func() {
		if !h.stopped {
			h.shutdown()
		}
	})
	return h
}

// shutdown stops the Server and fails the test if that does not work.
func (h *harness) shutdown() {
	h.t.Helper()
	h.stopped = true
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if err := h.server.Shutdown(ctx); err != nil {
		h.t.Errorf("Shutdown failed: %v", err)
	}
}

// startHarness is newHarness followed by start.
func startHarness(t testing.TB, change func(cfg *configurations.Config)) *harness {
	t.Helper()
	return newHarness(t, change).start()
}

// shardRequest builds a request message for shard 0. headers are name, value pairs.
func shardRequest(body string, headers ...string) *nats.Msg {
	msg := nats.NewMsg("nimbus.shards.0.op")
	msg.Data = []byte(body)
	for i := 0; i+1 < len(headers); i += 2 {
		msg.Header.Set(headers[i], headers[i+1])
	}
	return msg
}

// writeRequest builds a point write for shard 0.
func writeRequest(fileName, body string, headers ...string) *nats.Msg {
	return shardRequest(body, append([]string{"type", "0", "bucketName", "bucket", "fileName", fileName}, headers...)...)
}

// readRequest builds a point read for shard 0.
func readRequest(fileName string) *nats.Msg {
	return shardRequest("", "type", "1", "bucketName", "bucket", "fileName", fileName)
}

// request sends a message and waits for the reply.
func (h *harness) request(msg *nats.Msg) *nats.Msg {
	h.t.Helper()
	reply, err := h.client.RequestMsg(msg, testWait)
	if err != nil {
		h.t.Fatalf("request to %s failed: %v", msg.Subject, err)
	}
	return reply
}

// send sends a message without waiting and returns a function that waits for the reply.
// Messages sent this way reach the Server in the order of the send calls.
func (h *harness) send(msg *nats.Msg) (await func() *nats.Msg) {
	h.t.Helper()
	msg.Reply = nats.NewInbox()
	inbox, err := h.client.SubscribeSync(msg.Reply)
	if err != nil {
		h.t.Fatalf("failed to subscribe to the reply inbox: %v", err)
	}
	if err := h.client.PublishMsg(msg); err != nil {
		h.t.Fatalf("failed to send to %s: %v", msg.Subject, err)
	}
	return func() *nats.Msg {
		h.t.Helper()
		reply, err := inbox.NextMsg(testWait)
		if err != nil {
			h.t.Fatalf("no reply from %s: %v", msg.Subject, err)
		}
		return reply
	}
}

// delivered returns once the Server has finished the callbacks of every message sent to
// shard 0 before. It sends an invalid request, which is answered in the callback, and
// callbacks of one subscription run one after the other.
func (h *harness) delivered() {
	h.t.Helper()
	assertReply(h.t, h.request(shardRequest("")), ErrorCodeBadRequest, "")
}

// assertReply checks the status header of a reply. For failures it also checks the JSON
// body; wantBody is compared with the body of a success unless it is "".
func assertReply(t testing.TB, reply *nats.Msg, wantStatus int, wantBody string) {
	t.Helper()
	if got := reply.Header.Get(StatusHeader); got != fmt.Sprint(wantStatus) {
		t.Fatalf("%s header = %q, want %d (body %q)", StatusHeader, got, wantStatus, reply.Data)
	}
	if wantStatus != SuccessCode {
		prefix, suffix := `{"error":"`, fmt.Sprintf(`","status":%d}`, wantStatus)
		body := string(reply.Data)
		if !strings.HasPrefix(body, prefix) || !strings.HasSuffix(body, suffix) || len(body) == len(prefix)+len(suffix) {
			t.Fatalf("body = %q, want a JSON error with a text and status %d", body, wantStatus)
		}
		return
	}
	if wantBody != "" && string(reply.Data) != wantBody {
		t.Fatalf("body = %q, want %q", reply.Data, wantBody)
	}
}

// okBody is the body of a successful write.
const okBody = `{"error":"","status":200}`

// metricLine reports whether the metrics contain the given line of the text format.
func metricLine(m *metrics.Metrics, line string) bool {
	recorder := httptest.NewRecorder()
	m.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return strings.Contains("\n"+recorder.Body.String(), "\n"+line+"\n")
}

// assertMetric fails the test if the metrics do not contain the line.
func assertMetric(t testing.TB, m *metrics.Metrics, line string) {
	t.Helper()
	if !metricLine(m, line) {
		t.Errorf("metrics have no line %q", line)
	}
}

// receive waits for a value on a channel and fails the test if none comes.
func receive[T any](t testing.TB, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(testWait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// lockedBuffer is a bytes.Buffer that several goroutines may write to.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// captureLog collects the log until the test ends. Call it before anything that logs
// is started, so that the logger is not replaced under running goroutines.
func captureLog(t testing.TB) *lockedBuffer {
	t.Helper()
	logged := &lockedBuffer{}
	previous := log.Logger
	log.Logger = zerolog.New(logged)
	t.Cleanup(func() { log.Logger = previous })
	return logged
}

// eventually waits until the condition holds, checking it every millisecond.
func eventually(t testing.TB, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// fakeClock is a clock that only moves when a test says so.
type fakeClock struct {
	mu      sync.Mutex
	current time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(d)
}
