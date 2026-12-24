package resilience

import (
	"fmt"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// TestNATSRestart covers a short outage: not ready while NATS is away, still alive, ready and complete afterwards.
func TestNATSRestart(t *testing.T) {
	t.Parallel()
	surviveNATSOutage(t, 3*time.Second)
}

// TestNATSOutageLongerThanTwoMinutes covers an outage that outlasts the usual limits of NATS clients, which give up
// after 60 attempts, two seconds apart. NimbusDb must never give up. E2E_LONG_OUTAGE changes the length.
func TestNATSOutageLongerThanTwoMinutes(t *testing.T) {
	t.Parallel()
	surviveNATSOutage(t, harness.Duration(t, "E2E_LONG_OUTAGE", 150*time.Second))
}

// surviveNATSOutage stops NATS for a while and checks the server before, during and after.
func surviveNATSOutage(t *testing.T, length time.Duration) {
	t.Helper()
	lab := harness.NewLab(t)
	server := lab.StartServer(nil)
	db := server.Connect()
	bucket := db.NewBucket()
	worksOnEveryShard(t, db, bucket)

	lab.NATS.Stop()
	server.WaitUntilNotReady(5 * time.Second)
	db.HTTP.WaitForMetrics("nimbusdb_nats_connected is 0", func(metrics harness.Metrics) error {
		if connected := metrics.Value("nimbusdb_nats_connected", nil); connected != 0 {
			return fmt.Errorf("it is %v while NATS is down", connected)
		}
		return nil
	})
	time.Sleep(length)
	if !db.HTTP.IsAlive() || !db.HTTP.IsNotReady() {
		t.Error("during the outage /health must answer 200 and /ready 503")
	}

	lab.NATS.Start()
	back := time.Now()
	server.WaitUntilReady()
	if took := time.Since(back); took > recovery {
		t.Errorf("ready %v after NATS came back, want at most %v", took, recovery)
	}
	worksOnEveryShard(t, db, bucket)
	db.HTTP.WaitForMetrics("the reconnect is counted", func(metrics harness.Metrics) error {
		connected, reconnects := metrics.Value("nimbusdb_nats_connected", nil), metrics.Value("nimbusdb_nats_reconnects_total", nil)
		if connected != 1 || reconnects != 1 {
			return fmt.Errorf("connected is %v and reconnects is %v, want 1 and 1", connected, reconnects)
		}
		return nil
	})
}

// TestNATSRejectsTheLoginForAWhile covers a mistake in the NATS configuration that somebody corrects later. Clients
// usually give up when the same login is refused twice in a row.
func TestNATSRejectsTheLoginForAWhile(t *testing.T) {
	t.Parallel()
	config := func(serverPassword string) string {
		return fmt.Sprintf(`port: 4222
authorization { users = [ { user: tester, password: tester }, { user: server, password: %s } ] }`, serverPassword)
	}
	lab := harness.NewSecuredLab(t, harness.NATSAccess{Config: config("right"), Login: "tester:tester"})
	server := lab.StartServer(harness.Env{"NATS_URL": "nats://server:right@nats:4222"})
	db := server.Connect()
	bucket := db.NewBucket()

	lab.ReconfigureNATS(config("changed"))
	server.WaitUntilNotReady(10 * time.Second)
	time.Sleep(15 * time.Second)
	if !db.HTTP.IsAlive() {
		t.Fatal("the server gave up while its login was refused")
	}

	lab.ReconfigureNATS(config("right"))
	server.WaitUntilReady()
	worksOnEveryShard(t, db, bucket)
}

// TestNATSRestartUnderLoad covers clients that keep sending through the outage. What they lose is known to them, and
// what was acknowledged stays.
func TestNATSRestartUnderLoad(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	server := lab.StartServer(nil)
	db := server.Connect()
	load := startTraffic(db, db.NewBucket())
	load.waitForProgress(t, 200)
	lab.NATS.Stop()
	lab.NATS.Start()
	server.WaitUntilReady()
	load.waitForProgress(t, 200)
	load.finish(t)
}

// TestShutdownDuringNATSOutage covers an orchestrator that stops the server while NATS is away. The drain cannot
// succeed then, but the time limit still holds.
func TestShutdownDuringNATSOutage(t *testing.T) {
	t.Parallel()
	const shutdownTimeout = 5 * time.Second
	lab := harness.NewLab(t)
	server := lab.StartServer(harness.Env{"SHUTDOWN_TIMEOUT": shutdownTimeout.String()})
	lab.NATS.Stop()
	server.WaitUntilNotReady(5 * time.Second)

	server.Terminate()
	terminated := time.Now()
	code := server.ExitCode(shutdownTimeout + 5*time.Second)
	took := time.Since(terminated)
	t.Logf("exit code %d after %v", code, took.Round(time.Millisecond))
	// No request is open, so a quick end is a clean one. A server that insists on draining runs into the limit.
	if timedOut := took > shutdownTimeout-time.Second; code != 0 && (code != 1 || !timedOut) {
		t.Errorf("exit code %d after %v, want 0, or 1 when the limit of %v is reached", code, took, shutdownTimeout)
	}
}
