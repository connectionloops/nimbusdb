package stress

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// TestLines floods the shared stack with line writes and short line reads. One line in two hundred gets half of the
// requests, so there is one very busy worker, and many lines that hardly wait. Afterwards every acknowledged object must be
// at its position, once.
func TestLines(t *testing.T) {
	const lines, connections, unanswered = 200, 4, 2000
	db := harness.OpenShared(t)
	ledger := load.NewLineLedger(db.NewBucket(), 512)
	name := func() string {
		if rand.IntN(2) == 0 {
			return "hot"
		}
		return fmt.Sprintf("line/%d", rand.IntN(lines))
	}
	duration := share(t, 0.2)
	results := make([]load.Result, connections)
	var senders sync.WaitGroup
	for i := range connections {
		audit := load.NewAudit(t, harness.Dial(t, db.Endpoints), unanswered/connections)
		senders.Go(func() {
			for started := time.Now(); time.Since(started) < duration; {
				var err error
				if rand.IntN(4) == 0 {
					err = ledger.SubmitRead(audit, db, name(), harness.From(1+rand.IntN(20)), harness.Limit(5))
				} else {
					err = ledger.SubmitWrite(audit, db, name())
				}
				if err != nil {
					t.Errorf("send request: %v", err)
					break
				}
			}
			results[i] = audit.Finish(3 * requestTimeout)
		})
	}
	senders.Wait()

	result := load.Merge(results...)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK, harness.NotFound, harness.Busy)
	if result.ByStatus[harness.OK] == 0 || result.ByStatus[harness.Busy] == 0 {
		t.Error("an overloaded server must still do useful work and refuse the rest")
	}
	recovers(t, db)
	if acknowledged := ledger.Verify(t, db.Storage); acknowledged == 0 {
		t.Error("no line write was acknowledged, the test proves nothing")
	} else {
		t.Logf("%d acknowledged line writes checked in the storage", acknowledged)
	}
	ledger.VerifyThrough(t, db)
}

// TestLargePages lets many clients read pages of the largest objects at the same time. A page is up to 8 MiB, so this is
// where a server that reads ahead without a limit runs out of memory.
func TestLargePages(t *testing.T) {
	const clients, objects = 24, 30
	db := withoutPointCache(t)
	bucket := db.NewBucket()
	line := make([][]byte, objects)
	for i := range line {
		line[i] = harness.RandomBytes(db.LargestLineWrite())
	}
	db.Storage.PutLine(bucket, "large", 1, line...)
	peak := watchMemory(db)
	results := load.Closed(func(number int) error {
		client := db.For(t)
		client.Conn = harness.Dial(t, db.Endpoints)
		defer client.Conn.Close()
		from := 1 + number%objects
		page := client.LineRead(bucket, "large", harness.From(from))
		if page.Err == nil && page.Status == harness.Busy && len(page.Objects) == 0 {
			return errors.New("status 503")
		}
		got := len(page.Objects)
		page.Holds(line[from-1:min(from-1+got, objects)]...).EndsWith(from+got, page.End)
		return nil
	}, clients, share(t, 0.1))
	memory := peak()
	t.Logf("%d pages (%s), refused %v, peak memory %.0f MiB", len(results.Succeeded), results.Succeeded.Summary(), results.Errors, memory)
	if len(results.Succeeded) == 0 {
		t.Error("no page was served")
	}
	// By default 16 readers with 8 files of 1 MiB each, which exist more than once on their way, and what waits for NATS.
	if limit := harness.Number(t, "E2E_STRESS_MAX_PAGES_MEMORY_MIB", 512); memory == 0 || memory > limit {
		t.Errorf("peak memory %.0f MiB, want more than 0 and at most %.0f MiB", memory, limit)
	}
	recovers(t, db)
}

// TestPointCacheStaysInItsBudget fills the cache many times over with objects of very different sizes, in a container that
// has only four times the memory of the cache. A cache that counts too little would get the server killed.
func TestPointCacheStaysInItsBudget(t *testing.T) {
	const budget, clients = 64, 16
	server := harness.CalmLab(t).Launch(harness.Launch{
		Env: harness.Env{"DB_POINT_CACHE_MB": fmt.Sprint(budget)}, Memory: fmt.Sprintf("%dm", 4*budget),
	})
	server.WaitUntilReady()
	db := server.Connect()
	bucket := db.NewBucket()
	content := harness.RandomBytes(900_000)
	peak := watchMemory(db)
	results := load.Closed(func(number int) error {
		// Most objects are small, but most bytes are in the large ones.
		size := []int{0, 10, 100, 1000, 5000, 50_000, 400_000, 900_000}[number%8]
		file := fmt.Sprintf("object-%d", number)
		db.Write(bucket, file, content[:size]).IsAcknowledged()
		db.Read(bucket, file).Returns(content[:size])
		db.Read(bucket, file).Returns(content[:size])
		return nil
	}, clients, share(t, 0.1))
	memory := peak()
	metrics := db.HTTP.Metrics()
	cache := harness.Labels{"cache": "point"}
	used, evicted := metrics.Value(harness.CacheBytes, cache), metrics.Value(harness.CacheEvictions, cache)
	t.Logf("%d objects, cache %.0f MiB, %v evictions, peak memory %.0f MiB", len(results.Succeeded), used/(1<<20), evicted, memory)
	if used > budget<<20 {
		t.Errorf("the cache holds %.0f bytes, want at most %d MiB", used, budget)
	}
	if !server.IsRunning() {
		t.Error("the server ended, probably because it ran out of memory")
	}
	if evicted == 0 {
		t.Error("nothing was evicted, the test proves nothing. Give it more time")
	}
	recovers(t, db)
}
