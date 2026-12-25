package functional

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// TestLineReadPages covers from and limit on a line of ten objects, and what the last message of each page says.
func TestLineReadPages(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 10)
	for i, body := range line {
		db.LineWrite(bucket, "line", body).IsStoredAt(i + 1)
	}

	for title, test := range map[string]struct {
		// options are the headers of the request.
		options []harness.Option
		// first and last are the positions that must come. None if last is smaller.
		first, last int
		// next and end are what the last message must say.
		next int
		end  bool
	}{
		"everything":              {nil, 1, 10, 11, true},
		"empty headers":           {[]harness.Option{harness.With("from", ""), harness.With("limit", "")}, 1, 10, 11, true},
		"from the start":          {[]harness.Option{harness.From(1)}, 1, 10, 11, true},
		"from the middle":         {[]harness.Option{harness.From(4)}, 4, 10, 11, true},
		"only the last one":       {[]harness.Option{harness.From(10)}, 10, 10, 11, true},
		"right behind the end":    {[]harness.Option{harness.From(11)}, 1, 0, 11, true},
		"two behind the end":      {[]harness.Option{harness.From(12)}, 1, 0, 11, true},
		"far behind the end":      {[]harness.Option{harness.From(100)}, 1, 0, 11, true},
		"more than 32 bits":       {[]harness.Option{harness.From(1<<32 + 1)}, 1, 0, 11, true},
		"behind, with a limit":    {[]harness.Option{harness.From(12), harness.Limit(1)}, 1, 0, 11, true},
		"one object":              {[]harness.Option{harness.Limit(1)}, 1, 1, 2, false},
		"limit in the middle":     {[]harness.Option{harness.From(3), harness.Limit(4)}, 3, 6, 7, false},
		"nine of ten":             {[]harness.Option{harness.Limit(9)}, 1, 9, 10, false},
		"limit behind the end":    {[]harness.Option{harness.Limit(11)}, 1, 10, 11, true},
		"largest limit":           {[]harness.Option{harness.Limit(1000)}, 1, 10, 11, true},
		"limit reaches the end":   {[]harness.Option{harness.From(9), harness.Limit(3)}, 9, 10, 11, true},
		"more files than readers": {[]harness.Option{harness.From(2), harness.Limit(8)}, 2, 9, 10, false},
	} {
		t.Run(title, func(t *testing.T) {
			page := db.For(t).LineRead(bucket, "line", test.options...).EndsWith(test.next, test.end)
			if test.last < test.first {
				page.Holds()
				return
			}
			page.Holds(line[test.first-1 : test.last]...)
		})
	}
	t.Run("limit is exactly the rest", func(t *testing.T) {
		// Whether the server looks for an eleventh object is its own business. Then it may say either.
		page := db.For(t).LineRead(bucket, "line", harness.Limit(10)).Holds(line...)
		page.EndsWith(11, page.End)
	})
	t.Run("page by page", func(t *testing.T) {
		db := db.For(t)
		for _, limit := range []int{1, 3, 5, 10} {
			if got := db.ReadLine(bucket, "line", harness.Limit(limit)); len(got) != len(line) {
				t.Errorf("pages of %d objects gave %d objects, want %d", limit, len(got), len(line))
			}
		}
	})
}

// TestInvalidPages covers every spelling of from and limit that is not a plain decimal number in the allowed range.
func TestInvalidPages(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	db.LineWrite(bucket, "line", []byte("x")).IsStoredAt(1)
	invalid := []string{"0", "-1", "+1", "01", "001", "1.0", "1e0", "0x1", "1_0", "1,0", "one", "null", "١", "1a", "-0", "1 0"}
	for header, more := range map[string][]string{"from": nil, "limit": {"1001", "4294967297", "18446744073709551617"}} {
		for _, value := range append(more, invalid...) {
			t.Run(header+"="+value, func(t *testing.T) {
				db.For(t).LineRead(bucket, "line", harness.With(header, value)).Holds().FailsWith(harness.BadRequest, 0)
			})
		}
	}
	for _, name := range []string{"From", "LIMIT"} {
		t.Run("header names are case-sensitive: "+name, func(t *testing.T) {
			db.For(t).LineRead(bucket, "line", harness.With(name, "0")).Holds([]byte("x")).EndsWith(2, true)
		})
	}
}

// TestLongestPage reads a line that is longer than the largest page.
func TestLongestPage(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, harness.MaxPageObjects+3)
	db.Storage.PutLine(bucket, "line", 1, line...)
	db.LineRead(bucket, "line").Holds(line[:1000]...).EndsWith(1001, false)
	db.LineRead(bucket, "line", harness.Limit(1000), harness.From(3)).Holds(line[2:1002]...).EndsWith(1003, false)
	db.LineRead(bucket, "line", harness.From(1001)).Holds(line[1000:]...).EndsWith(1004, true)
}

// TestPagesEndByTheirSize reads objects that are so large that 8 MiB are reached first. The object that reaches this size
// may be in the page or not.
func TestPagesEndByTheirSize(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	size := db.LargestLineWrite()
	line := make([][]byte, 20)
	for i := range line {
		line[i] = harness.RandomBytes(size)
		db.LineWrite(bucket, "large", line[i]).IsStoredAt(i + 1)
	}
	for from := 1; from <= len(line); {
		page := db.LineRead(bucket, "large", harness.From(from))
		got := len(page.Objects)
		if got == 0 {
			t.Fatalf("no object from position %d on: status %d, error %v", from, page.Status, page.Err)
		}
		page.Holds(line[from-1:from-1+got]...).EndsWith(from+got, page.End)
		// PageRules has checked that a page does not go on after 8 MiB.
		if !page.End && (got+1)*size < harness.MaxPageBytes {
			t.Errorf("the page from %d ended after %d objects of %d bytes, although one more had room", from, got, size)
		}
		if page.End && page.Next != len(line)+1 {
			t.Errorf("the page from %d claims that the line ends after %d objects", from, page.Next-1)
		}
		from = page.Next
	}
}

// TestObjectsOfEverySize covers what a line may hold: nothing, one byte, bytes that look like a last message, and the
// largest object. Each must come back unchanged and at its own position.
func TestObjectsOfEverySize(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	line := [][]byte{
		{}, []byte("x"), {}, {}, []byte(`{"error":"","status":200,"next":1,"end":true}`), []byte(`{"error":"no","status":404}`),
		[]byte("\x00"), []byte("\r\n"), harness.RandomBytes(4096), harness.RandomBytes(db.LargestLineWrite()), {},
	}
	for i, body := range line {
		db.LineWrite(bucket, "line", body).IsStoredAt(i + 1)
	}
	db.LineRead(bucket, "line").Holds(line...).EndsWith(len(line)+1, true)
	db.Storage.HoldsLine(bucket, "line", line...)

	// A file that somebody else has put there can be too large. The limit is that of line writes, even where a little more
	// would still fit into a message. The client can go on behind it.
	for i, size := range []int{db.LargestLineWrite() + 1, int(db.Conn.MaxPayload()) + 1} {
		file := fmt.Sprintf("too large %d", i)
		db.Storage.PutLine(bucket, file, 1, []byte("before"), make([]byte, size), []byte("behind"))
		db.LineRead(bucket, file).Holds([]byte("before")).FailsWith(harness.TooLarge, 2)
		db.LineRead(bucket, file, harness.From(2)).Holds().FailsWith(harness.TooLarge, 0)
		db.LineRead(bucket, file, harness.From(3)).Holds([]byte("behind")).EndsWith(4, true)
	}
}

// TestLineReadSeesFilesOfOthers puts files behind the end that the server remembers. A second instance does the same.
func TestLineReadSeesFilesOfOthers(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 40)
	db.LineWrite(bucket, "line", line[0]).IsStoredAt(1)
	db.LineRead(bucket, "line").Holds(line[0]).EndsWith(2, true)
	for _, count := range []int{2, 3, 10, 40} {
		have := len(db.ReadLine(bucket, "line"))
		db.Storage.PutLine(bucket, "line", have+1, line[have:count]...)
		db.LineRead(bucket, "line").Holds(line[:count]...).EndsWith(count+1, true)
		db.LineRead(bucket, "line", harness.From(count)).Holds(line[count-1]).EndsWith(count+1, true)
	}
	db.LineRead(bucket, "line", harness.From(10), harness.Limit(5)).Holds(line[9:14]...).EndsWith(15, false)
}

// TestDamagedLine removes a file from the middle of a line. Everything before it is still right, and the read must not end
// as if the line were shorter.
func TestDamagedLine(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 20)
	for i, body := range line {
		db.LineWrite(bucket, "line", body).IsStoredAt(i + 1)
	}
	db.Storage.Remove(bucket, harness.LineFile("line", 13))
	db.LineRead(bucket, "line").Holds(line[:12]...).FailsWith(harness.InternalError, 13)
	db.LineRead(bucket, "line", harness.Limit(12)).Holds(line[:12]...).EndsWith(13, false)
	db.LineRead(bucket, "line", harness.From(13)).Holds().FailsWith(harness.InternalError, 0)
	db.LineRead(bucket, "line", harness.From(14)).Holds(line[13:]...).EndsWith(21, true)
}

// TestStorageErrorsDuringAPage lets the storage fail at one object. What came before stays valid, and the last message says
// why and where the page stopped.
func TestStorageErrorsDuringAPage(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(nil).Connect()
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 12)
	for title, test := range map[string]struct {
		// handle is what happens to every request for the object at position 7.
		handle harness.Intercept
		// status is that of the page.
		status int
	}{
		"slow-down":  {harness.Answer(http.StatusServiceUnavailable, "SlowDown"), harness.Busy},
		"denied":     {harness.Answer(http.StatusForbidden, "AccessDenied"), harness.Forbidden},
		"unexpected": {harness.Answer(http.StatusTeapot, "E2EStrange"), harness.InternalError},
		"connection breaks": {func(answer http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
			harness.DropConnection(t, answer)
		}, harness.Busy},
	} {
		db.Storage.PutLine(bucket, title, 1, line...)
		gate.Treat("GET", bucket, harness.LineFile(title, 7), harness.Always, test.handle)
		db.LineRead(bucket, title).Holds(line[:6]...).FailsWith(test.status, 7)
		db.LineRead(bucket, title, harness.From(7)).Holds().FailsWith(test.status, 0)
		db.LineRead(bucket, title, harness.From(8)).Holds(line[7:]...).EndsWith(13, true)
		// An HTTP client may repeat a GET by itself when the connection breaks, so only the answers say how often it was tried.
		if tries := gate.Arrived("GET", bucket, harness.LineFile(title, 7)); tries > 2*3 && title != "connection breaks" {
			t.Errorf("%s: two pages asked %d times for the broken object, want at most three times each", title, tries)
		}
	}

	// Trouble that goes away stays hidden.
	db.Storage.PutLine(bucket, "short", 1, line...)
	gate.Treat("GET", bucket, harness.LineFile("short", 7), 2, harness.Answer(http.StatusServiceUnavailable, "SlowDown"))
	gate.Treat("HEAD", bucket, harness.LineFile("short", 8), 2, harness.Answer(http.StatusServiceUnavailable, "SlowDown"))
	gate.Treat("GET", bucket, harness.Manifest("short"), 2, harness.Answer(http.StatusServiceUnavailable, "SlowDown"))
	db.LineRead(bucket, "short").Holds(line...).EndsWith(13, true)
}

// TestPagesEndBeforeTheDeadline slows the storage down so much that a page cannot be complete in time. It has to end early
// with what there is, and not with an error.
func TestPagesEndBeforeTheDeadline(t *testing.T) {
	t.Parallel()
	const requestTimeout = 4 * time.Second
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": requestTimeout.String()}).Connect()
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 400)
	db.Storage.PutLine(bucket, "slow", 1, line...)
	gate.Treat("GET", bucket, "slow/00*", harness.Always, harness.Delay(300*time.Millisecond))

	page := db.LineRead(bucket, "slow").Within(requestTimeout + time.Second)
	got := len(page.Objects)
	if got == 0 || got == len(line) {
		t.Fatalf("%d of %d objects came, the test proves nothing (status %d, error %v)", got, len(line), page.Status, page.Err)
	}
	page.Holds(line[:got]...).EndsWith(got+1, false)

	// Without a single object there is nothing to end with.
	stuck := make(chan struct{})
	defer close(stuck)
	db.Storage.PutLine(bucket, "stuck", 1, line[:5]...)
	gate.Treat("GET", bucket, "stuck/00*", harness.Always, harness.Hold(stuck))
	db.LineRead(bucket, "stuck").Holds().FailsWith(harness.Busy, 0).Within(requestTimeout + time.Second)
	// Objects that have arrived are not lost because the next one hangs. The page may end there, or name the storage as the
	// reason. In both cases the client goes on at the same position.
	db.Storage.PutLine(bucket, "half", 1, line[:5]...)
	gate.Treat("GET", bucket, harness.LineFile("half", 4), harness.Always, harness.Hold(stuck))
	half := db.LineRead(bucket, "half").Holds(line[:3]...).Within(requestTimeout + time.Second)
	if half.Status == harness.Busy {
		half.FailsWith(harness.Busy, 4)
	} else {
		half.EndsWith(4, false)
	}
}

// fillLineReaders makes all line readers wait for the storage and fills their queue. The workers stay free. The next line
// read must be refused at once. The returned function lets the pages go on and checks them.
func fillLineReaders(t *testing.T, gate *harness.Gate, db *harness.DB, bucket string, readers, files int) (finish func()) {
	t.Helper()
	const file = "occupied"
	line := harness.NumberedObjects(1, files+3)
	for i, body := range line {
		db.LineWrite(bucket, file, body).IsStoredAt(i + 1)
	}
	gate.Forget()
	release := make(chan struct{})
	gate.Treat("GET", bucket, file+"/00*", harness.Always, harness.Hold(release))
	fetched := func(want int) func() error {
		return func() error {
			if files := gate.Arrived("GET", bucket, file+"/00*"); files != want {
				return fmt.Errorf("%d files are being fetched, want %d", files, want)
			}
			return nil
		}
	}
	var pages []*harness.PageStream
	for range readers {
		pages = append(pages, db.OpenLineRead(db.LineReadRequest(bucket, file)))
	}
	harness.Eventually(t, 10*time.Second, "every line reader fetches files", fetched(readers*files))
	for range readers {
		pages = append(pages, db.OpenLineRead(db.LineReadRequest(bucket, file)))
	}
	// The worker of the line answers this read after it has handed over the pages above.
	db.Read(bucket, file).FailsWith(harness.NotFound).Within(atOnce)
	db.LineRead(bucket, file).Holds().FailsWith(harness.Busy, 0).Within(atOnce)
	if err := fetched(readers * files)(); err != nil {
		t.Errorf("the pages that wait must not fetch anything yet: %v", err)
	}
	return func() {
		t.Helper()
		close(release)
		for _, page := range pages {
			page.Finish().Holds(line...).EndsWith(len(line)+1, true)
		}
	}
}

// TestFullLineReaders covers the limits of line reads. While all readers are busy, everything else goes on, also for the
// line that is being read.
func TestFullLineReaders(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_LINE_READERS": "3", "DB_MAX_CONCURRENT_READS": "4", "DB_REQUEST_TIMEOUT": "1m", "DB_WORKER_COUNT": "2"}).Connect()
	bucket := db.NewBucket()
	finish := fillLineReaders(t, gate, db, bucket, 3, 4)
	for i := range 5 {
		db.LineWrite(bucket, "other", []byte("x")).IsStoredAt(i + 1).Within(atOnce)
		db.Write(bucket, "occupied", []byte("x")).IsAcknowledged().Within(atOnce)
		db.Read(bucket, "occupied").Returns([]byte("x")).Within(atOnce)
	}
	finish()
	db.LineRead(bucket, "other").EndsWith(6, true)
}

// TestDefaultLineReaders measures the defaults: 8 readers, as many waiting pages, and 8 files at a time for each.
func TestDefaultLineReaders(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "1m"}).Connect()
	fillLineReaders(t, gate, db, db.NewBucket(), 8, 8)()
}

// TestClientDisappearsDuringAPage lets clients go away in the middle of their pages. The server must neither wait for them
// nor lose a reader.
func TestClientDisappearsDuringAPage(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_LINE_READERS": "1", "DB_REQUEST_TIMEOUT": "1m"}).Connect()
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 200)
	db.Storage.PutLine(bucket, "line", 1, line...)
	gate.Treat("GET", bucket, "line/00*", harness.Always, harness.Delay(20*time.Millisecond))
	for range 3 {
		// A connection of its own, so that NATS sees the client go.
		gone := db.For(t)
		gone.Conn = harness.Dial(t, db.Endpoints)
		page := gone.OpenLineRead(gone.LineReadRequest(bucket, "line"))
		if !page.Next(10 * time.Second) {
			t.Fatal("no object came")
		}
		page.Stop()
		gone.Conn.Close()
		db.LineRead(bucket, "line").Holds(line...).EndsWith(201, true)
	}
	waitForQueues(t, db, 0, 0)
}

// TestShutdownEndsAPage stops the server in the middle of a page. The client must hear where to go on, and soon: a page
// that is not complete is no reason to wait.
func TestShutdownEndsAPage(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	settings := harness.Env{"DB_LINE_READERS": "1", "DB_MAX_CONCURRENT_READS": "2", "DB_REQUEST_TIMEOUT": "5m", "SHUTDOWN_TIMEOUT": "20s", "NATS_SUBJECT_PREFIX": "page-shutdown"}
	server := lab.StartServer(settings)
	db := server.Connect()
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 600)
	db.Storage.PutLine(bucket, "line", 1, line...)
	// The complete page would need a minute.
	gate.Treat("GET", bucket, "line/00*", harness.Always, harness.Delay(200*time.Millisecond))

	running := db.OpenLineRead(db.LineReadRequest(bucket, "line"))
	for range 2 {
		if !running.Next(10 * time.Second) {
			t.Fatal("the page does not begin")
		}
	}
	waiting := db.OpenLineRead(db.LineReadRequest(bucket, "line"))
	db.Read(bucket, "line").FailsWith(harness.NotFound)
	server.Terminate()

	page := running.Finish()
	got := len(page.Objects)
	if got < 2 || got > len(line)/2 {
		t.Errorf("%d of %d objects came, the shutdown did not end the page", got, len(line))
	}
	page.Holds(line[:min(got, len(line))]...).EndsWith(got+1, false)
	// The page that was still waiting may begin or be refused, but it must be answered.
	if queued := waiting.Finish(); queued.Status != harness.OK {
		queued.Holds().FailsWith(harness.Busy, 0)
	}
	if code := server.ExitCode(30 * time.Second); code != 0 {
		t.Errorf("exit code %d although every page has ended, want 0", code)
	}

	gate.Cure()
	db = lab.StartServer(settings).Connect()
	db.LineRead(bucket, "line", harness.From(page.Next)).Holds(line[got:]...).EndsWith(601, true)
}

// TestTooFewAllowedResponses covers a mistake in the permissions of NATS. The client sees that something is missing, the
// server reports it, and nothing else suffers.
func TestTooFewAllowedResponses(t *testing.T) {
	t.Parallel()
	lab := harness.NewSecuredLab(t, harness.NATSAccess{
		Login: "tester:tester",
		Config: `port: 4222
authorization { users = [ { user: tester, password: tester }, { user: server, password: server, permissions: {
	subscribe: "nimbus.>", publish: { deny: ">" }, allow_responses: { max: 3, expires: "1m" } } } ] }
`,
	})
	server := lab.StartServer(harness.Env{"NATS_URL": "nats://server:server@nats:4222"})
	db := server.Connect()
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 10)
	for i, body := range line {
		db.LineWrite(bucket, "line", body).IsStoredAt(i + 1)
	}
	page := db.OpenLineRead(db.LineReadRequest(bucket, "line"))
	for range 3 {
		if !page.Next(10 * time.Second) {
			t.Fatal("the three messages that are allowed did not come")
		}
	}
	db.HTTP.WaitForMetrics("the forbidden replies are counted", func(metrics harness.Metrics) error {
		if metrics.Value(harness.ReplyPermissionErrors, nil) == 0 {
			return errors.New("no permission error")
		}
		return nil
	})
	if page.Next(time.Second) {
		t.Error("a fourth message came, the test proves nothing")
	}
	// Two objects and the last message fit.
	db.LineRead(bucket, "line", harness.Limit(2)).Holds(line[:2]...).EndsWith(3, false)
	db.Write(bucket, "f", []byte("x")).IsAcknowledged()
	db.Read(bucket, "f").Returns([]byte("x"))
	if !db.HTTP.IsReady() {
		t.Error("the server is not ready after a forbidden reply")
	}
}
