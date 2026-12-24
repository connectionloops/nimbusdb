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
	server := harness.NewLab(t).StartServer(nil)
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
	server := harness.NewLab(t).StartServer(harness.Env{"DB_WORKER_COUNT": "2", "DB_WORKER_QUEUE_SIZE": "1000"})
	db := server.Connect()
	bucket := db.NewBucket()
	audit := load.NewAudit(t, db.Conn, 400)
	var stored sync.Map
	sentAfterExit := 0

	started := time.Now()
	for i := 0; sentAfterExit < 100; i++ {
		file := fmt.Sprintf("f%d", i)
		err := audit.Submit(db.WriteRequest(bucket, file, []byte(file)), func(status int, _ []byte) error {
			if status == harness.OK {
				stored.Store(file, true)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case i == 1000:
			server.Terminate()
		case i > 1000 && i%500 == 0 && !server.IsRunning():
			sentAfterExit += 50
		}
		if time.Since(started) > 60*time.Second {
			t.Fatal("the server is still running 60s after the load began")
		}
	}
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
	lab := harness.NewLab(t)
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "6s"})
	db := server.Connect()
	bucket := db.NewBucket()
	open := holdOneRequest(t, lab, db, bucket)

	server.Terminate()
	server.WaitUntilNotReady(3 * time.Second)
	if !db.HTTP.IsAlive() {
		t.Error("/health must answer 200 until the shutdown is complete")
	}
	db.Read(bucket, "late").HasNoResponder()

	result := open.Finish(10 * time.Second)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.Busy)
	if code := server.ExitCode(10 * time.Second); code != 0 {
		t.Errorf("exit code %d although every request was answered, want 0", code)
	}
}

// TestShutdownHasATimeLimit proves that a request that never ends cannot block the exit, and that the exit code tells.
func TestShutdownHasATimeLimit(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m", "NATS_DRAIN_TIMEOUT": "2s"})
	db := server.Connect()
	holdOneRequest(t, lab, db, db.NewBucket())

	server.Terminate()
	if code := server.ExitCode(10 * time.Second); code == 0 {
		t.Error("the server gave up a request but ended with exit code 0")
	}
}

// holdOneRequest freezes the storage and returns once a read is stuck in it.
func holdOneRequest(t *testing.T, lab *harness.Lab, db *harness.DB, bucket string) *load.Audit {
	t.Helper()
	lab.Storage.Pause()
	audit := load.NewAudit(t, db.Conn, 1)
	if err := audit.Submit(db.ReadRequest(bucket, "stuck"), nil); err != nil {
		t.Fatal(err)
	}
	harness.Eventually(t, 5*time.Second, "the request is in flight", func() error {
		if db.HTTP.Metrics().Value(inFlight, nil) != 1 {
			return errors.New("no request in flight")
		}
		return nil
	})
	return audit
}
