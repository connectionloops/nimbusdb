package db

import (
	"NimbusDb/blob"
	"NimbusDb/cache"
	"NimbusDb/configurations"
	"context"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// nopStore is a Store that costs nothing, so the benchmarks measure NimbusDb alone.
type nopStore struct {
	// data is what every Read returns.
	data []byte
	// lineLength is the number of objects every line has.
	lineLength int
	// slow makes every Read take a random time between 0.5 and 5 ms, as an object
	// store on a network does.
	slow bool
}

// Read returns the data for every point object and for the line objects up to lineLength.
func (s nopStore) Read(_ context.Context, _, fileName string, _ int64) ([]byte, error) {
	if !strings.HasSuffix(fileName, pointFile) {
		position, _ := strconv.Atoi(fileName[len(fileName)-len("0000000001.bin") : len(fileName)-len(".bin")])
		if position > s.lineLength {
			return nil, blob.ErrNotFound
		}
	}
	if s.slow {
		time.Sleep(500*time.Microsecond + rand.N(4500*time.Microsecond))
	}
	return s.data, nil
}
func (nopStore) Write(context.Context, string, string, []byte) error          { return nil }
func (nopStore) WriteIfAbsent(context.Context, string, string, []byte) error  { return nil }
func (nopStore) Create(context.Context, string, string, []byte, string) error { return nil }
func (nopStore) Head(context.Context, string, string) (string, error) {
	return "", blob.ErrNotFound
}
func (s nopStore) ReadWithETag(context.Context, string, string, int64) ([]byte, string, error) {
	return nil, "", blob.ErrNotFound
}
func (nopStore) Replace(context.Context, string, string, []byte, string) (string, error) {
	return "", nil
}

// benchmarkServer returns a Server with a no-op store. It is not started: the
// benchmarks call the steps of the request path themselves.
func benchmarkServer(b *testing.B) *Server {
	b.Helper()
	h := newHarness(b, nil)
	h.server.store = nopStore{data: make([]byte, 1024)}
	return h.server
}

// benchmarkWrite returns a typical write request with a 1 KiB body.
func benchmarkWrite() *nats.Msg {
	msg := writeRequest("/tenants/ts-id-2/objects/0123456789abcdef", "", "overwrite", "true")
	msg.Data = make([]byte, 1024)
	return msg
}

// BenchmarkExtractShardOperationHeaders measures parsing and validating the headers of a request.
func BenchmarkExtractShardOperationHeaders(b *testing.B) {
	msg := benchmarkWrite()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ExtractShardOperationHeaders(msg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDispatch measures the NATS callback: parse, validate, pick the worker and
// enqueue. The request is taken out of the queue again in place of a worker.
func BenchmarkDispatch(b *testing.B) {
	server := benchmarkServer(b)
	msg := benchmarkWrite()
	headers, _ := ExtractShardOperationHeaders(msg)
	queue := server.queues[workerIndex(headers.BucketName, headers.PartitionKey, len(server.queues))]
	b.ReportAllocs()
	for b.Loop() {
		server.handleShardOperation(0, msg)
		<-queue
	}
}

// BenchmarkDispatchInvalid measures the callback for a request that is refused with 400,
// including building and publishing the reply.
func BenchmarkDispatchInvalid(b *testing.B) {
	server := benchmarkServer(b)
	msg := writeRequest("a/../b", "")
	msg.Reply = "benchmark.replies"
	b.ReportAllocs()
	for b.Loop() {
		server.handleShardOperation(0, msg)
	}
}

// benchmarkHandle measures what a worker does with one request: deadline, cache or
// storage call (no-op), metrics and publishing the reply to NATS.
func benchmarkHandle(b *testing.B, server *Server, msg *nats.Msg) {
	msg.Reply = "benchmark.replies"
	headers, err := ExtractShardOperationHeaders(msg)
	if err != nil {
		b.Fatal(err)
	}
	req := request{msg: msg, headers: headers, operation: operationName(headers.OperationType)}
	b.ReportAllocs()
	for b.Loop() {
		req.received = time.Now()
		server.serve(req)
	}
}

func BenchmarkPointWrite(b *testing.B) { benchmarkHandle(b, benchmarkServer(b), benchmarkWrite()) }

// BenchmarkPointReadHit reads an object of 1 KiB that is in the point cache.
func BenchmarkPointReadHit(b *testing.B) {
	benchmarkHandle(b, benchmarkServer(b), readRequest("/tenants/ts-id-2/objects/0123456789abcdef"))
}

// BenchmarkPointReadMiss reads an object of 1 KiB with the point cache switched off,
// so every read goes to the store, which costs nothing here.
func BenchmarkPointReadMiss(b *testing.B) {
	server := benchmarkServer(b)
	server.points = cache.New(0, func(object []byte) int { return len(object) })
	benchmarkHandle(b, server, readRequest("/tenants/ts-id-2/objects/0123456789abcdef"))
}

// BenchmarkLineWrite adds objects of 1 KiB to one line, including the write of the
// manifest after every 64th.
func BenchmarkLineWrite(b *testing.B) {
	msg := lineWriteRequest("/tenants/ts-id-2/events", "")
	msg.Data = make([]byte, 1024)
	benchmarkHandle(b, benchmarkServer(b), msg)
}

// benchmarkLineReadPage measures what a line reader does for one page: fetching the
// objects from the store (no-op) and publishing them and the final message to NATS.
//
// params:
//   - objects: The number of objects of the page
//   - size: The size of each object in bytes
//   - atOnce: The number of objects fetched at the same time
//   - slow: Whether the store takes its time, see nopStore
func benchmarkLineReadPage(b *testing.B, objects, size, atOnce int, slow bool) {
	natsURL := startNATS(b, &natsserver.Options{MaxPayload: 2 << 20}).ClientURL()
	server := newHarnessOn(b, natsURL, func(cfg *configurations.Config) { cfg.Db.MaxConcurrentReads = atOnce }).server
	server.store = nopStore{data: make([]byte, size), lineLength: objects, slow: slow}

	msg := lineReadRequest("/tenants/ts-id-2/events")
	msg.Reply = "benchmark.replies"
	headers, err := ExtractShardOperationHeaders(msg)
	if err != nil {
		b.Fatal(err)
	}
	job := lineReadJob{req: request{msg: msg, headers: headers, operation: operationName(LineRead)}, last: int64(objects)}
	b.ReportAllocs()
	b.SetBytes(int64(objects * size))
	for b.Loop() {
		job.req.received = time.Now()
		resp := server.readPage(job)
		if resp.status != SuccessCode {
			b.Fatalf("page ended with status %d: %s", resp.status, resp.body)
		}
		server.reply(job.req, resp)
	}
}

func BenchmarkLineReadPage1000x100B(b *testing.B) { benchmarkLineReadPage(b, 1000, 100, 8, false) }

func BenchmarkLineReadPage8x1MiB(b *testing.B) { benchmarkLineReadPage(b, 8, 1<<20, 8, false) }

// The two benchmarks with a slow store show what fetching at the same time is worth:
// one after the other the page would take about 2.75 s.
func BenchmarkLineReadPageSlowStore8AtOnce(b *testing.B) {
	benchmarkLineReadPage(b, 1000, 100, 8, true)
}

func BenchmarkLineReadPageSlowStore16AtOnce(b *testing.B) {
	benchmarkLineReadPage(b, 1000, 100, 16, true)
}
