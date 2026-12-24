// Package stress pushes NimbusDb far beyond its capacity and checks that it stays honest: quick refusals, no lost,
// doubled or mixed-up reply, bounded memory, and normal service as soon as the load is gone.
//
// The tests run one after the other, because each wants the machine for itself. Together they take about
// E2E_STRESS_DURATION.
package stress

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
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

// keySpace is a set of objects whose content follows from their number. Any reply can be verified without remembering
// what was written, even when the outcome of a write is unknown.
type keySpace struct {
	// bucket holds the objects.
	bucket string
	// keys is the number of objects.
	keys int
	// size is the length of each object in bytes.
	size int
	// stored remembers which objects certainly exist, by number.
	stored sync.Map
}

// name returns the object name of a key.
func (k *keySpace) name(key int) string { return fmt.Sprintf("key/%d", key) }

// body returns the content of a key: its number over and over, so a byte from another object stands out anywhere.
func (k *keySpace) body(key int) []byte {
	pattern := strconv.Itoa(key) + "|"
	return []byte(strings.Repeat(pattern, k.size/len(pattern)+1)[:k.size])
}

// submitWrite sends a write of a key and remembers when it is acknowledged.
func (k *keySpace) submitWrite(audit *load.Audit, db *harness.DB, key int) error {
	return audit.Submit(db.WriteRequest(k.bucket, k.name(key), k.body(key)), func(status int, body []byte) error {
		if status != harness.OK {
			return nil
		}
		k.stored.Store(key, true)
		return harness.CheckWriteBody(body)
	})
}

// submitRead sends a read of a key. An object that was acknowledged before must be found, and its content must be right.
func (k *keySpace) submitRead(audit *load.Audit, db *harness.DB, key int) error {
	_, mustExist := k.stored.Load(key)
	return audit.Submit(db.ReadRequest(k.bucket, k.name(key)), func(status int, body []byte) error {
		if status == harness.NotFound && mustExist {
			return fmt.Errorf("key %d was acknowledged but is not found", key)
		}
		if status == harness.OK && !bytes.Equal(body, k.body(key)) {
			return fmt.Errorf("key %d returned %s", key, harness.Preview(body))
		}
		return nil
	})
}

// flood sends random reads and writes over several connections, as fast as the window of unanswered requests allows.
func (k *keySpace) flood(t *testing.T, db *harness.DB, connections, unanswered int, duration time.Duration) load.Result {
	t.Helper()
	results := make([]load.Result, connections)
	var senders sync.WaitGroup
	for i := range connections {
		own := db.For(t)
		own.Conn = harness.Dial(t, db.Endpoints)
		audit := load.NewAudit(t, own.Conn, unanswered/connections)
		senders.Go(func() {
			for started := time.Now(); time.Since(started) < duration; {
				key := rand.IntN(k.keys)
				submit := k.submitRead
				if rand.IntN(2) == 0 {
					submit = k.submitWrite
				}
				if err := submit(audit, own, key); err != nil {
					t.Errorf("send request: %v", err)
					break
				}
			}
			results[i] = audit.Finish(30 * time.Second)
		})
	}
	senders.Wait()
	return load.Merge(results...)
}

// observeRefusals runs a few ordinary clients next to a flood and returns how long each 503 took. They have their own
// connection and wait for every reply. The flooding connections cannot measure this: their latency also contains the
// thousands of messages they have queued themselves, on the way to NATS and back.
func (k *keySpace) observeRefusals(t *testing.T, db *harness.DB, duration time.Duration) load.Latencies {
	t.Helper()
	own := db.For(t)
	own.Conn = harness.Dial(t, db.Endpoints)
	observed := load.Closed(func(number int) error {
		key := number % k.keys
		reply := own.Write(k.bucket, k.name(key), k.body(key))
		if reply.Err != nil {
			t.Errorf("an observer got no valid reply: %v", reply.Err)
		}
		if reply.Status != harness.Busy {
			return fmt.Errorf("status %d", reply.Status)
		}
		return nil
	}, 8, duration)
	t.Logf("observers: %d refusals (%s), others %v", len(observed.Succeeded), observed.Succeeded.Summary(), observed.Errors)
	return observed.Succeeded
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
				highest = max(highest, metrics.Value("process_resident_memory_bytes", nil)/(1<<20))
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
func recovers(t *testing.T, db *harness.DB, keys *keySpace) {
	t.Helper()
	harness.Eventually(t, 15*time.Second, "all queues are empty", func() error {
		metrics, err := db.HTTP.Scrape()
		if err != nil {
			return err
		}
		queued := metrics.Value("nimbusdb_queued_requests", nil)
		running := metrics.Value("nimbusdb_in_flight_requests", nil)
		if queued != 0 || running != 0 {
			return fmt.Errorf("%v queued and %v in flight", queued, running)
		}
		return nil
	})
	var latencies load.Latencies
	for key := range 200 {
		latencies = append(latencies,
			db.Write(keys.bucket, keys.name(key), keys.body(key)).IsAcknowledged().Elapsed,
			db.Read(keys.bucket, keys.name(key)).Returns(keys.body(key)).Elapsed)
	}
	t.Logf("after the load: %s", latencies.Summary())
	limit := harness.Duration(t, "E2E_STRESS_MAX_RECOVERED_P99", time.Second)
	if p99 := latencies.Percentile(99); p99 > limit {
		t.Errorf("p99 is still %v after the load, want at most %v", p99, limit)
	}
	if lost := db.HTTP.Metrics().Value("nimbusdb_dropped_messages_total", nil); lost != 0 {
		t.Errorf("the server dropped %v messages without an answer", lost)
	}
	if !db.HTTP.IsReady() {
		t.Error("the server is not ready after the load")
	}
}

// TestOverload keeps up to 20,000 small requests open, about twenty times what the default queues can hold.
func TestOverload(t *testing.T) {
	db := harness.OpenShared(t)
	keys := &keySpace{bucket: db.NewBucket(), keys: 5000, size: 1024}
	peak := watchMemory(db)

	duration := share(t, 0.4)
	var refusals load.Latencies
	var observers sync.WaitGroup
	observers.Go(func() { refusals = keys.observeRefusals(t, db, duration) })
	result := keys.flood(t, db, 4, 20_000, duration)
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
	recovers(t, db, keys)
}

// TestHotKey aims far more requests at one object than one worker can handle, while other clients work normally. The
// hot object may be refused; the others must hardly notice.
func TestHotKey(t *testing.T) {
	db := harness.OpenShared(t)
	hot := &keySpace{bucket: db.NewBucket(), keys: 1, size: 1024}
	others := &keySpace{bucket: db.NewBucket(), keys: 1000, size: 1024}
	duration := share(t, 0.2)

	var hotResult, otherResult load.Result
	var floods sync.WaitGroup
	floods.Go(func() { hotResult = hot.flood(t, db, 2, 1000, duration) })
	floods.Go(func() { otherResult = others.flood(t, db, 1, 20, duration) })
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
	recovers(t, db, others)
}

// TestManyShards spreads load over the largest allowed number of shards.
func TestManyShards(t *testing.T) {
	db := harness.NewLab(t).StartServer(harness.Env{"SHARD_COUNT": "256"}).Connect()
	if db.Shards != 256 {
		t.Fatalf("the server has %d shards, want 256", db.Shards)
	}
	keys := &keySpace{bucket: db.NewBucket(), keys: 5000, size: 1024}

	result := keys.flood(t, db, 4, 400, share(t, 0.2))

	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK, harness.NotFound, harness.Busy)
	if result.NoResponder > 0 {
		t.Errorf("%d requests found no responder", result.NoResponder)
	}
	recovers(t, db, keys)
}

// TestLargeObjects moves objects of the largest size that NATS can carry, more of them at once than the server has
// workers.
func TestLargeObjects(t *testing.T) {
	db := harness.OpenShared(t)
	keys := &keySpace{bucket: db.NewBucket(), keys: 100}
	keys.size = db.LargestWrite(keys.bucket, keys.name(keys.keys))
	peak := watchMemory(db)

	result := keys.flood(t, db, 4, 100, share(t, 0.2))

	memory := peak()
	t.Logf("%v, objects of %d bytes, peak memory %.0f MiB", result, keys.size, memory)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK, harness.NotFound, harness.Busy)
	if result.ByStatus[harness.OK] == 0 {
		t.Error("no large object was served")
	}
	// At most 100 requests of 1 MiB are open. Each may exist more than once on its way through the server.
	if limit := harness.Number(t, "E2E_STRESS_MAX_LARGE_MEMORY_MIB", 256); memory == 0 || memory > limit {
		t.Errorf("peak memory %.0f MiB, want more than 0 and at most %.0f MiB", memory, limit)
	}
	recovers(t, db, keys)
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
	keys := &keySpace{bucket: db.NewBucket(), keys: writes}
	keys.size = db.LargestWrite(keys.bucket, keys.name(writes))

	lab.Storage.Pause()
	peak := watchMemory(db)
	audit := load.NewAudit(t, db.Conn, writes)
	for key := range writes {
		if err := keys.submitWrite(audit, db, key); err != nil {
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
	recovers(t, db, &keySpace{bucket: keys.bucket, keys: 200, size: 1024})
}
