package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

func TestLineRead_ReturnsTheObjectsInOrderAndOneFinalMessage(t *testing.T) {
	h := startHarness(t, nil)
	for _, body := range []string{"one", "two", "", "four", "five"} {
		h.add("/visits/42", body)
	}
	h.store.clearCalls()

	page := h.readLine("visits/42")
	if got := page.summary(); got != "1,2,3,4,5 | 200 next=6 end=true" {
		t.Errorf("page = %s", got)
	}
	if got := strings.Join(page.objects, "|"); got != "one|two||four|five" {
		t.Errorf("objects = %s", got)
	}
	if page.body != `{"error":"","status":200,"next":6,"end":true}` {
		t.Errorf("final body = %s", page.body)
	}

	// Four at a time up to the known end, then one by one until there is no more
	calls := strings.Split(h.lineCalls("visits/42"), ", ")
	sort.Strings(calls[:4])
	if got := strings.Join(calls, ", "); got != "read 1, read 2, read 3, read 4, read 5, read 6" {
		t.Errorf("store calls = %s", got)
	}
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="line_read",status="200"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_payload_bytes_count{operation="line_read"} 5`)
	assertMetric(t, h.metrics, `nimbusdb_line_read_objects_total 5`)
	assertMetric(t, h.metrics, `nimbusdb_line_read_pages_total 1`)
	assertMetric(t, h.metrics, `nimbusdb_in_flight_requests 0`)
}

// from and limit select the page. A page that stops at its limit does not claim
// that the line ends there.
func TestLineRead_Pages(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 10)

	h.assertPage("1,2 | 200 next=3 end=false", "k", "limit", "2")
	h.assertPage("3,4,5 | 200 next=6 end=false", "k", "from", "3", "limit", "3")
	h.assertPage("6,7,8,9,10 | 200 next=11 end=true", "k", "from", "6")
	h.assertPage("9,10 | 200 next=11 end=true", "k", "from", "9", "limit", "3")
	h.assertPage("10 | 200 next=11 end=true", "k", "from", "10", "limit", "1000")
	h.assertPage("1 | 200 next=2 end=false", "k", "from", "1", "limit", "1")
	h.assertPage("1,2,3,4,5 | 200 next=6 end=false", "k", "limit", "5")
	h.assertPage("1,2,3,4,5,6,7,8,9 | 200 next=10 end=false", "k", "limit", "9")
	h.assertPage("1,2,3,4,5,6,7,8,9,10 | 200 next=11 end=true", "k", "limit", "11")
}

// A page that starts behind the end has no objects and says where the line really ends.
func TestLineRead_FromBehindTheEnd(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 5)

	// The first position behind the end is where a client waits for more: reading
	// from there costs one look at that position and no search for the end.
	h.assertPage(" | 200 next=6 end=true", "k", "from", "6")
	assertMetric(t, h.metrics, `nimbusdb_line_end_searches_total 1`)
	h.assertPage(" | 200 next=6 end=true", "k", "from", "7")
	assertMetric(t, h.metrics, `nimbusdb_line_end_searches_total 2`)
	h.assertPage(" | 200 next=6 end=true", "k", "from", "100")
	h.assertPage(" | 200 next=6 end=true", "k", "from", "9223372036854775807")
}

// A key without any line object has no line: a single 404, whatever the page.
func TestLineRead_NoLineGives404(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(writeRequest("k", "only a point")), SuccessCode, okBody)

	for _, from := range []string{"1", "2", "100"} {
		page := h.readLine("k", "from", from)
		if got := page.summary(); got != " | 404 plain" {
			t.Errorf("from %s: page = %s (body %s)", from, got, page.body)
		}
	}
	reply := h.request(lineReadRequest("k"))
	assertReply(t, reply, ErrorCodeNotFound, "")
	if reply.Header.Get(PositionHeader) != "" {
		t.Errorf("the 404 has a position header: %v", reply.Header)
	}
}

func TestLineRead_InvalidFromAndLimit(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 3)
	invalid := []string{
		"0", "-1", "+1", "01", "1.0", " 1", "1 ", "1\t", "abc", "0x1", "1e3", "1_000", "\u0661",
		"9223372036854775808", "99999999999999999999",
	}
	for _, value := range invalid {
		for header, wantErr := range map[string]error{"from": errInvalidFrom, "limit": errInvalidLimit} {
			// Not sent through NATS, which would trim the white space
			if _, err := ExtractShardOperationHeaders(lineReadRequest("k", header, value)); !errors.Is(err, wantErr) {
				t.Errorf("%s=%q: error = %v, want %v", header, value, err, wantErr)
			}
		}
	}
	for _, header := range []string{"from", "limit"} {
		reply := h.request(lineReadRequest("k", header, "0"))
		assertReply(t, reply, ErrorCodeBadRequest, "")
		if !strings.Contains(string(reply.Data), "'"+header+"'") {
			t.Errorf("%s=0: body = %s, want it to name the header", header, reply.Data)
		}
	}
	assertReply(t, h.request(lineReadRequest("k", "limit", "1001")), ErrorCodeBadRequest, "")
	h.assertPage("1,2,3 | 200 next=4 end=true", "k", "limit", "1000")
	if calls := h.store.count("read k/manifest.json"); calls != 1 {
		t.Errorf("the store was asked %d times for the manifest, want once: invalid requests must not reach it", calls)
	}
}

// An empty header is a missing one, the first of repeated headers counts, and
// operations other than a line read do not look at from and limit at all.
func TestExtractShardOperationHeaders_FromAndLimit(t *testing.T) {
	tests := []struct {
		name      string
		headers   []string
		wantFrom  int64
		wantLimit int
	}{
		{"defaults", nil, 1, 1000},
		{"both set", []string{"from", "17", "limit", "5"}, 17, 5},
		{"largest values", []string{"from", "9223372036854775807", "limit", "1000"}, 9223372036854775807, 1000},
		{"empty means missing", []string{"from", "", "limit", ""}, 1, 1000},
		{"first of repeated headers", []string{"from", "3", "from", "4", "limit", "2", "limit", "0"}, 3, 2},
	}
	for _, tt := range tests {
		msg := lineReadRequest("k")
		for i := 0; i < len(tt.headers); i += 2 {
			msg.Header.Add(tt.headers[i], tt.headers[i+1])
		}
		headers, err := ExtractShardOperationHeaders(msg)
		if err != nil || headers.From != tt.wantFrom || headers.Limit != tt.wantLimit {
			t.Errorf("%s: from = %d, limit = %d, error = %v", tt.name, headers.From, headers.Limit, err)
		}
	}
	for _, operationType := range []string{"0", "1", "2"} {
		msg := shardRequest("", "type", operationType, "partitionKey", "k", "from", "abc", "limit", "0")
		headers, err := ExtractShardOperationHeaders(msg)
		if err != nil || headers.From != 0 || headers.Limit != 0 {
			t.Errorf("type %s: from = %d, limit = %d, error = %v, want from and limit ignored", operationType, headers.From, headers.Limit, err)
		}
	}
}

func TestLineRead_IsRefusedOnTheWrongShard(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 16 })
	h.fill("visits/42", 1, 1)
	for shard := range 16 {
		msg := lineReadRequest("visits/42")
		msg.Subject = fmt.Sprintf("nimbus.shards.%d.op", shard)
		want := " | 400 plain"
		if uint64(shard) == ShardOf("visits/42", 16) {
			want = "1 | 200 next=2 end=true"
		}
		if got := h.startLineRead(msg)().summary(); got != want {
			t.Errorf("shard %d: page = %s, want %s", shard, got, want)
		}
	}
}

// Objects this server does not know of are found by reading on behind the known end,
// and a page that starts among them by searching the end first.
func TestLineRead_FindsObjectsOfOtherWriters(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 3)
	h.assertPage("1,2,3 | 200 next=4 end=true", "k")
	h.fill("k", 4, 9)
	h.store.clearCalls()

	h.assertPage("1,2,3,4,5,6,7,8,9 | 200 next=10 end=true", "k")
	h.assertPage("4,5 | 200 next=6 end=false", "k", "from", "4", "limit", "2")
	h.store.clearCalls()
	h.assertPage("7,8,9 | 200 next=10 end=true", "k", "from", "7")
	// The search, then the three objects at the same time, then the look behind them
	if calls := h.lineCalls("k"); !strings.HasPrefix(calls, "head 4, head 5, head 7, head 11, head 9, head 10, read ") ||
		!strings.HasSuffix(calls, ", read 10") || strings.Count(calls, "read") != 4 {
		t.Errorf("store calls = %s", calls)
	}
	h.assertPage(" | 200 next=10 end=true", "k", "from", "11")

	// The reader does not change what the worker knows: a write still finds out by itself
	h.store.clearCalls()
	if got := h.add("k", "x"); got != 10 {
		t.Errorf("position = %d, want 10", got)
	}
	if calls := h.lineCalls("k"); !strings.HasPrefix(calls, "create 4, head 4, create 5, head 5, head 6") {
		t.Errorf("store calls = %s, want the write to start at 4", calls)
	}
}

// An object is missing before the end of the line. That cannot happen by writing, so
// the line is damaged, and the client must not take the page for complete.
func TestLineRead_DamagedLineGives500(t *testing.T) {
	logged := captureLog(t)
	h := startHarness(t, nil)
	h.fill("k", 1, 6)
	h.assertPage("1,2,3,4,5,6 | 200 next=7 end=true", "k")

	h.store.remove(linePath("k", 6))
	page := h.readLine("k")
	if got := page.summary(); got != "1,2,3,4,5 | 500 next=6 end=false" {
		t.Errorf("page = %s", got)
	}
	if !strings.Contains(page.final.Error, "damaged") || !strings.Contains(logged.String(), "A line is damaged") {
		t.Errorf("error text = %q, log = %s, want both to say that the line is damaged", page.final.Error, logged.String())
	}

	h.store.remove(linePath("k", 2))
	h.assertPage("1 | 500 next=2 end=false", "k")
	h.assertPage(" | 500 plain", "k", "from", "2")
	h.assertPage("3,4,5 | 500 next=6 end=false", "k", "from", "3")
}

// A failure in the middle of a page is reported in the final message, with the
// position to go on from. Before the first object it is a plain failure.
func TestLineRead_StorageFailures(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{blob.ErrUnavailable, ErrorCodeUnavailable},
		{blob.ErrBucketNotFound, ErrorCodeInternalServerError},
		{blob.ErrAccessDenied, ErrorCodeInternalServerError},
		{blob.ErrCredentialsRefused, ErrorCodeInternalServerError},
		{blob.ErrTooLarge, ErrorCodeTooLarge},
		{errors.New("unexpected http://storage.internal:9000"), ErrorCodeInternalServerError},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.err), func(t *testing.T) {
			h := startHarness(t, nil)
			h.fill("k", 1, 10)
			h.assertPage("1 | 200 next=2 end=false", "k", "limit", "1")
			h.store.setHook(func(_ context.Context, operation, fileName string) error {
				if operation == "read" && fileName == lineObject("k", 7) {
					return tt.err
				}
				return nil
			})

			page := h.readLine("k")
			if got, want := page.summary(), fmt.Sprintf("1,2,3,4,5,6 | %d next=7 end=false", tt.want); got != want {
				t.Errorf("page = %s, want %s", got, want)
			}
			if page.body != fmt.Sprintf(`{"error":%q,"status":%d,"next":7,"end":false}`, page.final.Error, tt.want) ||
				strings.Contains(page.body, "storage.internal") {
				t.Errorf("final body = %s", page.body)
			}

			h.assertPage(fmt.Sprintf(" | %d plain", tt.want), "k", "from", "7")
			// The client can pass an object that is too large for a reply
			h.assertPage("8,9,10 | 200 next=11 end=true", "k", "from", "8")
		})
	}
}

// Failures before the page begins: while the worker or the reader looks for the end.
func TestLineRead_FailuresBeforeTheFirstObject(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 5)
	h.store.put(manifestPath("foreign"), `{"format":2}`)
	h.assertPage(" | 500 plain", "foreign")

	h.store.setHook(func(_ context.Context, operation, _ string) error {
		if operation == "head" {
			return blob.ErrUnavailable
		}
		return nil
	})
	h.assertPage(" | 503 plain", "k")
	h.store.setHook(nil)
	h.assertPage("1,2,3,4,5 | 200 next=6 end=true", "k")

	// Now the worker knows the end, and the reader searches behind it for a far page
	h.store.setHook(func(_ context.Context, operation, _ string) error {
		if operation == "head" {
			return blob.ErrAccessDenied
		}
		return nil
	})
	h.assertPage(" | 500 plain", "k", "from", "9")
}

// Some object stores answer a HEAD in a missing bucket like one for a missing file.
// The search for the end believes that. What it finds must not go to a client as "the
// line ends before that position" without a read, whose answer is never ambiguous.
func TestLineRead_BehindTheEndIsConfirmedWithARead(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 5)
	h.assertPage("1,2,3,4,5 | 200 next=6 end=true", "k")
	h.store.clearCalls()
	h.assertPage(" | 200 next=6 end=true", "k", "from", "9")
	h.assertLineCalls("k", "head 6, read 6")

	tests := []struct {
		err  error
		want string
	}{
		{blob.ErrBucketNotFound, " | 500 plain"},
		{blob.ErrUnavailable, " | 503 plain"},
		{blob.ErrTooLarge, " | 200 next=6 end=true"}, // added a moment ago, after the search
		{nil, " | 200 next=6 end=true"},
	}
	for _, tt := range tests {
		h.store.setHook(func(_ context.Context, operation, fileName string) error {
			if operation == "read" && fileName == lineObject("k", 6) {
				if tt.err == nil {
					h.store.put(fileName, "a moment ago")
				}
				return tt.err
			}
			return nil
		})
		h.assertPage(tt.want, "k", "from", "9")
	}
}

// A page ends once its objects add up to 8 MiB, with the object that gets it there.
func TestLineRead_PageEndsAt8MiB(t *testing.T) {
	const megabyte = 1 << 20
	natsURL := startNATS(t, &natsserver.Options{MaxPayload: 4 * megabyte, MaxPending: 64 * megabyte}).ClientURL()
	h := newHarnessOn(t, natsURL, func(cfg *configurations.Config) { cfg.Db.MaxConcurrentReads = 2 }).start()
	for position := int64(1); position <= 6; position++ {
		h.store.put(linePath("k", position), strings.Repeat("x", 3*megabyte))
	}

	page := h.readLine("k")
	if got := page.summary(); got != "1,2,3 | 200 next=4 end=false" {
		t.Errorf("page = %s", got)
	}
	page = h.readLine("k", "from", "4")
	if got := page.summary(); got != "4,5,6 | 200 next=7 end=false" {
		t.Errorf("second page = %s", got)
	}
	if len(page.objects[2]) != 3*megabyte {
		t.Errorf("object 6 has %d bytes", len(page.objects[2]))
	}
	if got := h.readLine("k", "from", "7").summary(); got != " | 200 next=7 end=true" {
		t.Errorf("third page = %s", got)
	}
}

// A page starts no further round once half of the request timeout is over, so that
// its final message still reaches the client in time.
func TestLineRead_PageEndsBeforeTheDeadline(t *testing.T) {
	h := newHarness(t, func(cfg *configurations.Config) { cfg.Db.RequestTimeout = time.Minute })
	clock := &fakeClock{current: time.Now()}
	h.server.now = clock.now
	h.start()
	h.fill("k", 1, 20)
	h.assertPage("1 | 200 next=2 end=false", "k", "limit", "1")

	var once atomic.Bool
	h.store.setHook(func(_ context.Context, operation, _ string) error {
		if operation == "read" && once.CompareAndSwap(false, true) {
			clock.advance(30 * time.Second)
		}
		return nil
	})
	h.assertPage("1,2,3,4 | 200 next=5 end=false", "k")

	// One second less and the page goes on
	once.Store(true)
	clock.advance(-time.Second)
	h.assertPage("1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20 | 200 next=21 end=true", "k")
}

// A line read that waited for a reader until its time was over is not started.
func TestLineRead_ExpiredInTheQueueGives503(t *testing.T) {
	h := newHarness(t, func(cfg *configurations.Config) {
		cfg.Db.RequestTimeout = time.Minute
		cfg.Db.LineReaders = 1
	})
	clock := &fakeClock{current: time.Now()}
	h.server.now = clock.now
	h.start()
	h.fill("k", 1, 3)
	h.assertPage("1,2,3 | 200 next=4 end=true", "k")

	entered, release := h.store.blockCalls()
	first := h.startLineRead(lineReadRequest("k"))
	receive(t, entered, "the first read to reach the store")
	late := h.startLineRead(lineReadRequest("k"))
	eventually(t, "the second read to wait for the reader", func() bool { return len(h.server.lineReads) == 1 })
	clock.advance(time.Minute)
	close(release)

	if got := first().summary(); got != "1,2,3 | 200 next=4 end=false" {
		t.Errorf("first page = %s", got)
	}
	if got := late().summary(); got != " | 503 plain" {
		t.Errorf("late page = %s", got)
	}
}

// One reader, one place in its queue: the third line read at the same time is refused.
func TestLineRead_BusyReadersGive503(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.LineReaders = 1 })
	h.fill("k", 1, 3)
	h.assertPage("1,2,3 | 200 next=4 end=true", "k")

	entered, release := h.store.blockCalls()
	inReader := h.startLineRead(lineReadRequest("k"))
	receive(t, entered, "the first read to reach the store")
	queued := h.startLineRead(lineReadRequest("k"))
	refused := h.startLineRead(lineReadRequest("k"))

	page := refused()
	if got := page.summary(); got != " | 503 plain" || !strings.Contains(page.body, "busy") {
		t.Errorf("third read = %s (body %s), want 503 busy", got, page.body)
	}
	close(release)
	for _, await := range []func() linePage{inReader, queued} {
		if got := await().summary(); got != "1,2,3 | 200 next=4 end=true" {
			t.Errorf("page = %s", got)
		}
	}
}

// Shutdown ends the pages that are being sent, each with its final message, and the
// reads that wait for a reader still get one round of objects.
func TestLineRead_ShutdownEndsPagesWithAFinalMessage(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.LineReaders = 1 })
	h.fill("k", 1, 20)
	h.assertPage("1 | 200 next=2 end=false", "k", "limit", "1")

	entered, release := h.store.blockCalls()
	inReader := h.startLineRead(lineReadRequest("k"))
	receive(t, entered, "the first read to reach the store")
	queued := h.startLineRead(lineReadRequest("k", "from", "11"))
	eventually(t, "the second read to wait for the reader", func() bool { return len(h.server.lineReads) == 1 })

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		shutdownDone <- h.server.Shutdown(ctx)
	}()
	h.stopped = true
	receive(t, h.server.stopping, "Shutdown to begin")
	close(release)
	if err := receive(t, shutdownDone, "Shutdown"); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	if got := inReader().summary(); got != "1,2,3,4 | 200 next=5 end=false" {
		t.Errorf("page that was being sent = %s", got)
	}
	if got := queued().summary(); got != "11,12,13,14 | 200 next=15 end=false" {
		t.Errorf("page that was waiting = %s", got)
	}
	assertMetric(t, h.metrics, `nimbusdb_in_flight_requests 0`)
}

// Shutdown gives up on line readers that do not finish in time, and says so.
func TestShutdown_ReportsLineReadsItHadToAbandon(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.LineReaders = 1 })
	h.fill("k", 1, 3)
	h.assertPage("1,2,3 | 200 next=4 end=true", "k")
	entered, release := h.store.blockCalls()
	h.startLineRead(lineReadRequest("k"))
	receive(t, entered, "the read to reach the store")
	h.startLineRead(lineReadRequest("k"))
	eventually(t, "the second read to wait for the reader", func() bool { return len(h.server.lineReads) == 1 })

	h.stopped = true
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := h.server.Shutdown(ctx)
	if err == nil || !strings.Contains(err.Error(), "line reads were still being served, 1 left in the queue") {
		t.Errorf("Shutdown error = %v, want the abandoned line reads", err)
	}

	// The reader must be gone before the next test begins
	close(release)
	allDone, cancelWait := context.WithTimeout(context.Background(), testWait)
	defer cancelWait()
	if !waitFor(allDone, &h.server.lineReaders) {
		t.Fatal("the line reader did not end")
	}
}

// A panic while one object is fetched fails the page at that object.
func TestLineRead_PanicInAFetchGivesAFinal500(t *testing.T) {
	logged := captureLog(t)
	h := startHarness(t, nil)
	h.fill("k", 1, 8)
	h.assertPage("1 | 200 next=2 end=false", "k", "limit", "1")
	h.store.setHook(func(_ context.Context, operation, fileName string) error {
		if operation == "read" && fileName == lineObject("k", 3) {
			panic("secret panic text")
		}
		return nil
	})

	page := h.readLine("k")
	if got := page.summary(); got != "1,2 | 500 next=3 end=false" || strings.Contains(page.body, "secret") {
		t.Errorf("page = %s (body %s)", got, page.body)
	}
	h.assertPage(" | 500 plain", "k", "from", "3")
	if !strings.Contains(logged.String(), "Recovered from panic while fetching a line object") {
		t.Errorf("log = %s, want the recovered panic", logged.String())
	}

	// The reader is still there
	h.store.setHook(nil)
	h.assertPage("1,2,3,4,5,6,7,8 | 200 next=9 end=true", "k")
}

// A panic in the reader itself, after an object has been sent: the final message
// still comes, and says where the page stopped.
func TestLineRead_PanicInTheReaderGivesAFinal500(t *testing.T) {
	logged := captureLog(t)
	h := newHarness(t, func(cfg *configurations.Config) {
		cfg.Db.LineReaders = 1
		cfg.Db.MaxConcurrentReads = 1
	})
	// The reader reads the clock once when it takes the request, twice for every
	// object it fetches and once after every round. The fifth time is after the first object.
	var armed atomic.Bool
	var readings atomic.Int32
	h.server.now = func() time.Time {
		if armed.Load() && readings.Add(1) == 4 {
			panic("secret panic text")
		}
		return time.Now()
	}
	h.start()
	h.fill("k", 1, 3)
	h.assertPage("1,2,3 | 200 next=4 end=true", "k")

	// The worker has nothing to look up any more, so from here on only the reader reads the clock.
	msg := lineReadRequest("k")
	msg.Reply = nats.NewInbox()
	inbox, err := h.client.SubscribeSync(msg.Reply)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	if err := h.client.Flush(); err != nil {
		t.Fatalf("flush failed: %v", err)
	}
	headers, _ := ExtractShardOperationHeaders(msg)
	armed.Store(true)
	h.server.lineReads <- lineReadJob{req: request{msg: msg, headers: headers, operation: "line_read", received: time.Now()}, last: 3}

	page := h.collectPage(inbox)
	armed.Store(false)
	if got := page.summary(); got != "1 | 500 next=2 end=false" || strings.Contains(page.body, "secret") {
		t.Errorf("page = %s (body %s)", got, page.body)
	}
	if !strings.Contains(logged.String(), "Recovered from panic while reading a line") {
		t.Errorf("log = %s, want the recovered panic", logged.String())
	}
	h.assertPage("1,2,3 | 200 next=4 end=true", "k")
}

// An object cannot be sent because the connection is gone. The page ends there; the
// final message cannot be sent either, but the request still ends in the metrics.
func TestLineRead_FailedPublishEndsThePage(t *testing.T) {
	logged := captureLog(t)
	h := startHarness(t, nil)
	h.fill("k", 1, 3)
	h.assertPage("1 | 200 next=2 end=false", "k", "limit", "1")
	h.store.setHook(func(_ context.Context, operation, _ string) error {
		if operation == "read" {
			h.server.nc.Close()
		}
		return nil
	})
	msg := lineReadRequest("k")
	msg.Reply = "nobody.listens"
	if err := h.client.PublishMsg(msg); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	eventually(t, "the failed line read in the metrics", func() bool {
		return metricLine(h.metrics, `nimbusdb_requests_total{operation="line_read",status="500"} 1`)
	})
	if !strings.Contains(logged.String(), "Failed to send an object of a line") {
		t.Errorf("log = %s, want the failed publish", logged.String())
	}
}

// A line read that was published without a reply subject has nobody to send objects to.
func TestLineRead_WithoutReplySubjectReadsNothing(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 3)
	if err := h.client.PublishMsg(lineReadRequest("k")); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	h.settled("k")
	h.assertLineCalls("k", "read point")
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="line_read",status="400"} 1`)
}

// A write and a read of the same key are handled in the order they arrived: the
// read that follows a write sees its object.
func TestLineRead_SeesTheWriteBeforeIt(t *testing.T) {
	h := startHarness(t, nil)
	for i := range 20 {
		write := h.send(lineWriteRequest("k", fmt.Sprintf("object-%d", i+1)))
		read := h.startLineRead(lineReadRequest("k", "from", fmt.Sprint(i+1)))
		assertReply(t, write(), SuccessCode, "")
		if got, want := read().summary(), fmt.Sprintf("%d | 200 next=%d end=true", i+1, i+2); got != want {
			t.Errorf("read after write %d = %s, want %s", i+1, got, want)
		}
	}
}
