package functional

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// atOnce is the longest acceptable time for an answer that must not wait for anything. It is far below every request
// timeout in this file, and generous enough for a busy machine.
const atOnce = 2500 * time.Millisecond

// waitForQueues waits until this many requests are in progress and this many wait.
func waitForQueues(t *testing.T, db *harness.DB, running, waiting float64) {
	t.Helper()
	db.HTTP.WaitForMetrics(fmt.Sprintf("%v requests run and %v wait", running, waiting), func(metrics harness.Metrics) error {
		nowRunning, nowWaiting := metrics.Value(harness.InFlightRequests, nil), metrics.Value(harness.QueuedRequests, nil)
		if nowRunning != running || nowWaiting != waiting {
			return fmt.Errorf("%v run and %v wait", nowRunning, nowWaiting)
		}
		return nil
	})
}

// countsRequests waits until the server has counted exactly this many answers since an earlier scrape. The map leads
// from operation and status, separated by a space, to the count. No other series may have moved.
func countsRequests(t *testing.T, db *harness.DB, before harness.Metrics, want map[string]float64) {
	t.Helper()
	db.HTTP.WaitForMetrics("the answers are counted", func(after harness.Metrics) error {
		var problems []error
		total := 0.0
		for series, count := range want {
			var operation, status string
			_, _ = fmt.Sscan(series, &operation, &status)
			labels := harness.Labels{"operation": operation, "status": status}
			if grew := after.Value(harness.RequestsTotal, labels) - before.Value(harness.RequestsTotal, labels); grew != count {
				problems = append(problems, fmt.Errorf("%s grew by %v, want %v", series, grew, count))
			}
			total += count
		}
		if grew := after.Value(harness.RequestsTotal, nil) - before.Value(harness.RequestsTotal, nil); grew != total {
			problems = append(problems, fmt.Errorf("all series together grew by %v, want %v", grew, total))
		}
		return errors.Join(problems...)
	})
}

// TestBusyServerAnswersAtOnce fills the only worker and its queue while the storage hangs, so every step is exact:
// one request is in progress, twenty wait, and all others must be refused immediately.
func TestBusyServerAnswersAtOnce(t *testing.T) {
	t.Parallel()
	const queueSize = 20
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{
		"DB_WORKER_COUNT": "1", "DB_WORKER_QUEUE_SIZE": fmt.Sprint(queueSize), "DB_REQUEST_TIMEOUT": "1m",
	}).Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "file", []byte("before")).IsAcknowledged()

	accepted := holdOneRequest(t, gate, db, bucket, queueSize)
	for range queueSize {
		accepted.MustSubmit(t, db.ReadRequest(bucket, "file"), nil)
	}
	waitForQueues(t, db, 1, queueSize)

	before := db.HTTP.Metrics()
	for range 5 {
		db.Read(bucket, "file").FailsWith(harness.Busy).Within(atOnce)
		db.Write(bucket, "refused", []byte("x")).FailsWith(harness.Busy).Within(atOnce)
		db.Write(bucket, "refused", []byte("x"), harness.CreateOnly()).FailsWith(harness.Busy).Within(atOnce)
		if t.Failed() {
			// Without an answer each of the others would only wait for its timeout.
			t.FailNow()
		}
	}
	db.Read(bucket, "..").FailsWith(harness.BadRequest).Within(atOnce)
	db.Write(bucket, "..", nil).FailsWith(harness.BadRequest).Within(atOnce)
	db.Read(bucket, "file", harness.OnWrongShard()).FailsWith(harness.BadRequest).Within(atOnce)
	db.Write(bucket, "file", nil, harness.OnWrongShard()).FailsWith(harness.BadRequest).Within(atOnce)
	db.LineWrite(bucket, "file", nil, harness.OnWrongShard()).FailsWith(harness.BadRequest).Within(atOnce)
	db.LineRead(bucket, "file", harness.With("limit", "0")).FailsWith(harness.BadRequest, 0).Within(atOnce)
	db.LineWrite(bucket, "refused", []byte("x")).FailsWith(harness.Busy).Within(atOnce)
	db.LineRead(bucket, "file").FailsWith(harness.Busy, 0).Within(atOnce)
	if db.ShardCount() != db.Shards {
		t.Error("getShardCount must keep working while the workers are busy")
	}
	countsRequests(t, db, before, map[string]float64{
		"read 503": 5, "write 503": 10, "read 400": 2, "write 400": 2, "get_shard_count 200": 1,
		"line_write 400": 1, "line_write 503": 1, "line_read 400": 1, "line_read 503": 1,
	})
	if arrived := gate.Requests(bucket, "refused/*"); len(arrived) != 0 {
		t.Errorf("the refused writes led to %v at the storage", arrived)
	}

	gate.Open()
	result := accepted.Finish(15 * time.Second)
	result.EveryRequestAnsweredOnce(t)
	if result.ByStatus[harness.OK] != queueSize {
		t.Errorf("%d of %d waiting requests were served after all", result.ByStatus[harness.OK], queueSize)
	}
	waitForQueues(t, db, 0, 0)
	db.Storage.IsMissing(bucket, harness.Point("refused"))
	db.Storage.HoldsLine(bucket, "refused")
	db.Write(bucket, "file", []byte("after")).IsAcknowledged()
	db.Read(bucket, "file").Returns([]byte("after"))
}

// TestExpiredRequestsAreNeverExecuted lets requests wait behind a stuck one until their time is over. Each must be
// answered at its deadline, which counts from its arrival, and afterwards nothing of it may reach the storage: a client
// that has been told 503 may have written something newer.
func TestExpiredRequestsAreNeverExecuted(t *testing.T) {
	t.Parallel()
	const waiting = 20
	const requestTimeout = 4 * time.Second
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(harness.Env{
		"DB_WORKER_COUNT": "1", "DB_WORKER_QUEUE_SIZE": fmt.Sprint(waiting), "DB_REQUEST_TIMEOUT": requestTimeout.String(),
	})
	db := server.Connect()
	bucket := db.NewBucket()
	// A storage library may ask something about a new bucket first. After this it sends nothing but the requests.
	db.Read(bucket, "f").FailsWith(harness.NotFound)
	waitForQueues(t, db, 0, 0)
	before := db.HTTP.Metrics()

	audit := holdOneRequest(t, gate, db, bucket, waiting)
	// Each request asks the storage for something of its own object. A line write begins with a look for the manifest.
	files := map[string]string{}
	for i := range waiting {
		switch file := fmt.Sprintf("expired-%d", i); i % 4 {
		case 0:
			files[file] = "GET"
			audit.MustSubmit(t, db.ReadRequest(bucket, file), nil)
		case 1:
			files[file] = "PUT"
			audit.MustSubmit(t, db.WriteRequest(bucket, file, []byte("x")), nil)
		case 2:
			files[file] = "PUT"
			audit.MustSubmit(t, db.WriteRequest(bucket, file, []byte("x"), harness.CreateOnly()), nil)
		case 3:
			files[file] = "GET"
			audit.MustSubmit(t, db.LineWriteRequest(bucket, file, []byte("x")), nil)
		}
	}
	result := audit.Finish(requestTimeout + 20*time.Second)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.Busy)
	// If the time began only when the worker takes the request, the second one would need twice as long.
	latencies := result.Latencies[harness.Busy]
	if fastest, slowest := latencies.Percentile(0), latencies.Percentile(100); fastest < requestTimeout/2 || slowest >= 2*requestTimeout {
		t.Errorf("requests with a deadline of %v were answered after %v to %v", requestTimeout, fastest, slowest)
	}
	countsRequests(t, db, before, map[string]float64{"read 503": 1 + 5, "write 503": 10, "line_write 503": 5})

	harness.Eventually(t, requestTimeout+5*time.Second, "no expired request is at the storage", func() error {
		if held := gate.Waiting(); held > 0 {
			return fmt.Errorf("%d are", held)
		}
		return nil
	})
	gate.Open()
	db.Write(bucket, "afterwards", []byte("x")).IsAcknowledged()
	// The end of the server is the only moment after which certainly nothing more happens.
	server.Terminate()
	if code := server.ExitCode(20 * time.Second); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	arrived := 0
	for file, method := range files {
		arrived += min(1, len(gate.Requests(bucket, file+"/*")))
		if gate.Passed(method, bucket, harness.Point(file))+gate.Passed(method, bucket, harness.Manifest(file)) > 0 {
			t.Errorf("%s %s was executed after its 503", method, file)
		}
		db.Storage.IsMissing(bucket, harness.Point(file))
		db.Storage.HoldsLine(bucket, file)
	}
	// The stuck request came a little earlier than the others and gave up a little earlier. In that moment the worker may
	// start some of them.
	if arrived > waiting/2 {
		t.Errorf("%d of %d expired requests were sent to the storage", arrived, waiting)
	}
}
