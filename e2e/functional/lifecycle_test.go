package functional

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// TestIdleServerStopsCleanly covers the simplest shutdown.
func TestIdleServerStopsCleanly(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	server.Terminate()
	if code := server.ExitCode(10 * time.Second); code != 0 {
		t.Errorf("exit code %d after SIGTERM, want 0", code)
	}
}

// TestShutdownUnderLoadAnswersEverything keeps sending while the server gets SIGTERM. Each request must be answered or
// reported by NATS as having no responder. Silence would mean that the server took a request and forgot it. Few workers
// with long queues make sure that many requests are still waiting inside the server when the signal comes.
func TestShutdownUnderLoadAnswersEverything(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(harness.Env{"DB_WORKER_COUNT": "2", "DB_WORKER_QUEUE_SIZE": "1000"})
	db := server.Connect()
	bucket := db.NewBucket()
	audit := load.NewAudit(t, db.Conn, 400)
	var stored sync.Map
	sent := 0
	submit := func(count int) {
		for range count {
			sent++
			file := fmt.Sprintf("f%d", sent)
			err := audit.Submit(db.WriteRequest(bucket, file, []byte(file)), func(status int, _ []byte) error {
				if status == harness.OK {
					stored.Store(file, true)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	submit(1000)
	server.Terminate()
	for terminated := time.Now(); server.IsRunning(); {
		if time.Since(terminated) > 60*time.Second {
			t.Fatal("the server is still running 60s after SIGTERM")
		}
		submit(500)
	}
	submit(100)
	result := audit.Finish(15 * time.Second)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK, harness.Busy)
	if result.ByStatus[harness.OK] < 100 || result.NoResponder == 0 {
		t.Error("the shutdown did not happen under load, the test proves nothing")
	}
	if code := server.ExitCode(time.Second); code != 0 {
		t.Errorf("exit code %d after a clean drain, want 0", code)
	}
	checked := 0
	stored.Range(func(file, _ any) bool {
		db.Storage.Holds(bucket, file.(string), []byte(file.(string)))
		checked++
		return checked < 500 && !t.Failed()
	})
}

// TestDrainingServerIsNotReadyButAlive holds a request open during shutdown and looks at the server from outside: no
// new requests, not ready, still alive, and the open request gets its answer before the process ends.
func TestDrainingServerIsNotReadyButAlive(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	// Neither limit may end the shutdown while the test is looking. Opening the gate does.
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m", "NATS_DRAIN_TIMEOUT": "4m"})
	db := server.Connect()
	bucket := db.NewBucket()
	open := holdOneRequest(t, gate, db, bucket)

	server.Terminate()
	server.WaitUntilNotReady(10 * time.Second)
	if !db.HTTP.IsAlive() {
		t.Error("/health must answer 200 until the shutdown is complete")
	}
	db.Read(bucket, "late").HasNoResponder()
	if !server.IsRunning() {
		t.Error("the server ended with an open request")
	}

	gate.Open()
	result := open.Finish(15 * time.Second)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.NotFound)
	if code := server.ExitCode(10 * time.Second); code != 0 {
		t.Errorf("exit code %d although every request was answered, want 0", code)
	}
}

// TestShutdownHasATimeLimit proves that a request that never ends cannot block the exit, and that the exit code tells.
func TestShutdownHasATimeLimit(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m", "NATS_DRAIN_TIMEOUT": "2s"})
	db := server.Connect()
	holdOneRequest(t, gate, db, db.NewBucket())

	server.Terminate()
	if code := server.ExitCode(10 * time.Second); code != 1 {
		t.Errorf("the server gave up a request but ended with exit code %d, want 1", code)
	}
}

// holdOneRequest closes the gate to the storage and returns once a read is stuck there.
func holdOneRequest(t *testing.T, gate *harness.Gate, db *harness.DB, bucket string) *load.Audit {
	t.Helper()
	gate.Close()
	audit := load.NewAudit(t, db.Conn, 1)
	if err := audit.Submit(db.ReadRequest(bucket, "stuck"), nil); err != nil {
		t.Fatal(err)
	}
	db.HTTP.WaitForMetrics("the request is in flight", func(metrics harness.Metrics) error {
		if metrics.Value(inFlight, nil) != 1 {
			return errors.New("no request in flight")
		}
		return nil
	})
	return audit
}
