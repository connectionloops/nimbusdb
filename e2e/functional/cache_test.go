package functional

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// asksTheStorage reads a point several times and asserts how many of the reads reach the storage.
func asksTheStorage(t *testing.T, gate *harness.Gate, db *harness.DB, file string, content []byte, reads, want int) {
	t.Helper()
	before := gate.Arrived("GET", harness.Point(file))
	for range reads {
		db.Read(file).Returns(content)
	}
	if asked := gate.Arrived("GET", harness.Point(file)) - before; asked != want {
		t.Errorf("%d reads of %q led to %d storage requests, want %d", reads, file, asked, want)
	}
}

// TestPointCache covers the plain life of an entry: the first read fills it, later ones need no storage, and a write of any
// kind removes it before the new object is there.
func TestPointCache(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)

	db.Write("f", []byte("one")).IsAcknowledged()
	asksTheStorage(t, gate, db, "f", []byte("one"), 3, 1)
	asksTheStorage(t, gate, db, "/f", []byte("one"), 3, 0)
	db.Write("f", []byte("two")).IsAcknowledged()
	asksTheStorage(t, gate, db, "f", []byte("two"), 3, 1)

	// The line under the same key is another object.
	db.LineWrite("f", []byte("line")).IsStoredAt(1)
	db.LineRead("f").Holds([]byte("line"))
	asksTheStorage(t, gate, db, "f", []byte("two"), 1, 0)

	// An empty object is an object.
	db.Write("empty", nil).IsAcknowledged()
	asksTheStorage(t, gate, db, "empty", nil, 3, 1)

	// The storage decides about a create-only write, not the cache.
	db.Write("f", []byte("three"), harness.CreateOnly()).FailsWith(harness.Conflict)
	db.Read("f").Returns([]byte("two"))
	db.Storage.Remove(harness.Point("f"))
	db.Write("f", []byte("four"), harness.CreateOnly()).IsAcknowledged()
	asksTheStorage(t, gate, db, "f", []byte("four"), 3, 1)
}

// TestCachedObjectsAreCopies reads large objects of the same size in turn. If the cache kept a buffer that somebody else uses
// again, one would show in the other.
func TestCachedObjectsAreCopies(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bodies := map[string][]byte{}
	for i := range 12 {
		file := fmt.Sprintf("f%d", i)
		bodies[file] = harness.RandomBytes(300_000)
		db.Write(file, bodies[file]).IsAcknowledged()
		db.Read(file).Returns(bodies[file])
	}
	for file, body := range bodies {
		asksTheStorage(t, gate, db, file, body, 2, 0)
	}
}

// TestFailuresAreNotCached lets reads fail in every way. As soon as the cause is gone the object must be there.
func TestFailuresAreNotCached(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	db.Read("missing").FailsWith(harness.NotFound)
	db.Storage.Put(harness.Point("missing"), []byte("now here"))
	asksTheStorage(t, gate, db, "missing", []byte("now here"), 2, 1)

	db.Storage.Put(harness.Point("large"), make([]byte, db.Conn.MaxPayload()))
	db.Read("large").FailsWith(harness.TooLarge)
	db.Storage.Put(harness.Point("large"), []byte("small"))
	asksTheStorage(t, gate, db, "large", []byte("small"), 2, 1)

	for code, test := range map[string]struct {
		// answer is the status of the storage, and status what the client gets.
		answer, status int
	}{
		"AccessDenied": {http.StatusForbidden, harness.InternalError}, "SlowDown": {http.StatusServiceUnavailable, harness.Busy},
		"E2EStrange": {http.StatusTeapot, harness.InternalError},
	} {
		db.Write(code, []byte(code)).IsAcknowledged()
		gate.Treat("GET", harness.Point(code), harness.Always, harness.Answer(test.answer, code))
		db.Read(code).FailsWith(test.status)
		gate.Cure()
		asksTheStorage(t, gate, db, code, []byte(code), 2, 1)
	}
}

// TestWritesWithAKnownFailureKeepTheCacheRight covers writes that the storage refused for certain. The old object is still
// there, and the key can be cached again.
func TestWritesWithAKnownFailureKeepTheCacheRight(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	db.Write("f", []byte("old")).IsAcknowledged()
	db.Read("f").Returns([]byte("old"))
	gate.Treat("PUT", harness.Point("f"), 1, harness.Answer(http.StatusForbidden, "AccessDenied"))
	db.Write("f", []byte("new")).FailsWith(harness.InternalError)
	db.Write("f", []byte("new"), harness.CreateOnly()).FailsWith(harness.Conflict)
	asksTheStorage(t, gate, db, "f", []byte("old"), 3, 1)
}

// TestUnknownOutcomeEndsCaching catches a write on its way to the storage. The client hears 503, and so does not know whether
// the object is there or will be. The PUT can arrive at any time, also after later writes and reads. So from now on every
// read of this key has to ask the storage, or it would return what is no longer there.
func TestUnknownOutcomeEndsCaching(t *testing.T) {
	t.Parallel()
	for title, options := range map[string][]harness.Option{"write": nil, "create": {harness.CreateOnly()}} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			gate, db := gatedServer(t, harness.Env{"DB_REQUEST_TIMEOUT": "2s"})
			db.Write("neighbour", []byte("n")).IsAcknowledged()
			db.Read("neighbour").Returns([]byte("n"))
			if options == nil {
				db.Write("f", []byte("old")).IsAcknowledged()
				db.Read("f").Returns([]byte("old"))
			}
			late := gate.Postpone("PUT", harness.Point("f"))
			db.Write("f", []byte("late"), options...).FailsWith(harness.Busy)
			if options == nil {
				asksTheStorage(t, gate, db, "f", []byte("old"), 2, 2)
				db.Write("f", []byte("new")).IsAcknowledged()
				// A later success changes nothing: the late one is still on its way.
				asksTheStorage(t, gate, db, "f", []byte("new"), 3, 3)
			} else {
				db.Read("f").FailsWith(harness.NotFound)
			}
			if status := late.Land(t); status != http.StatusOK {
				t.Fatalf("the storage answered the late write with %d, want 200", status)
			}
			asksTheStorage(t, gate, db, "f", []byte("late"), 3, 3)
			db.Write("f", []byte("newest")).IsAcknowledged()
			asksTheStorage(t, gate, db, "f", []byte("newest"), 3, 3)
			// Other keys are cached as before.
			asksTheStorage(t, gate, db, "neighbour", []byte("n"), 3, 0)
			db.HTTP.WaitForMetrics("one key is marked", func(metrics harness.Metrics) error {
				if marked := metrics.Value(harness.UncacheableKeys, nil); marked != 1 {
					return fmt.Errorf("%v keys are marked", marked)
				}
				return nil
			})
		})
	}
}

// TestBrokenConnectionDuringAWrite breaks the connection to the storage while a point is written, and lets the write arrive
// later. The server must not send it a second time: with a 200 for the second try nobody would know that the first one can
// still replace a newer object. So the client gets a 503, and the server never caches the object again.
func TestBrokenConnectionDuringAWrite(t *testing.T) {
	t.Parallel()
	for title, options := range map[string][]harness.Option{"write": nil, "create": {harness.CreateOnly()}} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			gate, db := gatedServer(t, nil)
			late := gate.Detour(t, "PUT", harness.Point("f"))
			db.Write("f", []byte("late"), options...).FailsWith(harness.Busy)
			if puts := gate.Arrived("PUT", harness.Point("f")); puts != 1 {
				t.Errorf("the server sent the write %d times, want once", puts)
			}
			db.Read("f").FailsWith(harness.NotFound)
			db.Write("f", []byte("new")).IsAcknowledged()
			asksTheStorage(t, gate, db, "f", []byte("new"), 3, 3)
			if puts := gate.Arrived("PUT", harness.Point("f")); puts != 2 {
				t.Errorf("two writes of the client became %d at the storage", puts)
			}
			want := []byte("late")
			if status := late.Land(t); options == nil && status != http.StatusOK {
				t.Fatalf("the storage answered the late write with %d, want 200", status)
			} else if options != nil {
				// The storage refuses it, because the object exists by now.
				want = []byte("new")
			}
			asksTheStorage(t, gate, db, "f", want, 3, 3)
		})
	}
}

// TestAnswersThatLeaveTheOutcomeOpen does the same for outcomes that come at once but say nothing certain.
func TestAnswersThatLeaveTheOutcomeOpen(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	for title, test := range map[string]struct {
		// handle is what the storage does.
		handle harness.Intercept
		// options change the write, and status is the answer to it.
		options []harness.Option
		status  int
	}{
		"storage error":   {harness.Answer(http.StatusInternalServerError, "InternalError"), nil, harness.Busy},
		"strange answer":  {harness.Answer(http.StatusTeapot, "E2EStrange"), nil, harness.InternalError},
		"lost answer":     {harness.LoseAnswer(t), nil, harness.Busy},
		"create conflict": {harness.Answer(http.StatusConflict, "ConditionalRequestConflict"), []harness.Option{harness.CreateOnly()}, harness.Busy},
	} {
		gate.Treat("PUT", harness.Point(title), harness.Always, test.handle)
		db.Write(title, []byte("open"), test.options...).FailsWith(test.status)
		gate.Cure()
		db.Write(title, []byte("next")).IsAcknowledged()
		asksTheStorage(t, gate, db, title, []byte("next"), 3, 3)
	}
}

// waitUntilCached reads a point until a read needs no storage request.
func waitUntilCached(t *testing.T, gate *harness.Gate, db *harness.DB, file string, content []byte, limit time.Duration) {
	t.Helper()
	harness.Eventually(t, limit, "the point comes from the cache", func() error {
		before := gate.Arrived("GET", harness.Point(file))
		db.Read(file).Returns(content)
		if asked := gate.Arrived("GET", harness.Point(file)) - before; asked != 0 {
			return errors.New("the storage was asked")
		}
		return nil
	})
}

// TestPointCacheIsNotFilledRightAfterTheStart covers db.pointCacheDelay. A server that has just started cannot know which
// writes of its predecessor are still on their way. Until the delay is over every read asks the storage.
func TestPointCacheIsNotFilledRightAfterTheStart(t *testing.T) {
	t.Parallel()
	const delay = 8 * time.Second
	before := time.Now()
	gate, db := gatedServer(t, harness.Env{"DB_POINT_CACHE_DELAY": delay.String()})
	db.Write("f", []byte("x")).IsAcknowledged()
	asksTheStorage(t, gate, db, "f", []byte("x"), 3, 3)
	// A write with an unknown outcome ends the caching of its object for good, also now.
	late := gate.Detour(t, "PUT", harness.Point("marked"))
	db.Write("marked", []byte("late")).FailsWith(harness.Busy)
	db.Write("marked", []byte("new")).IsAcknowledged()
	waitUntilCached(t, gate, db, "f", []byte("x"), delay+10*time.Second)
	if waited := time.Since(before); waited < delay {
		t.Errorf("the cache was filled %v after the start, want at least %v", waited, delay)
	}
	asksTheStorage(t, gate, db, "f", []byte("x"), 3, 0)
	asksTheStorage(t, gate, db, "marked", []byte("new"), 3, 3)
	if status := late.Land(t); status != http.StatusOK {
		t.Fatalf("the storage answered the late write with %d, want 200", status)
	}
	asksTheStorage(t, gate, db, "marked", []byte("late"), 3, 3)

	// The default is a minute, which this test does not wait for.
	gate, db = gatedServer(t, harness.Env{"DB_POINT_CACHE_DELAY": ""})
	db.Write("f", []byte("x")).IsAcknowledged()
	asksTheStorage(t, gate, db, "f", []byte("x"), 3, 3)
}

// TestWriteThatArrivesAfterARestart keeps a write on its way while the server ends and a new one starts, which has never
// heard of it. Within the delay it reaches the storage. The new server must return what is there then.
func TestWriteThatArrivesAfterARestart(t *testing.T) {
	t.Parallel()
	const delay = 15 * time.Second
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(harness.Env{
		"DB_POINT_CACHE_DELAY": delay.String(), "DB_REQUEST_TIMEOUT": "2s", "NATS_SUBJECT_PREFIX": "late-after-restart",
	})
	db := server.Connect()
	db.Write("f", []byte("old")).IsAcknowledged()
	late := gate.Postpone("PUT", harness.Point("f"))
	db.Write("f", []byte("late")).FailsWith(harness.Busy)
	server.Terminate()
	server.ExitCode(30 * time.Second)

	restarted := time.Now()
	server.Start()
	server.WaitUntilReady()
	db.Read("f").Returns([]byte("old"))
	db.Read("f").Returns([]byte("old"))
	if status := late.Land(t); status != http.StatusOK {
		t.Fatalf("the storage answered the late write with %d, want 200", status)
	}
	if since := time.Since(restarted); since > delay {
		t.Fatalf("the write arrived %v after the start, the test proves nothing", since)
	}
	db.Read("f").Returns([]byte("late"))
	waitUntilCached(t, gate, db, "f", []byte("late"), delay+10*time.Second)
}

// TestPointCacheOff proves that a budget of 0 means no cache at all, which is what several instances need.
func TestPointCacheOff(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, harness.Env{"DB_POINT_CACHE_MB": "0"})
	db.Write("f", []byte("one")).IsAcknowledged()
	asksTheStorage(t, gate, db, "f", []byte("one"), 3, 3)
	db.Storage.Put(harness.Point("f"), []byte("two"))
	asksTheStorage(t, gate, db, "f", []byte("two"), 1, 1)
}

// TestPointCacheBudget fills a cache of 1 MiB several times over. It must stay within its budget, keep what is used all the
// time, and not touch objects that are larger than an eighth of it.
func TestPointCacheBudget(t *testing.T) {
	t.Parallel()
	const objects, size, budget = 100, 50_000, 1 << 20
	gate, db := gatedServer(t, harness.Env{"DB_POINT_CACHE_MB": "1"})

	largest, tooLarge := harness.RandomBytes(budget/8-1000), harness.RandomBytes(budget/8+1)
	db.Write("largest", largest).IsAcknowledged()
	asksTheStorage(t, gate, db, "largest", largest, 3, 1)
	db.Write("too-large", tooLarge).IsAcknowledged()
	asksTheStorage(t, gate, db, "too-large", tooLarge, 3, 3)
	asksTheStorage(t, gate, db, "largest", largest, 1, 0)

	body := harness.RandomBytes(size)
	db.Write("hot", body).IsAcknowledged()
	db.Read("hot").Returns(body)
	name := func(number int) string { return fmt.Sprintf("cold-%d", number) }
	for number := range objects {
		db.Write(name(number), body).IsAcknowledged()
		db.Read(name(number)).Returns(body)
		if number%4 == 0 {
			db.Read("hot").Returns(body)
		}
	}
	if asked := gate.Arrived("GET", harness.Point("hot")); asked != 1 {
		t.Errorf("an object in constant use was fetched %d times, want once: the cache throws away the wrong ones", asked)
	}
	kept := 0
	gate.Forget()
	// The newest first: each object that is missing comes in again and pushes out another one.
	for number := objects - 1; number >= 0; number-- {
		db.Read(name(number)).Returns(body)
		if gate.Arrived("GET", harness.Point(name(number))) == 0 {
			kept++
		}
	}
	if kept == 0 || kept > budget/size {
		t.Errorf("%d of %d objects were still in the cache, want at least one and at most the %d that fit", kept, objects, budget/size)
	}
	metrics := db.HTTP.Metrics()
	cache := harness.Labels{"cache": "point"}
	if used := metrics.Value(harness.CacheBytes, cache); used < size || used > budget {
		t.Errorf("the point cache holds %v bytes, want %d to %d", used, size, budget)
	}
	if metrics.Value(harness.CacheEvictions, cache) == 0 {
		t.Error("evictions are not counted")
	}
}

// TestCacheMetrics counts hits and misses of both caches exactly.
func TestCacheMetrics(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(nil).Connect()
	db.Write("f", []byte("x")).IsAcknowledged()
	for range 5 {
		db.Read("f").Returns([]byte("x"))
	}
	for i := range 4 {
		db.LineWrite("line", []byte("x")).IsStoredAt(i + 1)
	}
	db.HTTP.WaitForMetrics("hits and misses are counted", func(metrics harness.Metrics) error {
		for cache, want := range map[string][2]float64{"point": {4, 1}, "manifest": {3, 1}} {
			labels := harness.Labels{"cache": cache}
			if hits, misses := metrics.Value(harness.CacheHits, labels), metrics.Value(harness.CacheMisses, labels); hits != want[0] || misses != want[1] {
				return fmt.Errorf("the %s cache has %v hits and %v misses, want %v and %v", cache, hits, misses, want[0], want[1])
			}
		}
		return nil
	})
}
