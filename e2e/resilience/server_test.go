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
	clients := startTraffic(db, bucket)
	clients.waitForProgress(t, 200)

	restart(t, server)
	clients.waitForProgress(t, 200)

	clients.finish(t)
	if clients.unanswered > 0 {
		t.Errorf("%d requests were accepted but never answered", clients.unanswered)
	}
	if clients.noResponder == 0 {
		t.Error("no request met the restart, the test proves nothing")
	}
	worksOnEveryShard(t, db, bucket)
}

// TestRollingRestartIsInvisible restarts two servers one after the other, like a deployment does. No client request may
// fail in any way.
func TestRollingRestartIsInvisible(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	servers := []*harness.Server{lab.StartServer(noPointCache), lab.StartServer(noPointCache)}
	db := servers[0].Connect()
	clients := startTraffic(db, db.NewBucket())
	clients.waitForProgress(t, 200)

	for _, server := range servers {
		restart(t, server)
		clients.waitForProgress(t, 200)
	}

	clients.finish(t)
	if clients.unanswered > 0 || clients.noResponder > 0 || len(clients.refused) > 0 {
		t.Errorf("a rolling restart must not be noticed, but: unanswered %d, no responder %d, refused %v",
			clients.unanswered, clients.noResponder, clients.refused)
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
	survivor, victim := lab.StartServer(noPointCache), lab.StartServer(noPointCache)
	db := survivor.Connect()
	clients := startTraffic(db, db.NewBucket())
	clients.waitForProgress(t, 200)

	victim.Kill()
	clients.waitForProgress(t, 200)
	victim.Start()
	victim.WaitUntilReady()
	clients.waitForProgress(t, 200)

	clients.finish(t)
	if len(clients.refused) > 0 {
		t.Errorf("the surviving server refused requests: %v", clients.refused)
	}
	if handled := victim.HTTP.Metrics().Value(harness.RequestsTotal, harness.Labels{"operation": "write"}); handled == 0 {
		t.Error("the restarted server gets no requests")
	}
}
