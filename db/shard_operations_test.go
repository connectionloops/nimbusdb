package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

func TestWriteThenRead(t *testing.T) {
	h := startHarness(t, nil)

	assertReply(t, h.request(writeRequest("dir/file", "some bytes")), SuccessCode, okBody)
	assertReply(t, h.request(readRequest("dir/file")), SuccessCode, "some bytes")

	if calls := h.store.callList(); len(calls) != 2 || calls[0] != "write bucket/dir/file" || calls[1] != "read bucket/dir/file" {
		t.Errorf("store calls = %v", calls)
	}
}

// The body of a write is never parsed, and an empty body is a valid object.
func TestWriteThenRead_EmptyAndBinaryBodies(t *testing.T) {
	h := startHarness(t, nil)

	assertReply(t, h.request(writeRequest("empty", "")), SuccessCode, okBody)
	reply := h.request(readRequest("empty"))
	assertReply(t, reply, SuccessCode, "")
	if len(reply.Data) != 0 {
		t.Errorf("read of an empty object returned %q", reply.Data)
	}

	// A body that looks like an error reply is still just data.
	for _, body := range []string{`{"error":"x","status":500}`, "\x00\xff\x00"} {
		assertReply(t, h.request(writeRequest("raw", body)), SuccessCode, okBody)
		assertReply(t, h.request(readRequest("raw")), SuccessCode, body)
	}
}

func TestEveryShardSubjectIsServed(t *testing.T) {
	h := startHarness(t, nil)
	// One partition key for each of the 4 shards
	for shard, key := range []string{"tenant-8", "42", "3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90", "a"} {
		msg := writeRequest(fmt.Sprintf("file-%d", shard), "x", "partitionKey", key)
		msg.Subject = fmt.Sprintf("nimbus.shards.%d.op", shard)
		assertReply(t, h.request(msg), SuccessCode, okBody)
	}
	if _, err := h.client.Request("nimbus.shards.4.op", nil, testWait); !errors.Is(err, nats.ErrNoResponders) {
		t.Errorf("request to a shard beyond the shard count: error = %v, want no responders", err)
	}
}

func TestSubjectPrefixIsUsed(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.NATS.SubjectPrefix = "team.db" })

	msg := writeRequest("file", "x")
	msg.Subject = "team.db.shards.0.op"
	assertReply(t, h.request(msg), SuccessCode, okBody)

	reply, err := h.client.Request("team.db.config.getShardCount", nil, testWait)
	if err != nil {
		t.Fatalf("getShardCount failed: %v", err)
	}
	assertReply(t, reply, SuccessCode, `{"shardCount":4}`)
}

func TestInvalidRequest_Gives400WithoutTouchingStorage(t *testing.T) {
	h := startHarness(t, nil)

	requests := map[string]*nats.Msg{
		"no headers":     shardRequest("data"),
		"unknown type":   shardRequest("", "type", "9", "bucketName", "bucket", "fileName", "f", "partitionKey", shard0Key),
		"bad bucket":     shardRequest("", "type", "0", "bucketName", "BAD", "fileName", "f", "partitionKey", shard0Key),
		"bad file":       writeRequest("a/../b", "data"),
		"trailing slash": readRequest("a/"),
		"bad overwrite":  writeRequest("f", "data", "overwrite", "perhaps"),
		"no key":         shardRequest("", "type", "1", "bucketName", "bucket", "fileName", "f"),
		"bad key":        writeRequest("f", "data", "partitionKey", "a\x7fb"),
		"wrong shard":    writeRequest("f", "data", "partitionKey", "a"),
	}
	for name, msg := range requests {
		t.Run(name, func(t *testing.T) {
			assertReply(t, h.request(msg), ErrorCodeBadRequest, "")
		})
	}
	if calls := h.store.callList(); len(calls) != 0 {
		t.Errorf("storage was called for invalid requests: %v", calls)
	}
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="unknown",status="400"} 2`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="write",status="400"} 5`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="read",status="400"} 2`)
}

func TestCollectionOperations_Give501(t *testing.T) {
	h := startHarness(t, nil)

	assertReply(t, h.request(shardRequest("data", "type", "2", "bucketName", "bucket", "fileName", "f")), ErrorCodeNotImplemented, "")
	assertReply(t, h.request(shardRequest("", "type", "3")), ErrorCodeNotImplemented, "")

	if calls := h.store.callList(); len(calls) != 0 {
		t.Errorf("storage was called for collection operations: %v", calls)
	}
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="collection_write",status="501"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="collection_read",status="501"} 1`)
}

func TestOverwriteFalse_CreatesOnlyOnce(t *testing.T) {
	h := startHarness(t, nil)

	assertReply(t, h.request(writeRequest("file", "first", "overwrite", "false")), SuccessCode, okBody)
	assertReply(t, h.request(writeRequest("file", "second", "overwrite", "false")), ErrorCodeConflict, "")
	assertReply(t, h.request(readRequest("file")), SuccessCode, "first")

	// With overwrite=true, and by default, the object is replaced.
	assertReply(t, h.request(writeRequest("file", "third", "overwrite", "true")), SuccessCode, okBody)
	assertReply(t, h.request(writeRequest("file", "fourth")), SuccessCode, okBody)
	assertReply(t, h.request(readRequest("file")), SuccessCode, "fourth")

	want := []string{"write_if_absent", "write_if_absent", "read", "write", "write", "read"}
	calls := h.store.callList()
	for i, call := range calls {
		if operation, _, _ := strings.Cut(call, " "); operation != want[i] {
			t.Errorf("store call %d = %q, want operation %q", i, call, want[i])
		}
	}
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="write_if_absent",result="already_exists"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="write_if_absent",result="ok"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="write",result="ok"} 2`)
}

func TestRead_MissingObjectGives404(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(readRequest("missing")), ErrorCodeNotFound, "")
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="read",result="not_found"} 1`)
}

// Storage errors carry host names, URLs and library texts. None of that may reach a
// client; the reply has a fixed text per status. The details go to the log, at a
// level that keeps outcomes a client can cause at will from flooding it.
func TestStorageErrors_MapToStatusWithoutInternalDetail(t *testing.T) {
	internal := `Get "http://minio.internal:9000/bucket/key": dial tcp 10.0.0.7:9000: connect: connection refused (minio-go)`
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantResult string
		wantLevel  string
	}{
		{"not found", fmt.Errorf("%w: %s", blob.ErrNotFound, internal), ErrorCodeNotFound, "not_found", "debug"},
		{"already exists", fmt.Errorf("%w: %s", blob.ErrAlreadyExists, internal), ErrorCodeConflict, "already_exists", "debug"},
		{"too large", fmt.Errorf("%w: %s", blob.ErrTooLarge, internal), ErrorCodeTooLarge, "too_large", "debug"},
		{"invalid name", fmt.Errorf("%w: %s", blob.ErrInvalidName, internal), ErrorCodeBadRequest, "invalid_name", "debug"},
		{"access denied", fmt.Errorf("%w: %s", blob.ErrAccessDenied, internal), ErrorCodeForbidden, "access_denied", "warn"},
		{"unavailable", fmt.Errorf("%w: %s", blob.ErrUnavailable, internal), ErrorCodeUnavailable, "unavailable", "error"},
		{"anything else", errors.New(internal), ErrorCodeInternalServerError, "error", "error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logged := captureLog(t)
			h := startHarness(t, nil)
			h.store.setHook(func(context.Context, string, string, string) error { return tt.err })

			replies := []*nats.Msg{
				h.request(readRequest("key")),
				h.request(writeRequest("key", "data")),
				h.request(writeRequest("key", "data", "overwrite", "false")),
			}
			for _, reply := range replies {
				assertReply(t, reply, tt.wantStatus, "")
				for _, secret := range []string{"minio", "10.0.0.7", "9000", "http", "dial", "refused", "bucket/key"} {
					if strings.Contains(string(reply.Data), secret) {
						t.Errorf("reply %q leaks %q", reply.Data, secret)
					}
				}
			}
			for _, operation := range []string{"read", "write", "write_if_absent"} {
				assertMetric(t, h.metrics, fmt.Sprintf(
					`nimbusdb_storage_operation_duration_seconds_count{operation="%s",result="%s"} 1`, operation, tt.wantResult))
			}
			assertMetric(t, h.metrics, fmt.Sprintf(`nimbusdb_requests_total{operation="read",status="%d"} 1`, tt.wantStatus))
			assertMetric(t, h.metrics, fmt.Sprintf(`nimbusdb_requests_total{operation="write",status="%d"} 2`, tt.wantStatus))

			// Three failures were logged, all at the expected level and with the storage error.
			failures := 0
			for _, line := range strings.Split(logged.String(), "\n") {
				if !strings.Contains(line, "blob storage") {
					continue
				}
				failures++
				if !strings.Contains(line, `"level":"`+tt.wantLevel+`"`) || !strings.Contains(line, "minio.internal:9000") {
					t.Errorf("log line %s, want level %s and the storage error", line, tt.wantLevel)
				}
			}
			if failures != 3 {
				t.Errorf("%d storage failures were logged, want 3", failures)
			}
		})
	}
}

// A full worker queue must be reported at once. Waiting for room would hide overload
// until clients time out.
func TestFullQueue_Gives503Immediately(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) {
		cfg.Db.WorkerCount = 1
		cfg.Db.WorkerQueueSize = 2
	})
	entered, release := h.store.blockCalls()

	inFlight := h.send(writeRequest("a", "1"))
	receive(t, entered, "the first request to reach storage")
	queued := []func() *nats.Msg{h.send(writeRequest("b", "2")), h.send(writeRequest("c", "3"))}

	// The worker is busy and its queue is full: these are refused while the others still wait.
	assertReply(t, h.request(writeRequest("d", "4")), ErrorCodeUnavailable, "")
	assertReply(t, h.request(readRequest("a")), ErrorCodeUnavailable, "")
	assertMetric(t, h.metrics, `nimbusdb_queued_requests 2`)
	assertMetric(t, h.metrics, `nimbusdb_in_flight_requests 1`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="write",status="503"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="read",status="503"} 1`)

	close(release)
	assertReply(t, inFlight(), SuccessCode, okBody)
	for _, await := range queued {
		assertReply(t, await(), SuccessCode, okBody)
	}
	if _, exists := h.store.object("bucket/d"); exists {
		t.Error("the refused write reached storage")
	}

	// There is room again.
	assertReply(t, h.request(writeRequest("d", "4")), SuccessCode, okBody)
	assertMetric(t, h.metrics, `nimbusdb_queued_requests 0`)
	assertMetric(t, h.metrics, `nimbusdb_in_flight_requests 0`)
}

// "/a" and "a" are the same object in the object store, so they must be the same
// object for ordering too.
func TestSameObject_WithAndWithoutLeadingSlashNeverOverlaps(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.WorkerCount = 64 })
	entered, release := h.store.blockCalls()

	first := h.send(writeRequest("/dir/a", "first"))
	receive(t, entered, "the first request to reach storage")
	second := h.send(writeRequest("dir/a", "second"))
	h.delivered()

	// The second request waits behind the first although other workers are idle.
	if queued := h.server.queued(); queued != 1 {
		t.Errorf("%d requests queued while the first write runs, want 1", queued)
	}
	close(release)
	assertReply(t, first(), SuccessCode, okBody)
	assertReply(t, second(), SuccessCode, okBody)

	if calls := h.store.callList(); len(calls) != 2 || calls[0] != "write bucket/dir/a" || calls[1] != "write bucket/dir/a" {
		t.Errorf("store calls = %v, want two writes of bucket/dir/a", calls)
	}
	if h.store.overlaps != 0 {
		t.Errorf("%d storage calls for the same object overlapped", h.store.overlaps)
	}
	assertReply(t, h.request(readRequest("dir/a")), SuccessCode, "second")
}

func TestSameObject_RequestsRunInArrivalOrder(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) {
		cfg.Db.WorkerCount = 8
		cfg.Db.WorkerQueueSize = 256
	})
	const count = 200

	var want []string
	var replies []func() *nats.Msg
	for i := 0; i < count; i++ {
		name := "obj"
		if i%2 == 1 {
			name = "/obj"
		}
		replies = append(replies, h.send(writeRequest(name, fmt.Sprint(i))))
		// Traffic for other objects keeps the other workers busy at the same time.
		replies = append(replies, h.send(writeRequest(fmt.Sprintf("other-%d", i%16), "x")))
		want = append(want, "bucket/obj="+fmt.Sprint(i))
	}
	for _, await := range replies {
		assertReply(t, await(), SuccessCode, okBody)
	}

	var got []string
	for _, write := range h.store.writeList() {
		if strings.HasPrefix(write, "bucket/obj=") {
			got = append(got, write)
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("writes of the object ran in the order %v, want arrival order", got)
	}
	if h.store.overlaps != 0 {
		t.Errorf("%d storage calls for the same object overlapped", h.store.overlaps)
	}
	if h.store.maxRunning > h.cfg.Db.WorkerCount {
		t.Errorf("%d storage calls ran at once, more than the %d workers", h.store.maxRunning, h.cfg.Db.WorkerCount)
	}
}

// differentWorkers returns two file names that are served by different workers.
func differentWorkers(t *testing.T, workerCount int) (string, string) {
	t.Helper()
	for i := 1; i < 100; i++ {
		name := fmt.Sprintf("file-%d", i)
		if workerIndex("bucket", name, workerCount) != workerIndex("bucket", "file-0", workerCount) {
			return "file-0", name
		}
	}
	t.Fatal("found no two names with different workers")
	return "", ""
}

// A slow object must not hold up the others: while one request is stuck in storage,
// a request for another object is carried out.
func TestDifferentObjects_RunInParallel(t *testing.T) {
	h := startHarness(t, nil)
	nameA, nameB := differentWorkers(t, h.cfg.Db.WorkerCount)
	entered, release := h.store.blockCalls()

	first := h.send(writeRequest(nameA, "a"))
	second := h.send(writeRequest(nameB, "b"))
	// Both calls are in storage at the same time; neither has been released yet.
	receive(t, entered, "one request to reach storage")
	receive(t, entered, "the other request to reach storage while the first is still there")

	close(release)
	assertReply(t, first(), SuccessCode, okBody)
	assertReply(t, second(), SuccessCode, okBody)
}

func TestWorkerIndex(t *testing.T) {
	seen := make(map[int]bool)
	for i := 0; i < 1000; i++ {
		index := workerIndex("bucket", fmt.Sprintf("file-%d", i), 8)
		if index < 0 || index >= 8 {
			t.Fatalf("workerIndex = %d, outside [0, 8)", index)
		}
		if index != workerIndex("bucket", fmt.Sprintf("file-%d", i), 8) {
			t.Fatal("workerIndex is not stable")
		}
		seen[index] = true
	}
	if len(seen) != 8 {
		t.Errorf("1000 names used only %d of 8 workers", len(seen))
	}
	if workerIndex("bucket", "any", 1) != 0 {
		t.Error("with one worker the index must be 0")
	}
	// The same file name in another bucket is another object.
	different := 0
	for i := 0; i < 100; i++ {
		name := fmt.Sprintf("file-%d", i)
		if workerIndex("bucket-a", name, 1<<20) != workerIndex("bucket-b", name, 1<<20) {
			different++
		}
		// Bucket and file must not simply be glued together.
		if workerIndex("ab", "c"+name, 1<<20) != workerIndex("abc", name, 1<<20) {
			different++
		}
	}
	if different < 190 {
		t.Errorf("only %d of 200 name pairs got different workers", different)
	}
}

// A request that waited longer than the request timeout is refused without touching
// storage: the client has given up, and a late write could replace newer data.
func TestExpiredRequest_Gives503WithoutTouchingStorage(t *testing.T) {
	clock := &fakeClock{current: time.Now()}
	h := newHarness(t, func(cfg *configurations.Config) {
		cfg.Db.WorkerCount = 1
		cfg.Db.RequestTimeout = time.Minute
	})
	h.server.now = clock.now
	h.start()
	entered, release := h.store.blockCalls()

	first := h.send(writeRequest("a", "first"))
	receive(t, entered, "the first request to reach storage")
	lateWrite := h.send(writeRequest("b", "late"))
	lateRead := h.send(readRequest("a"))
	h.delivered()

	clock.advance(time.Minute) // exactly the timeout: too late
	onTime := h.send(writeRequest("c", "on time"))
	close(release)

	assertReply(t, first(), SuccessCode, okBody)
	assertReply(t, lateWrite(), ErrorCodeUnavailable, "")
	assertReply(t, lateRead(), ErrorCodeUnavailable, "")
	assertReply(t, onTime(), SuccessCode, okBody)

	if calls := strings.Join(h.store.callList(), ","); calls != "write bucket/a,write bucket/c" {
		t.Errorf("store calls = %q, want only the requests that were on time", calls)
	}
	// The duration of a request counts from its receipt, so the late ones took a minute.
	assertMetric(t, h.metrics, `nimbusdb_request_duration_seconds_bucket{operation="read",le="10"} 0`)
	assertMetric(t, h.metrics, `nimbusdb_request_duration_seconds_count{operation="read"} 1`)
}

func TestRequestTimeout_LimitsStorageCalls(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.RequestTimeout = 50 * time.Millisecond })
	sent := time.Now()
	deadlines := make(chan time.Time, 1)
	h.store.setHook(func(ctx context.Context, _, _, _ string) error {
		deadline, _ := ctx.Deadline()
		deadlines <- deadline
		<-ctx.Done() // a store that is stuck until the request times out
		return fmt.Errorf("%w: %w", blob.ErrUnavailable, ctx.Err())
	})

	assertReply(t, h.request(writeRequest("slow", "data")), ErrorCodeUnavailable, "")

	deadline := receive(t, deadlines, "the storage call")
	if deadline.Before(sent.Add(50*time.Millisecond)) || deadline.After(time.Now()) {
		t.Errorf("storage deadline %v is not 50ms after the receipt of the request (sent %v)", deadline, sent)
	}
}

// A panic while handling one request must not take the worker down with it.
func TestPanic_Gives500AndWorkerSurvives(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.WorkerCount = 1 })
	h.store.setHook(func(_ context.Context, _, _, fileName string) error {
		if fileName == "boom" {
			panic("secret panic text")
		}
		return nil
	})

	for i := 0; i < 3; i++ {
		reply := h.request(writeRequest("boom", "data"))
		assertReply(t, reply, ErrorCodeInternalServerError, "")
		if strings.Contains(string(reply.Data), "secret") {
			t.Errorf("reply %q contains the panic text", reply.Data)
		}
		// The only worker still serves requests.
		assertReply(t, h.request(writeRequest("fine", "data")), SuccessCode, okBody)
	}
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="write",status="500"} 3`)
	assertMetric(t, h.metrics, `nimbusdb_in_flight_requests 0`)
}

// Shard subscriptions share a queue group, so that two processes that serve the same
// shard do not both carry out a request.
func TestTwoServersOnOneShard_ProcessEachMessageOnce(t *testing.T) {
	first := startHarness(t, nil)
	second := newHarnessOn(t, first.natsURL, nil).start()
	const count = 200

	for i := 0; i < count; i++ {
		assertReply(t, first.request(writeRequest(fmt.Sprintf("file-%d", i), "x")), SuccessCode, okBody)
	}
	// One more round trip through both servers, so that a duplicate delivery would have arrived.
	if err := first.client.Flush(); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	firstCalls, secondCalls := len(first.store.callList()), len(second.store.callList())
	if firstCalls+secondCalls != count {
		t.Errorf("%d requests led to %d + %d storage calls", count, firstCalls, secondCalls)
	}

	// getShardCount is answered once as well.
	inbox, _ := first.client.SubscribeSync("replies")
	if err := first.client.PublishRequest("nimbus.config.getShardCount", "replies", nil); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	if _, err := inbox.NextMsg(testWait); err != nil {
		t.Fatalf("no reply to getShardCount: %v", err)
	}
	if extra, err := inbox.NextMsg(100 * time.Millisecond); err == nil {
		t.Errorf("getShardCount was answered twice: %q", extra.Data)
	}
}

// A read may return at most the maximum payload minus the size of the reply header.
// One byte more and NATS would refuse the reply, leaving the client without an answer.
func TestRead_SizeLimitIsMaxPayloadMinusReplyHeader(t *testing.T) {
	const maxPayload = 4096
	natsURL := startNATS(t, &natsserver.Options{MaxPayload: maxPayload}).ClientURL()
	h := newHarnessOn(t, natsURL, nil).start()

	largest := strings.Repeat("x", maxPayload-replyHeaderSize)
	h.store.objects["bucket/largest"] = []byte(largest)
	h.store.objects["bucket/too-large"] = []byte(largest + "x")

	assertReply(t, h.request(readRequest("largest")), SuccessCode, largest)
	if h.store.lastMaxSize != maxPayload-int64(replyHeaderSize) {
		t.Errorf("store was asked with size limit %d, want %d", h.store.lastMaxSize, maxPayload-replyHeaderSize)
	}
	assertReply(t, h.request(readRequest("too-large")), ErrorCodeTooLarge, "")
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="read",result="too_large"} 1`)
}

func TestLargestWritableObject_CanBeReadBack(t *testing.T) {
	const maxPayload = 4096
	natsURL := startNATS(t, &natsserver.Options{MaxPayload: maxPayload}).ClientURL()
	h := newHarnessOn(t, natsURL, nil).start()

	// Find the largest body NATS lets a client send together with the request headers.
	var body string
	for size := maxPayload; ; size-- {
		body = strings.Repeat("x", size)
		reply, err := h.client.RequestMsg(writeRequest("f", body), testWait)
		if errors.Is(err, nats.ErrMaxPayload) {
			continue
		}
		if err != nil {
			t.Fatalf("write of %d bytes failed: %v", size, err)
		}
		assertReply(t, reply, SuccessCode, okBody)
		break
	}
	if len(body) < maxPayload-100 {
		t.Fatalf("largest writable body has only %d bytes", len(body))
	}
	assertReply(t, h.request(readRequest("f")), SuccessCode, body)
}

func TestPayloadMetric(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(writeRequest("f", strings.Repeat("x", 300))), SuccessCode, okBody)
	assertReply(t, h.request(readRequest("f")), SuccessCode, "")
	assertReply(t, h.request(readRequest("missing")), ErrorCodeNotFound, "")

	for _, operation := range []string{"write", "read"} {
		assertMetric(t, h.metrics, `nimbusdb_payload_bytes_sum{operation="`+operation+`"} 300`)
		assertMetric(t, h.metrics, `nimbusdb_payload_bytes_count{operation="`+operation+`"} 1`)
		assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="`+operation+`",status="200"} 1`)
	}
	assertMetric(t, h.metrics, `nimbusdb_request_duration_seconds_count{operation="read"} 2`)
}

func TestOperationName(t *testing.T) {
	for operationType, want := range map[int]string{
		PointWrite: "write", PointRead: "read", CollectionWrite: "collection_write", CollectionRead: "collection_read",
		unknownOperationType: "unknown", 17: "unknown",
	} {
		if got := operationName(operationType); got != want {
			t.Errorf("operationName(%d) = %q, want %q", operationType, got, want)
		}
	}
}
