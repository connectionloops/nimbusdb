package resilience

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// requestTimeout is the deadline the storage tests give the server, short enough to wait for.
const requestTimeout = 3 * time.Second

// TestStorageDown covers a storage that refuses connections.
func TestStorageDown(t *testing.T) {
	t.Parallel()
	surviveStorageOutage(t, (*harness.Container).Stop, (*harness.Container).Start)
}

// TestStorageHangs covers a storage that accepts connections and never answers, which only a deadline can detect.
func TestStorageHangs(t *testing.T) {
	t.Parallel()
	surviveStorageOutage(t, (*harness.Container).Pause, (*harness.Container).Unpause)
}

// surviveStorageOutage breaks the storage and expects 503 for every operation within the deadline, except for reads that the
// cache can answer, a server that stays ready, and full service afterwards.
func surviveStorageOutage(t *testing.T, breakIt, repairIt func(*harness.Container)) {
	t.Helper()
	lab := harness.NewLab(t)
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": requestTimeout.String()})
	db := server.Connect()
	db.Write("before", []byte("before")).IsAcknowledged()
	db.LineWrite("line", []byte("before")).IsStoredAt(1)
	db.Write("cached", []byte("cached")).IsAcknowledged()
	db.Read("cached").Returns([]byte("cached"))

	breakIt(lab.Storage)
	const limit = requestTimeout + 1500*time.Millisecond
	db.Read("before").FailsWith(harness.Busy).Within(limit)
	db.Write("during", []byte("x")).FailsWith(harness.Busy).Within(limit)
	db.Write("created", []byte("x"), harness.CreateOnly()).FailsWith(harness.Busy).Within(limit)
	db.LineWrite("line", []byte("during")).FailsWith(harness.Busy).Within(limit)
	db.LineWrite("new line", []byte("during")).FailsWith(harness.Busy).Within(limit)
	db.LineRead("line").FailsWith(harness.Busy, 0).Within(limit)
	db.Read("cached").Returns([]byte("cached"))
	if !db.HTTP.IsReady() || !db.HTTP.IsAlive() {
		t.Error("a storage outage must not change /ready or /health")
	}
	unavailable := harness.Labels{"result": "unavailable"}
	db.HTTP.WaitForMetrics("all failed storage operations are counted", func(metrics harness.Metrics) error {
		// The page may have looked behind its only object at the same time.
		if count := metrics.Value(harness.StorageDuration, unavailable); count < 6 || count > 7 {
			return fmt.Errorf("the metrics count %v unavailable storage operations, want one for each request", count)
		}
		return nil
	})

	repairIt(lab.Storage)
	lab.WaitForStorage()
	writesSucceedAgain(t, db)
	db.Read("before").Returns([]byte("before"))
	db.LineWrite("line", []byte("after")).Position()
	if line := db.ReadLine("line"); string(line[0]) != "before" || string(line[len(line)-1]) != "after" {
		t.Errorf("the line holds %q, want the objects from before and after the outage", line)
	}
	worksOnEveryShard(t, db)
}

// TestStorageIsDownAtTheStart starts the server while nobody can say whether its bucket exists. It must not give up, or all
// instances would be gone after an outage of the storage that is longer than their start.
func TestStorageIsDownAtTheStart(t *testing.T) {
	t.Parallel()
	for title, breaks := range map[string]struct {
		// breakIt and repairIt are the outage.
		breakIt, repairIt func(*harness.Container)
	}{
		"down":  {(*harness.Container).Stop, (*harness.Container).Start},
		"hangs": {(*harness.Container).Pause, (*harness.Container).Unpause},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			lab := harness.NewLab(t)
			settings := harness.Env{"DB_REQUEST_TIMEOUT": requestTimeout.String(), "BLOB_BUCKET": lab.NewBucket()}
			breaks.breakIt(lab.Storage)
			server := lab.StartServer(settings)
			db := server.Connect()
			db.Read("f").FailsWith(harness.Busy)
			db.Write("f", []byte("x")).FailsWith(harness.Busy)
			db.LineWrite("f", []byte("x")).FailsWith(harness.Busy)
			db.LineRead("f").FailsWith(harness.Busy, 0)
			breaks.repairIt(lab.Storage)
			lab.WaitForStorage()
			writesSucceedAgain(t, db)
			worksOnEveryShard(t, db)
		})
	}
}

// TestStorageRestartUnderLoad covers clients that keep writing while the storage restarts. Every request is answered,
// with 200 or 503, and every acknowledged write survives.
func TestStorageRestartUnderLoad(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": requestTimeout.String()})
	db := server.Connect()
	clients := startTraffic(db)
	clients.waitForProgress(t, 200)

	lab.Storage.Stop()
	time.Sleep(2 * time.Second)
	lab.Storage.Start()
	lab.WaitForStorage()
	clients.waitForProgress(t, 200)

	clients.finish(t)
	if clients.refused[harness.Busy] == 0 {
		t.Error("no request met the outage, the test proves nothing")
	}
	if clients.unanswered > 0 || clients.noResponder > 0 {
		t.Errorf("%d requests got no answer and %d no responder although NimbusDb never stopped",
			clients.unanswered, clients.noResponder)
	}
}

// TestLostAnswerToCreateIsNotAConflict lets the storage store a new object and then loses its answer. NimbusDb does not
// know the outcome, so it must say 503. If it retried the write by itself, it would collide with its own first attempt
// and tell the client 409, as if somebody else had created the object.
func TestLostAnswerToCreateIsNotAConflict(t *testing.T) {
	t.Parallel()
	for title, lose := range map[string]func(*testing.T, http.ResponseWriter){
		"connection breaks": func(t *testing.T, answer http.ResponseWriter) { harness.DropConnection(t, answer) },
		"gateway answers 503": func(_ *testing.T, answer http.ResponseWriter) {
			answer.WriteHeader(http.StatusServiceUnavailable)
		},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			lab := harness.NewLab(t)
			var attempts atomic.Int32
			lab.ProxyStorage(func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
				if request.Method != http.MethodPut || !strings.HasSuffix(request.URL.Path, "/lost/0.bin") || attempts.Add(1) > 1 {
					forward(answer, request)
					return
				}
				stored := httptest.NewRecorder()
				forward(stored, request)
				if stored.Code != http.StatusOK {
					t.Errorf("the storage refused the first attempt with status %d", stored.Code)
				}
				lose(t, answer)
			})
			db := lab.StartServer(nil).Connect()

			db.Write("lost", []byte("mine"), harness.CreateOnly()).FailsWith(harness.Busy)

			if count := attempts.Load(); count != 1 {
				t.Errorf("NimbusDb sent the create-only write %d times, want 1", count)
			}
			db.Storage.Holds(harness.Point("lost"), []byte("mine"))
			// The client may retry. Now 409 is the truth, and its own first write is what it finds.
			db.Write("lost", []byte("mine"), harness.CreateOnly()).FailsWith(harness.Conflict)
			db.Read("lost").Returns([]byte("mine"))
			db.Write("unharmed", []byte("x"), harness.CreateOnly()).IsAcknowledged()
		})
	}
}
