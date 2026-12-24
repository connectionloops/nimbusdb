package resilience

import (
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// TestServerRestartUnderLoad restarts the only server. Clients see "no responder" for a moment and never silence.
func TestServerRestartUnderLoad(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	server := lab.StartServer(nil)
	db := server.Connect()
	bucket := db.NewBucket()
	load := startTraffic(db, bucket)
	load.waitForProgress(t, 200)

	restart(t, server)
	load.waitForProgress(t, 200)

	load.finish(t)
	if load.unanswered > 0 {
		t.Errorf("%d requests were accepted but never answered", load.unanswered)
	}
	if load.noResponder == 0 {
		t.Error("no request met the restart, the test proves nothing")
	}
	worksOnEveryShard(t, db, bucket)
}

// TestRollingRestartIsInvisible restarts two servers one after the other, like a deployment does. No client request may
// fail in any way.
func TestRollingRestartIsInvisible(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	servers := []*harness.Server{lab.StartServer(nil), lab.StartServer(nil)}
	db := servers[0].Connect()
	load := startTraffic(db, db.NewBucket())
	load.waitForProgress(t, 200)

	for _, server := range servers {
		restart(t, server)
		load.waitForProgress(t, 200)
	}

	load.finish(t)
	if load.unanswered > 0 || load.noResponder > 0 || len(load.refused) > 0 {
		t.Errorf("a rolling restart must not be noticed, but: unanswered %d, no responder %d, refused %v",
			load.unanswered, load.noResponder, load.refused)
	}
}

// restart ends a server with SIGTERM, expects a clean exit, and starts it again.
func restart(t *testing.T, server *harness.Server) {
	t.Helper()
	server.Terminate()
	if code := server.ExitCode(30 * time.Second); code != 0 {
		t.Errorf("exit code %d after SIGTERM under load, want 0", code)
	}
	server.Start()
	server.WaitUntilReady()
}

// TestServerCrash kills one of two servers. Requests it held may stay unanswered, but the other one carries on, nothing
// acknowledged is lost, and the crashed one joins again.
func TestServerCrash(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	survivor, victim := lab.StartServer(nil), lab.StartServer(nil)
	db := survivor.Connect()
	load := startTraffic(db, db.NewBucket())
	load.waitForProgress(t, 200)

	victim.Kill()
	load.waitForProgress(t, 200)
	victim.Start()
	victim.WaitUntilReady()
	load.waitForProgress(t, 200)

	load.finish(t)
	if len(load.refused) > 0 {
		t.Errorf("the surviving server refused requests: %v", load.refused)
	}
	if handled := victim.HTTP.Metrics().Value("nimbusdb_requests_total", harness.Labels{"operation": "write"}); handled == 0 {
		t.Error("the restarted server gets no requests")
	}
}
