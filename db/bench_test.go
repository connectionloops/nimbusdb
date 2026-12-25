package db

import (
	"NimbusDb/blob"
	"NimbusDb/cache"
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// nopStore is a Store that costs nothing, so the benchmarks measure NimbusDb alone.
type nopStore struct {
	// data is what every Read returns.
	data []byte
}

func (s nopStore) Read(context.Context, string, string, int64) ([]byte, error) { return s.data, nil }
func (nopStore) Write(context.Context, string, string, []byte) error           { return nil }
func (nopStore) WriteIfAbsent(context.Context, string, string, []byte) error   { return nil }
func (nopStore) Create(context.Context, string, string, []byte, string) error  { return nil }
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
	queue := server.queues[workerIndex(headers.BucketName, headers.FileName, len(server.queues))]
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

// benchmarkHandle measures what a worker does with one request: deadline, storage
// call (no-op), metrics and publishing the reply to NATS.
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
		server.reply(req, server.process(req))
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
