package functional

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"

	"github.com/nats-io/nats.go"
)

// stopSignals are the signals that start a shutdown. Both must do the same.
var stopSignals = []string{"TERM", "INT"}

// TestIdleServerStopsCleanly covers the simplest shutdown.
func TestIdleServerStopsCleanly(t *testing.T) {
	t.Parallel()
	for _, signal := range stopSignals {
		t.Run(signal, func(t *testing.T) {
			t.Parallel()
			server := harness.CalmLab(t).StartServer(nil)
			server.Signal(signal)
			if code := server.ExitCode(20 * time.Second); code != 0 {
				t.Errorf("exit code %d after SIG%s, want 0", code, signal)
			}
		})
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
	ledger := load.NewLedger(bucket, 200, time.Minute)
	sent := 0
	submit := func(count int) {
		for range count {
			sent++
			if err := ledger.SubmitWrite(audit, db, fmt.Sprintf("f%d", sent)); err != nil {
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
	ledger.Verify(t, db.Storage)
}

// TestShutdownForgetsNothingOnTheWay covers the requests that have left NATS when the server ends its subscriptions, but
// have not reached the server yet. NATS has counted them as delivered, so only the server can answer them. A proxy holds
// them back until NATS says that nobody is subscribed any more.
func TestShutdownForgetsNothingOnTheWay(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	proxy := lab.ProxyNATS()
	server := lab.StartServer(nil)
	db := server.Connect()
	bucket := db.NewBucket()
	const onTheWay = 200
	audit := load.NewAudit(t, db.Conn, onTheWay+100*(db.Shards+1))

	proxy.Hold()
	for i := range onTheWay {
		audit.MustSubmit(t, db.ReadRequest(bucket, fmt.Sprintf("f%d", i)), nil)
	}
	if err := db.Conn.Flush(); err != nil {
		t.Fatal(err)
	}
	server.Terminate()
	waitUntilNobodyListens(t, audit, db, bucket)
	if answered := audit.Answered(); answered != 0 {
		t.Fatalf("%d requests were answered although the proxy holds them, the test proves nothing", answered)
	}

	proxy.Release()
	result := audit.Finish(20 * time.Second)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.NotFound, harness.OK)
	if result.ByStatus[harness.NotFound] < onTheWay {
		t.Errorf("only %d reads were answered by the server, want at least the %d on the way", result.ByStatus[harness.NotFound], onTheWay)
	}
	if code := server.ExitCode(30 * time.Second); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
}

// TestDrainingServerIsNotReadyButAlive holds a request open during shutdown and looks at the server from outside: not
// ready, no new requests, still alive, and the open request gets its answer before the process ends.
func TestDrainingServerIsNotReadyButAlive(t *testing.T) {
	t.Parallel()
	for _, signal := range stopSignals {
		t.Run(signal, func(t *testing.T) {
			t.Parallel()
			lab := harness.CalmLab(t)
			gate := lab.GateStorage()
			// Neither limit may end the shutdown while the test is looking. Opening the gate does.
			server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m", "SHUTDOWN_TIMEOUT": "4m"})
			db := server.Connect()
			bucket := db.NewBucket()
			open := holdOneRequest(t, gate, db, bucket, 100*(db.Shards+1))

			server.Signal(signal)
			server.WaitUntilNotReady(20 * time.Second)
			// The subscriptions end a moment later. What still arrives until then has to be answered too.
			waitUntilNobodyListens(t, open, db, bucket)
			if !db.HTTP.IsAlive() || !db.HTTP.IsNotReady() {
				t.Error("until the shutdown is complete /health must answer 200 and /ready 503")
			}
			if status, rest := db.HTTP.RawHead("/ready"); status != http.StatusServiceUnavailable || rest != "" {
				t.Errorf("HEAD /ready answers %d followed by %q, want 503 and nothing", status, rest)
			}
			if !server.IsRunning() {
				t.Error("the server ended with an open request")
			}

			gate.Open()
			result := open.Finish(20 * time.Second)
			result.EveryRequestAnsweredOnce(t)
			result.OnlyStatuses(t, harness.NotFound, harness.Busy, harness.OK)
			if result.ByStatus[harness.NotFound] == 0 {
				t.Error("the open request was not completed")
			}
			if code := server.ExitCode(20 * time.Second); code != 0 {
				t.Errorf("exit code %d although every request was answered, want 0", code)
			}
		})
	}
}

// TestShutdownHasATimeLimit proves that a request that never ends cannot block the exit, and that the exit code tells.
func TestShutdownHasATimeLimit(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m", "SHUTDOWN_TIMEOUT": "2s"})
	db := server.Connect()
	holdOneRequest(t, gate, db, db.NewBucket(), 0)

	server.Terminate()
	// The default limit is 25 s.
	if code := server.ExitCode(15 * time.Second); code != 1 {
		t.Errorf("the server gave up a request but ended with exit code %d, want 1", code)
	}
}

// TestSecondSignalEndsTheServerAtOnce covers an operator who does not want to wait for a shutdown any longer. A stuck
// request keeps the shutdown from ending by itself.
func TestSecondSignalEndsTheServerAtOnce(t *testing.T) {
	t.Parallel()
	for _, first := range stopSignals {
		for _, second := range stopSignals {
			t.Run(first+" "+second, func(t *testing.T) {
				t.Parallel()
				lab := harness.CalmLab(t)
				gate := lab.GateStorage()
				server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m", "SHUTDOWN_TIMEOUT": "4m"})
				db := server.Connect()
				holdOneRequest(t, gate, db, db.NewBucket(), 0)

				server.Signal(first)
				server.WaitUntilNotReady(20 * time.Second)
				if !server.IsRunning() {
					t.Fatal("the first signal alone ended the server, although a request is open")
				}
				server.Signal(second)
				if code := server.ExitCode(20 * time.Second); code == 0 {
					t.Error("exit code 0 looks like a complete shutdown, but a request was abandoned")
				}
			})
		}
	}
}

// waitUntilNobodyListens sends one request to each subject again and again until NATS reports for all of them that nobody is
// subscribed. The audit needs room for the requests that are not answered yet.
func waitUntilNobodyListens(t *testing.T, audit *load.Audit, db *harness.DB, bucket string) {
	t.Helper()
	harness.Eventually(t, 20*time.Second, "NATS delivers nothing more on any subject", func() error {
		before := audit.NoResponder()
		audit.MustSubmit(t, &nats.Msg{Subject: db.SubjectPrefix + ".config.getShardCount"}, nil)
		for shard := range db.Shards {
			audit.MustSubmit(t, db.ReadRequest(bucket, fmt.Sprintf("late-%d", shard), harness.OnShard(shard)), nil)
		}
		if err := db.Conn.Flush(); err != nil {
			return err
		}
		if silent := audit.NoResponder() - before; silent != 1+db.Shards {
			return fmt.Errorf("%d of %d subjects have no subscriber", silent, 1+db.Shards)
		}
		return nil
	})
}

// holdOneRequest closes the gate to the storage and returns once a read is stuck there. The audit has room for some more
// requests.
func holdOneRequest(t *testing.T, gate *harness.Gate, db *harness.DB, bucket string, more int) *load.Audit {
	t.Helper()
	waitForQueues(t, db, 0, 0)
	gate.Close()
	audit := load.NewAudit(t, db.Conn, 1+more)
	audit.MustSubmit(t, db.ReadRequest(bucket, "stuck"), nil)
	harness.Eventually(t, 10*time.Second, "the request is at the storage", func() error {
		if gate.Waiting() == 0 {
			return errors.New("it has not arrived")
		}
		return nil
	})
	return audit
}
