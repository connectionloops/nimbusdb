// Package stress pushes NimbusDb far beyond its capacity and checks that it stays honest: quick refusals, no lost,
// doubled or mixed-up reply, no lost or reordered write, bounded memory, and normal service as soon as the load is gone.
//
// The tests run one after the other, because each wants the machine for itself. Together they take about
// E2E_STRESS_DURATION.
package stress

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// TestMain refuses to start without a stack and a server image.
func TestMain(m *testing.M) {
	harness.RunSuite(m, harness.SharedStackIsUp, harness.ServerImageExists)
}

// share returns the part of the configured suite duration that one test gets.
func share(t *testing.T, part float64) time.Duration {
	t.Helper()
	return time.Duration(part * float64(harness.Duration(t, "E2E_STRESS_DURATION", time.Minute)))
}

// requestTimeout is the default of the server. The shared stack must not change it for this suite.
const requestTimeout = 10 * time.Second

// keySpace is a set of numbered objects together with the ledger of what was written to them.
type keySpace struct {
	*load.Ledger
	// db builds the requests.
	db *harness.DB
	// keys is the number of objects.
	keys int
}

// newKeySpace makes a set of objects, none of which exists, in a bucket of its own.
func newKeySpace(db *harness.DB, keys, size int, timeout time.Duration) *keySpace {
	return &keySpace{Ledger: load.NewLedger(db.NewBucket(), size, timeout), db: db, keys: keys}
}

// name returns the object name of a key. A few thousand names reach every one of 256 shards.
func (k *keySpace) name(key int) string { return fmt.Sprintf("key/%d", key) }

// flood sends random reads and writes over several connections, as fast as the window of unanswered requests allows.
// Each key belongs to one connection. So its requests reach the server in the order of sending, and the ledger knows
// what every read must return.
func (k *keySpace) flood(t *testing.T, connections, unanswered int, duration time.Duration) load.Result {
	t.Helper()
	results := make([]load.Result, connections)
	var senders sync.WaitGroup
	for i := range connections {
		audit := load.NewAudit(t, harness.Dial(t, k.db.Endpoints), unanswered/connections)
		senders.Go(func() {
			for started := time.Now(); time.Since(started) < duration; {
				key := rand.IntN(k.keys/connections)*connections + i
				submit := k.SubmitRead
				if rand.IntN(2) == 0 {
					submit = k.SubmitWrite
				}
				if err := submit(audit, k.db, k.name(key)); err != nil {
					t.Errorf("send request: %v", err)
					break
				}
			}
			results[i] = audit.Finish(3 * requestTimeout)
		})
	}
	senders.Wait()
	return load.Merge(results...)
}

// verify compares the storage with the ledger.
func (k *keySpace) verify(t *testing.T) {
	t.Helper()
	acknowledged := k.Verify(t, k.db.Storage)
	t.Logf("%d acknowledged writes checked in the storage", acknowledged)
	if acknowledged == 0 {
		t.Error("no write was acknowledged, the test proves nothing")
	}
}

// observeRefusals runs a few ordinary clients next to a flood and returns how long each 503 took. They have their own
// connection and wait for every reply. The flooding connections cannot measure this: their latency also contains the
// thousands of messages they have queued themselves, on the way to NATS and back.
func observeRefusals(t *testing.T, db *harness.DB, duration time.Duration) load.Latencies {
	t.Helper()
	own := db.For(t)
	own.Conn = harness.Dial(t, db.Endpoints)
	bucket := db.NewBucket()
	objects := load.NewLedger(bucket, 1024, requestTimeout)
	observed := load.Closed(func(number int) error {
		// Every write has an object of its own, because these clients would overtake each other.
		file := fmt.Sprintf("observer/%d", number)
		body, answered := objects.Write(file)
		reply := own.Write(bucket, file, body)
		if reply.Err != nil {
			t.Errorf("an observer got no valid reply: %v", reply.Err)
		}
		answered(reply.Status)
		if reply.Status != harness.Busy {
			return fmt.Errorf("status %d", reply.Status)
		}
		return nil
	}, 8, duration)
	t.Logf("observers: %d refusals (%s), others %v", len(observed.Succeeded), observed.Succeeded.Summary(), observed.Errors)
	objects.Verify(t, db.Storage)
	return observed.Succeeded
}

// withoutPointCache starts a server of its own for a test that measures how much memory requests need. A point cache would
// hide that: it may keep 256 MiB by default, on the shared stack also of objects from earlier tests. What the cache itself
// needs is checked by TestPointCacheStaysInItsBudget.
func withoutPointCache(t *testing.T) *harness.DB {
	t.Helper()
	return harness.NewLab(t).StartServer(harness.Env{"DB_POINT_CACHE_MB": "0"}).Connect()
}

// watchMemory samples the resident memory of the server until the returned function is called, which gives the peak in
// MiB.
func watchMemory(db *harness.DB) (peak func() float64) {
	stop, done := make(chan struct{}), make(chan float64)
	go func() {
		highest := 0.0
		for {
			// A failed scrape under heavy load is no reason to stop watching.
			if metrics, err := db.HTTP.Scrape(); err == nil {
				highest = max(highest, metrics.Value(harness.ResidentMemory, nil)/(1<<20))
			}
			select {
			case <-stop:
				done <- highest
				return
			case <-time.After(250 * time.Millisecond):
			}
		}
	}()
	return func() float64 { close(stop); return <-done }
}

// recovers asserts that the server is idle and quick right after the load, without a restart.
func recovers(t *testing.T, db *harness.DB) {
	t.Helper()
	harness.Eventually(t, 15*time.Second, "all queues are empty", func() error {
		metrics, err := db.HTTP.Scrape()
		if err != nil {
			return err
		}
		if queued, running := metrics.Value(harness.QueuedRequests, nil), metrics.Value(harness.InFlightRequests, nil); queued != 0 || running != 0 {
			return fmt.Errorf("%v queued and %v in flight", queued, running)
		}
		return nil
	})
	bucket := db.NewBucket()
	var latencies load.Latencies
	for number := range 200 {
		file, body := fmt.Sprintf("after/%d", number), harness.RandomBytes(1024)
		latencies = append(latencies,
			db.Write(bucket, file, body).IsAcknowledged().Elapsed,
			db.Read(bucket, file).Returns(body).Elapsed)
	}
	t.Logf("after the load: %s", latencies.Summary())
	limit := harness.Duration(t, "E2E_STRESS_MAX_RECOVERED_P99", time.Second)
	if p99 := latencies.Percentile(99); p99 > limit {
		t.Errorf("p99 is still %v after the load, want at most %v", p99, limit)
	}
	if lost := db.HTTP.Metrics().Value(harness.DroppedMessages, nil); lost != 0 {
		t.Errorf("the server dropped %v messages without an answer", lost)
	}
	if !db.HTTP.IsReady() {
		t.Error("the server is not ready after the load")
	}
}

// TestOverload keeps up to 20,000 small requests open, about twenty times what the default queues can hold.
func TestOverload(t *testing.T) {
	db := withoutPointCache(t)
	keys := newKeySpace(db, 5000, 1024, requestTimeout)
	peak := watchMemory(db)

	duration := share(t, 0.3)
	var refusals load.Latencies
	var observers sync.WaitGroup
	observers.Go(func() { refusals = observeRefusals(t, db, duration) })
	result := keys.flood(t, 4, 20_000, duration)
	observers.Wait()

	memory := peak()
	t.Logf("%v, peak memory %.0f MiB", result, memory)
	if memory == 0 {
		t.Error("the memory of the server was never measured")
	}
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK, harness.NotFound, harness.Busy)
	if result.NoResponder > 0 {
		t.Errorf("%d requests found no responder, a subscription was lost", result.NoResponder)
	}
	if result.ByStatus[harness.OK] == 0 || result.ByStatus[harness.Busy] == 0 {
		t.Error("an overloaded server must still do useful work and refuse the rest")
	}
	limit := harness.Duration(t, "E2E_STRESS_MAX_503_P99", 2*time.Second)
	if p99 := refusals.Percentile(99); len(refusals) == 0 || p99 > limit {
		t.Errorf("p99 of %d refusals is %v, want at least one refusal and at most %v", len(refusals), p99, limit)
	}
	if limit := harness.Number(t, "E2E_STRESS_MAX_MEMORY_MIB", 512); memory > limit {
		t.Errorf("peak memory %.0f MiB, want at most %.0f MiB", memory, limit)
	}
	recovers(t, db)
	keys.verify(t)
}

// TestHotKey aims far more requests at one object than one worker can handle, while other clients work normally. The
// hot object may be refused; the others must hardly notice.
func TestHotKey(t *testing.T) {
	db := harness.OpenShared(t)
	hot := newKeySpace(db, 1, 1024, requestTimeout)
	others := newKeySpace(db, 1000, 1024, requestTimeout)
	duration := share(t, 0.1)

	var hotResult, otherResult load.Result
	var floods sync.WaitGroup
	floods.Go(func() { hotResult = hot.flood(t, 1, 1000, duration) })
	floods.Go(func() { otherResult = others.flood(t, 1, 20, duration) })
	floods.Wait()

	t.Logf("hot object: %v", hotResult)
	t.Logf("other objects: %v", otherResult)
	hotResult.EveryRequestAnsweredOnce(t)
	otherResult.EveryRequestAnsweredOnce(t)
	hotResult.OnlyStatuses(t, harness.OK, harness.NotFound, harness.Busy)
	if hotResult.ByStatus[harness.OK] == 0 {
		t.Error("the hot object was never served")
	}
	// Objects that share the worker of the hot one are refused too. With 64 workers that is one object in 64.
	if refused := float64(otherResult.ByStatus[harness.Busy]) / float64(otherResult.Sent); refused > 0.1 {
		t.Errorf("%.0f%% of the requests for other objects were refused, want at most 10%%", 100*refused)
	}
	recovers(t, db)
	hot.verify(t)
	others.verify(t)
}

// TestManyShards spreads load over the largest allowed number of shards.
func TestManyShards(t *testing.T) {
	db := harness.NewLab(t).StartServer(harness.Env{"SHARD_COUNT": "256"}).Connect()
	if db.Shards != 256 {
		t.Fatalf("the server has %d shards, want 256", db.Shards)
	}
	keys := newKeySpace(db, 5000, 1024, requestTimeout)

	result := keys.flood(t, 4, 400, share(t, 0.15))

	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK, harness.NotFound, harness.Busy)
	if result.NoResponder > 0 {
		t.Errorf("%d requests found no responder", result.NoResponder)
	}
	recovers(t, db)
	keys.verify(t)
}

// TestLargeObjects moves objects of the largest size that NATS can carry, more of them at once than the server has
// workers.
func TestLargeObjects(t *testing.T) {
	db := withoutPointCache(t)
	// The name of the bucket is as long as that of every other test bucket, and "key/100" is the longest object name.
	size := db.LargestWrite(db.NewBucket(), "key/100")
	keys := newKeySpace(db, 100, size, requestTimeout)
	peak := watchMemory(db)

	result := keys.flood(t, 4, 100, share(t, 0.15))

	memory := peak()
	t.Logf("%v, objects of %d bytes, peak memory %.0f MiB", result, size, memory)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK, harness.NotFound, harness.Busy)
	if result.ByStatus[harness.OK] == 0 {
		t.Error("no large object was served")
	}
	// At most 100 requests of 1 MiB are open. Each may exist more than once on its way through the server.
	if limit := harness.Number(t, "E2E_STRESS_MAX_LARGE_MEMORY_MIB", 256); memory == 0 || memory > limit {
		t.Errorf("peak memory %.0f MiB, want more than 0 and at most %.0f MiB", memory, limit)
	}
	recovers(t, db)
	keys.verify(t)
}

// TestMemoryIsBoundedWhenStorageHangs sends 400 MiB of writes while the storage is frozen. Only what fits the queues may
// stay in memory; the rest must be refused at once and forgotten.
func TestMemoryIsBoundedWhenStorageHangs(t *testing.T) {
	const workers, queueSize, writes = 4, 4, 400
	const requestTimeout = 8 * time.Second
	lab := harness.NewLab(t)
	db := lab.StartServer(harness.Env{
		"DB_WORKER_COUNT": strconv.Itoa(workers), "DB_WORKER_QUEUE_SIZE": strconv.Itoa(queueSize),
		"DB_REQUEST_TIMEOUT": requestTimeout.String(),
	}).Connect()
	keys := newKeySpace(db, writes, db.LargestWrite(db.NewBucket(), "key/400"), requestTimeout)

	lab.Storage.Pause()
	peak := watchMemory(db)
	audit := load.NewAudit(t, db.Conn, writes)
	for key := range writes {
		if err := keys.SubmitWrite(audit, db, keys.name(key)); err != nil {
			t.Fatal(err)
		}
	}
	result := audit.Finish(3 * requestTimeout)
	memory := peak()

	t.Logf("%v, peak memory %.0f MiB", result, memory)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.Busy)
	// The queues hold at most 20 MiB here. The rest of the allowance is for the runtime and network buffers.
	if limit := harness.Number(t, "E2E_STRESS_MAX_HANG_MEMORY_MIB", 200); memory == 0 || memory > limit {
		t.Errorf("peak memory %.0f MiB, want more than 0 and at most %.0f MiB", memory, limit)
	}
	lab.Storage.Unpause()
	lab.WaitForStorage()
	recovers(t, db)
	// No write was acknowledged. Those that had reached the storage may be there, but only whole.
	keys.Verify(t, db.Storage)
}
