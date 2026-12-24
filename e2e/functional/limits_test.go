package functional

import (
	"fmt"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// TestBusyServerAnswersAtOnce fills the only worker and its queue while the storage hangs, so every step is exact:
// one request is in flight, twenty wait, and all others must be refused immediately. When the storage never answers, the
// accepted requests must fail at their deadline, and those still waiting then must not touch the storage.
func TestBusyServerAnswersAtOnce(t *testing.T) {
	t.Parallel()
	const queueSize = 20
	const requestTimeout = 5 * time.Second
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(harness.Env{
		"DB_WORKER_COUNT": "1", "DB_WORKER_QUEUE_SIZE": fmt.Sprint(queueSize), "DB_REQUEST_TIMEOUT": requestTimeout.String(),
	})
	db := server.Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "file", []byte("before")).IsAcknowledged()
	storageCalls := func() float64 {
		return db.HTTP.Metrics().Value("nimbusdb_storage_operation_duration_seconds", nil)
	}
	waitForGauge := func(name string, want float64) {
		t.Helper()
		db.HTTP.WaitForMetrics(name+" is right", func(metrics harness.Metrics) error {
			if got := metrics.Value(name, nil); got != want {
				return fmt.Errorf("it is %v, want %v", got, want)
			}
			return nil
		})
	}
	waitForGauge("nimbusdb_in_flight_requests", 0)
	callsBefore := storageCalls()

	gate.Close()
	accepted := load.NewAudit(t, db.Conn, 1+queueSize)
	submit := func() {
		if err := accepted.Submit(db.ReadRequest(bucket, "file"), nil); err != nil {
			t.Fatal(err)
		}
	}
	submit()
	waitForGauge("nimbusdb_in_flight_requests", 1)
	for range queueSize {
		submit()
	}
	waitForGauge("nimbusdb_queued_requests", queueSize)

	for i := 0; i < 10 && !t.Failed(); i++ {
		db.Read(bucket, "file").FailsWith(harness.Busy).Within(500 * time.Millisecond)
		db.Write(bucket, "other", []byte("x")).FailsWith(harness.Busy).Within(500 * time.Millisecond)
	}
	db.Read(bucket, "..").FailsWith(harness.BadRequest).Within(500 * time.Millisecond)
	if db.ShardCount() != db.Shards {
		t.Error("getShardCount must keep working while the workers are busy")
	}

	result := accepted.Finish(requestTimeout + 5*time.Second)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.Busy)
	if slowest := result.Latencies[harness.Busy].Percentile(100); slowest > requestTimeout+1500*time.Millisecond {
		t.Errorf("a queued request was answered after %v, its deadline was %v", slowest, requestTimeout)
	}
	waitForGauge("nimbusdb_in_flight_requests", 0)
	waitForGauge("nimbusdb_queued_requests", 0)
	// The first waiting request arrived a moment after the one in flight, so it still has that moment left when its turn
	// comes and may try. The others expire together with it. One more is tolerated because the queue is not filled in
	// zero time.
	if calls := storageCalls() - callsBefore; calls < 1 || calls > 3 {
		t.Errorf("%v storage operations for 1 started and %d expired requests, want 1 to 3", calls, queueSize)
	}

	gate.Open()
	db.Read(bucket, "file").Returns([]byte("before"))
	db.Write(bucket, "file", []byte("after")).IsAcknowledged()
	db.Read(bucket, "file").Returns([]byte("after"))
}
