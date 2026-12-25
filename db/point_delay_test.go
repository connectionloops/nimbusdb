package db

import (
	"NimbusDb/configurations"
	"net/http"
	"testing"
	"time"
)

// A server puts nothing into the point cache until db.pointCacheDelay has passed
// since its start, and from exactly that moment on it does.
func TestPointCache_IsFilledOnlyAfterTheDelay(t *testing.T) {
	h := newHarness(t, func(cfg *configurations.Config) {
		cfg.Db.PointCacheDelay = time.Minute
		cfg.Db.RequestTimeout = time.Hour // the clock of the test must not end the requests
	})
	clock := &fakeClock{current: time.Now()}
	h.server.now = clock.now
	h.start()
	h.store.put("bucket/k/0.bin", "value")

	h.assertRead("k", "value", 1)
	h.assertRead("k", "value", 2)
	clock.advance(time.Minute - time.Nanosecond)
	h.assertRead("k", "value", 3)
	h.assertRead("k", "value", 4)
	assertMetric(t, h.metrics, `nimbusdb_cache_bytes{cache="point"} 0`)

	clock.advance(time.Nanosecond)
	h.assertRead("k", "value", 5) // this read fills the cache
	h.assertRead("k", "value", 5)
	h.assertRead("k", "value", 5)
}

// Without a delay the first read fills the cache.
func TestPointCache_WithoutADelayIsFilledAtOnce(t *testing.T) {
	h := newHarness(t, func(cfg *configurations.Config) { cfg.Db.PointCacheDelay = 0 })
	clock := &fakeClock{current: time.Now()}
	h.server.now = clock.now
	h.start()
	h.store.put("bucket/k/0.bin", "value")

	h.assertRead("k", "value", 1)
	h.assertRead("k", "value", 1)
}

// The reason for the delay, with the real storage client: a write gets no answer, so
// its key is marked as never to be cached again. The server restarts and the mark is
// gone. Then the write arrives after all, and the object store holds its content. The
// new server must not have cached what it read before.
func TestPointCache_LateWriteAfterARestartIsNotHidden(t *testing.T) {
	m := newModel(t, 1)
	m.advance(modelCacheDelay) // the first server has been running for long
	key := modelKey(0)
	home := m.homeServer(0)
	read := func() string {
		status, body := m.do(m.request(home, "1", key, ""))
		if status != SuccessCode {
			t.Fatalf("read = %d %s", status, body)
		}
		return body
	}

	m.fake.HoldPuts(func(r *http.Request) bool { return isPointFile(r, key) })
	if status, body := m.do(m.request(home, "0", key, "A")); status != ErrorCodeUnavailable {
		t.Fatalf("write of A, held back on all tries = %d %s, want 503", status, body)
	}
	m.fake.HoldPuts(nil)
	if status, body := m.do(m.request(home, "0", key, "B")); status != SuccessCode {
		t.Fatalf("write of B = %d %s", status, body)
	}

	m.stop(home)
	m.start(home)
	if got := read(); got != "B" {
		t.Fatalf("read after the restart = %q, want B", got)
	}
	if released := m.fake.ReleaseHeld(); released != pointWriteTries {
		t.Fatalf("%d held writes arrived, want the %d tries of A", released, pointWriteTries)
	}
	if got := read(); got != "A" {
		t.Errorf("read = %q, but the object store has A now", got)
	}

	// After the delay the server caches again, and what it caches is what is stored
	m.ahead.Add(int64(modelCacheDelay))
	for range 2 {
		if got := read(); got != "A" {
			t.Errorf("read after the delay = %q, want A", got)
		}
	}
}
