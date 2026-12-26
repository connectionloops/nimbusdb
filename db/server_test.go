package db

import (
	"NimbusDb/configurations"
	"NimbusDb/metrics"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

func TestNewServer_RequiresEveryDependency(t *testing.T) {
	cfg := testConfig()
	nc := connect(t, startNATS(t, &natsserver.Options{}).ClientURL())
	store, m, state := newFakeStore(), metrics.New(metrics.BuildInfo{}), allShards(cfg)

	if _, err := NewServer(cfg, nc, store, m, state); err != nil {
		t.Fatalf("NewServer with every dependency failed: %v", err)
	}
	attempts := map[string]func() (*Server, error){
		"config":     func() (*Server, error) { return NewServer(nil, nc, store, m, state) },
		"connection": func() (*Server, error) { return NewServer(cfg, nil, store, m, state) },
		"store":      func() (*Server, error) { return NewServer(cfg, nc, nil, m, state) },
		"metrics":    func() (*Server, error) { return NewServer(cfg, nc, store, nil, state) },
		"state":      func() (*Server, error) { return NewServer(cfg, nc, store, m, nil) },
	}
	withoutShards := *cfg
	withoutShards.ShardCount = 0
	attempts["shards"] = func() (*Server, error) { return NewServer(&withoutShards, nc, store, m, state) }
	for missing, attempt := range attempts {
		if server, err := attempt(); err == nil || server != nil {
			t.Errorf("NewServer without %s: server %v, error %v; want an error", missing, server, err)
		}
	}
}

func TestGetShardCount(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 7 })

	reply, err := h.client.Request("nimbus.config.getShardCount", nil, testWait)
	if err != nil {
		t.Fatalf("getShardCount failed: %v", err)
	}
	assertReply(t, reply, SuccessCode, `{"shardCount":7}`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="get_shard_count",status="200"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_request_duration_seconds_count{operation="get_shard_count"} 1`)
}

// Only the shards of the state are served, not every shard of the cluster.
func TestStart_SubscribesOnlyToShardsOfTheState(t *testing.T) {
	cfg := testConfig()
	natsURL := startNATS(t, &natsserver.Options{}).ClientURL()
	server, err := NewServer(cfg, connect(t, natsURL), newFakeStore(), metrics.New(metrics.BuildInfo{}), configurations.NewState([]uint16{1, 3}))
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = server.Shutdown(context.Background()) }()

	client := connect(t, natsURL)
	for shard, served := range map[int]bool{0: false, 1: true, 2: false, 3: true} {
		msg := writeRequest("f", "x")
		msg.Subject = fmt.Sprintf("nimbus.shards.%d.op", shard)
		_, err := client.RequestMsg(msg, testWait)
		if served && err != nil {
			t.Errorf("shard %d: request failed: %v", shard, err)
		}
		if !served && !errors.Is(err, nats.ErrNoResponders) {
			t.Errorf("shard %d: error = %v, want no responders", shard, err)
		}
	}
}

// A NATS account that may not subscribe to one of the subjects must stop the start.
// Otherwise the instance looks healthy while a shard is never served.
func TestStart_FailsWhenASubscriptionIsDenied(t *testing.T) {
	for _, denied := range []string{"nimbus.shards.2.op", "nimbus.config.getShardCount", "nimbus.>"} {
		t.Run(denied, func(t *testing.T) {
			natsURL := startNATS(t, &natsserver.Options{Users: []*natsserver.User{{
				Username: "nimbus", Password: "secret",
				Permissions: &natsserver.Permissions{Subscribe: &natsserver.SubjectPermission{Deny: []string{denied}}},
			}}}).ClientURL()
			cfg := testConfig()
			cfg.ShardCount = 4
			nc := connect(t, natsURL, nats.UserInfo("nimbus", "secret"))
			server, err := NewServer(cfg, nc, newFakeStore(), metrics.New(metrics.BuildInfo{}), allShards(cfg))
			if err != nil {
				t.Fatalf("NewServer failed: %v", err)
			}

			err = server.Start()
			if !errors.Is(err, nats.ErrPermissionViolation) {
				t.Fatalf("Start error = %v, want a permission violation", err)
			}

			// Start has cleaned up: no worker is left and no subscription answers.
			ctx, cancel := context.WithTimeout(context.Background(), testWait)
			defer cancel()
			if !waitFor(ctx, &server.workers) {
				t.Error("workers are still running after the failed start")
			}
			if nc.NumSubscriptions() != 0 {
				t.Errorf("%d subscriptions are left after the failed start", nc.NumSubscriptions())
			}
		})
	}
}

// With several NATS URLs, one server may refuse the credentials while another accepts
// them. nats.go keeps that refusal as the last error of the connection. It says
// nothing about the subscriptions and must not fail the start.
func TestStart_IgnoresAnErrorFromBeforeSubscribing(t *testing.T) {
	refusing := startNATS(t, &natsserver.Options{Username: "other", Password: "other"})
	accepting := startNATS(t, &natsserver.Options{Username: "nimbus", Password: "secret"})
	urls := refusing.ClientURL() + "," + accepting.ClientURL()
	cfg := testConfig()
	nc := connect(t, urls, nats.UserInfo("nimbus", "secret"), nats.DontRandomize())
	if !errors.Is(nc.LastError(), nats.ErrAuthorization) {
		t.Fatalf("last error after connecting = %v, want the refusal of the first server", nc.LastError())
	}
	server, err := NewServer(cfg, nc, newFakeStore(), metrics.New(metrics.BuildInfo{}), allShards(cfg))
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	if err = server.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if err = server.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
}

// A NATS account with a limit on subscriptions below what the instance needs must stop
// the start, for the same reason as a denied subscription.
func TestStart_FailsWhenTheServerLimitsSubscriptions(t *testing.T) {
	natsURL := startNATS(t, &natsserver.Options{MaxSubs: 1}).ClientURL()
	h := newHarnessOn(t, natsURL, nil)

	err := h.server.Start()
	if !errors.Is(err, nats.ErrMaxSubscriptionsExceeded) {
		t.Fatalf("Start error = %v, want exceeded subscriptions", err)
	}
}

func TestStart_FailsOnClosedConnection(t *testing.T) {
	h := newHarness(t, nil)
	h.server.nc.Close()

	err := h.server.Start()
	if err == nil || !strings.Contains(err.Error(), "failed to subscribe to nimbus.config.getShardCount") {
		t.Fatalf("Start error = %v, want a failed subscription", err)
	}
}

// Shutdown must answer everything NATS has delivered: the request a worker is busy
// with and the requests that wait in queues.
func TestShutdown_AnswersInFlightAndQueuedRequests(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) {
		cfg.Db.WorkerCount = 2
		cfg.Db.WorkerQueueSize = 64
	})
	entered, release := h.store.blockCalls()

	const count = 40
	var replies []func() *nats.Msg
	for i := 0; i < count; i++ {
		replies = append(replies, h.send(writeRequest(fmt.Sprintf("file-%d", i), fmt.Sprint(i))))
	}
	receive(t, entered, "a request to reach storage")
	h.delivered()

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		shutdownDone <- h.server.Shutdown(ctx)
	}()
	h.stopped = true

	// Storage is released only now, so the requests can only be answered if Shutdown waits for them.
	close(release)
	if err := receive(t, shutdownDone, "Shutdown"); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if calls := len(h.store.callList()); calls != count {
		t.Errorf("%d of %d requests reached storage before Shutdown returned", calls, count)
	}

	// Shutdown leaves the connection open, so its owner can still flush the replies.
	if err := h.server.nc.Flush(); err != nil {
		t.Fatalf("flush after Shutdown failed: %v", err)
	}
	for _, await := range replies {
		assertReply(t, await(), SuccessCode, okBody)
	}
	assertMetric(t, h.metrics, `nimbusdb_queued_requests 0`)
	assertMetric(t, h.metrics, `nimbusdb_in_flight_requests 0`)

	// Nothing is served any more.
	if _, err := h.client.RequestMsg(writeRequest("after", "x"), testWait); !errors.Is(err, nats.ErrNoResponders) {
		t.Errorf("request after Shutdown: error = %v, want no responders", err)
	}
	if _, err := h.client.Request("nimbus.config.getShardCount", nil, testWait); !errors.Is(err, nats.ErrNoResponders) {
		t.Errorf("getShardCount after Shutdown: error = %v, want no responders", err)
	}
}

// Messages NATS has delivered to the client library but not yet to a callback are
// part of "received": draining hands them to the callbacks before the queues close.
// Unsubscribing instead would throw them away and leave their clients without a reply.
func TestShutdown_AnswersMessagesStillPendingInTheClientLibrary(t *testing.T) {
	h := newHarness(t, nil)
	// The first callback is held up at its first step, reading the clock.
	// Everything sent after it piles up inside nats.go.
	entered, gate := make(chan struct{}), make(chan struct{})
	// Start reads the clock too, so the hold is armed only after it.
	var armed, held atomic.Bool
	h.server.now = func() time.Time {
		if armed.Load() && held.CompareAndSwap(false, true) {
			close(entered)
			<-gate
		}
		return time.Now()
	}
	h.start()
	armed.Store(true)

	const count = 50
	var replies []func() *nats.Msg
	for i := 0; i < count; i++ {
		replies = append(replies, h.send(writeRequest(fmt.Sprintf("file-%d", i), "x")))
	}
	receive(t, entered, "the first callback to start")
	// Another subscription answers, so the connection has read all messages sent before.
	if _, err := h.client.Request("nimbus.config.getShardCount", nil, testWait); err != nil {
		t.Fatalf("getShardCount failed: %v", err)
	}

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		shutdownDone <- h.server.Shutdown(ctx)
	}()
	h.stopped = true
	// Let the callback go on only after Shutdown has started to stop the subscription.
	shardSub := h.server.subs[1]
	eventually(t, "Shutdown to stop the subscription", func() bool { return !shardSub.IsValid() || shardSub.IsDraining() })
	close(gate)

	if err := receive(t, shutdownDone, "Shutdown"); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if err := h.server.nc.Flush(); err != nil {
		t.Fatalf("flush after Shutdown failed: %v", err)
	}
	for _, await := range replies {
		assertReply(t, await(), SuccessCode, okBody)
	}
}

// Shutdown in the middle of a burst: whatever was taken is answered, the rest is
// left to NATS, and nothing is carried out without an answer.
func TestShutdown_UnderLoadLosesNoRequest(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) {
		cfg.Db.WorkerCount = 4
		cfg.Db.WorkerQueueSize = 4096
	})

	const count = 2000
	var replies []func() *nats.Msg
	for i := 0; i < count; i++ {
		replies = append(replies, h.send(writeRequest(fmt.Sprintf("file-%d", i), "x")))
	}
	if err := h.client.Flush(); err != nil {
		t.Fatalf("flush failed: %v", err)
	}
	h.shutdown() // while messages are still on their way through the Server
	if err := h.server.nc.Flush(); err != nil {
		t.Fatalf("flush after Shutdown failed: %v", err)
	}

	// Every request is either carried out or was never taken (no responders): none is lost.
	answered := 0
	for _, await := range replies {
		reply := await()
		if reply.Header.Get(StatusHeader) == "200" {
			answered++
		} else if reply.Header.Get("Status") != "503" { // the "no responders" marker of NATS
			t.Fatalf("unexpected reply: header %v, body %q", reply.Header, reply.Data)
		}
	}
	if calls := len(h.store.callList()); calls != answered {
		t.Errorf("%d requests reached storage but %d were answered", calls, answered)
	}
}

func TestShutdown_ReportsRequestsItHadToAbandon(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.WorkerCount = 1 })
	entered, release := h.store.blockCalls() // a store that ignores the deadline
	defer close(release)

	h.send(writeRequest("a", "1"))
	receive(t, entered, "the first request to reach storage")
	h.send(writeRequest("b", "2"))
	h.send(writeRequest("c", "3"))
	h.delivered()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := h.server.Shutdown(ctx)
	h.stopped = true
	if err == nil || !strings.Contains(err.Error(), "workers were still busy, 2 requests left in queues") {
		t.Fatalf("Shutdown error = %v, want a report of the abandoned requests", err)
	}
}

// The queues are closed only after the last callback has returned. If Shutdown gives up
// while a callback still runs, it must leave the queues open: the callback would panic.
func TestShutdown_DoesNotCloseQueuesWhileACallbackRuns(t *testing.T) {
	h := startHarness(t, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	err := h.server.subscribe("test.slow", "group", func(msg *nats.Msg) {
		close(entered)
		<-release
		h.server.handleShardOperation(0, msg) // sends to a queue after Shutdown has given up
	})
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	if err := h.server.nc.Flush(); err != nil {
		t.Fatalf("flush failed: %v", err)
	}
	msg := writeRequest("late", "data")
	msg.Subject = "test.slow"
	await := h.send(msg)
	receive(t, entered, "the slow callback to start")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = h.server.Shutdown(ctx)
	h.stopped = true
	if err == nil || !strings.Contains(err.Error(), "subscriptions were still delivering messages") {
		t.Fatalf("Shutdown error = %v, want a report that callbacks were still running", err)
	}

	close(release)
	assertReply(t, await(), SuccessCode, okBody)
}

func TestDropped_CountsMessagesNATSDroppedForSlowSubscriptions(t *testing.T) {
	h := startHarness(t, nil)
	if dropped := h.server.Dropped(); dropped != 0 {
		t.Fatalf("Dropped = %d before any message", dropped)
	}

	// A subscription whose callback is stuck and that may hold one pending message.
	entered, release := make(chan struct{}, 100), make(chan struct{})
	if err := h.server.subscribe("test.stuck", "group", func(*nats.Msg) {
		entered <- struct{}{}
		<-release
	}); err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	stuck := h.server.subs[len(h.server.subs)-1]
	if err := stuck.SetPendingLimits(1, -1); err != nil {
		t.Fatalf("SetPendingLimits failed: %v", err)
	}
	if err := h.server.nc.Flush(); err != nil {
		t.Fatalf("flush failed: %v", err)
	}

	if err := h.client.Publish("test.stuck", nil); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	receive(t, entered, "the stuck callback to start")
	// The message in the stuck callback still counts as pending, so none of these fits.
	for i := 0; i < 10; i++ {
		if err := h.client.Publish("test.stuck", nil); err != nil {
			t.Fatalf("publish failed: %v", err)
		}
	}
	h.delivered() // the Server's connection has read everything sent before

	if dropped := h.server.Dropped(); dropped != 10 {
		t.Errorf("Dropped = %d, want 10", dropped)
	}
	assertMetric(t, h.metrics, `nimbusdb_dropped_messages_total 10`)

	close(release)
	h.shutdown()
	if dropped := h.server.Dropped(); dropped != 0 {
		t.Errorf("Dropped = %d after Shutdown, want 0 for closed subscriptions", dropped)
	}
}

// A message that was published instead of requested has no reply subject.
// It is carried out all the same, and counted.
func TestMessageWithoutReplySubject_IsProcessed(t *testing.T) {
	h := startHarness(t, nil)

	if err := h.client.PublishMsg(writeRequest("f", "published")); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	// Requests for one object run in order, so this read comes after the write.
	assertReply(t, h.request(readRequest("f")), SuccessCode, "published")
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="write",status="200"} 1`)
}

// A reply NATS refuses to send is logged and still counted; the worker goes on.
func TestReply_SurvivesAFailedPublish(t *testing.T) {
	h := startHarness(t, nil)
	tooLarge := make([]byte, h.server.nc.MaxPayload()+1)
	req := request{msg: &nats.Msg{Subject: "nimbus.shards.0.op", Reply: "somewhere"}, operation: metrics.OperationRead, received: time.Now()}

	h.server.reply(req, response{status: SuccessCode, body: tooLarge})

	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="read",status="200"} 1`)
	assertReply(t, h.request(writeRequest("f", "x")), SuccessCode, okBody)
}

// When the connection is already gone there is nothing to drain, but the workers
// still have to finish and Shutdown has to return.
func TestShutdown_AfterTheConnectionWasClosed(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(writeRequest("f", "x")), SuccessCode, okBody)

	h.server.nc.Close()
	h.shutdown()

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if !waitFor(ctx, &h.server.workers) {
		t.Error("workers are still running after Shutdown")
	}
}

// During a NATS outage there is nothing to drain. Shutdown must not wait for the
// NATS server then (nats.go would wait ten seconds), but still finish queued work.
func TestShutdown_DuringNATSOutageDoesNotWaitForTheServer(t *testing.T) {
	natsServer := startNATS(t, &natsserver.Options{})
	h := newHarnessOn(t, natsServer.ClientURL(), nil).start()
	entered, release := h.store.blockCalls()
	h.send(writeRequest("f", "x"))
	receive(t, entered, "the request to reach storage")

	natsServer.Shutdown()
	natsServer.WaitForShutdown()
	eventually(t, "the Server to notice the outage", func() bool { return !h.server.nc.IsConnected() })
	close(release)

	started := time.Now()
	h.shutdown()
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("Shutdown took %v during a NATS outage", elapsed)
	}
	if _, stored := h.store.object("bucket/f/0.bin"); !stored {
		t.Error("the request that was in flight was not finished")
	}
}
