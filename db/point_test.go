package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"context"
	"fmt"
	"testing"
)

// readsFromStorage returns how often the point object of a key was read from the store.
func (h *harness) readsFromStorage(key string) int {
	return h.store.count("read " + key + "/0.bin")
}

// assertRead reads a point object and checks its content and how often the store was asked so far.
func (h *harness) assertRead(key, wantBody string, wantStorageReads int) {
	h.t.Helper()
	assertReply(h.t, h.request(readRequest(key)), SuccessCode, wantBody)
	if got := h.readsFromStorage(key); got != wantStorageReads {
		h.t.Fatalf("the store was read %d times for %q, want %d", got, key, wantStorageReads)
	}
}

func TestPointCache_SecondReadNeedsNoStorage(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(writeRequest("k", "value")), SuccessCode, okBody)

	// A write does not fill the cache, the first read does
	h.assertRead("k", "value", 1)
	h.assertRead("k", "value", 1)
	assertReply(t, h.request(readRequest("/k")), SuccessCode, "value")
	if got := h.readsFromStorage("k"); got != 1 {
		t.Errorf("the store was read %d times, want once", got)
	}
	assertMetric(t, h.metrics, `nimbusdb_cache_hits_total{cache="point"} 2`)
	assertMetric(t, h.metrics, `nimbusdb_cache_misses_total{cache="point"} 1`)
	// The value, the key "k" and 150 bytes for the entry
	assertMetric(t, h.metrics, `nimbusdb_cache_bytes{cache="point"} 156`)
	assertMetric(t, h.metrics, `nimbusdb_cache_evictions_total{cache="point"} 0`)
	assertMetric(t, h.metrics, `nimbusdb_uncacheable_keys_total 0`)
}

func TestPointCache_WriteRemovesTheEntry(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(writeRequest("k", "old")), SuccessCode, okBody)
	h.assertRead("k", "old", 1)

	assertReply(t, h.request(writeRequest("k", "new")), SuccessCode, okBody)
	h.assertRead("k", "new", 2)
	h.assertRead("k", "new", 2)
}

// A create-only write removes the entry as well, also when it is refused.
func TestPointCache_CreateOnlyWriteRemovesTheEntry(t *testing.T) {
	h := startHarness(t, nil)
	h.store.put("k/0.bin", "old")
	h.assertRead("k", "old", 1)

	// Somebody replaces the object directly in the bucket. Nothing notices that.
	h.store.put("k/0.bin", "replaced")
	h.assertRead("k", "old", 1)

	assertReply(t, h.request(writeRequest("k", "new", "overwrite", "false")), ErrorCodeConflict, "")
	h.assertRead("k", "replaced", 2)
	// A refused write is a definite answer, so the key can be cached again
	h.assertRead("k", "replaced", 2)
}

// The write reaches the object store, but its answer is lost. The old value must be
// gone from the cache, and from then on the key is never cached again: not after a
// read and not after a later write that succeeds.
func TestPointCache_UnknownOutcomeMakesTheKeyUncacheable(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(writeRequest("k", "old")), SuccessCode, okBody)
	h.assertRead("k", "old", 1)

	h.store.loseAnswers(func(operation, _ string) bool { return operation == "write" })
	assertReply(t, h.request(writeRequest("k", "lost answer")), ErrorCodeUnavailable, "")
	h.store.loseAnswers(nil)

	h.assertRead("k", "lost answer", 2)
	h.assertRead("k", "lost answer", 3)

	assertReply(t, h.request(writeRequest("k", "later")), SuccessCode, okBody)
	h.assertRead("k", "later", 4)
	h.assertRead("k", "later", 5)

	// The key is counted once, however often its writes have no definite outcome
	h.store.loseAnswers(func(operation, _ string) bool { return operation == "write" })
	assertReply(t, h.request(writeRequest("k", "lost again")), ErrorCodeUnavailable, "")
	assertMetric(t, h.metrics, `nimbusdb_uncacheable_keys_total 1`)
}

// Every answer of the object store that leaves no doubt keeps the key cacheable;
// every other one, and a panic, does not.
func TestPointCache_WhichOutcomesAreDefinite(t *testing.T) {
	tests := []struct {
		name      string
		outcome   error
		cacheable bool
	}{
		{"denied", blob.ErrAccessDenied, true},
		{"no bucket", blob.ErrBucketNotFound, true},
		{"credentials refused", blob.ErrCredentialsRefused, false},
		{"exists", blob.ErrAlreadyExists, true},
		{"too large", blob.ErrTooLarge, true},
		{"unavailable", blob.ErrUnavailable, false},
		{"name refused", blob.ErrInvalidName, false},
		{"unexpected", fmt.Errorf("unexpected"), false},
		{"panic", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := startHarness(t, nil)
			h.store.put("k/0.bin", "value")
			h.store.setHook(func(_ context.Context, operation, _ string) error {
				if operation != "write" {
					return nil
				}
				if tt.outcome == nil {
					panic("test panic in the store")
				}
				return tt.outcome
			})
			if reply := h.request(writeRequest("k", "x")); reply.Header.Get(StatusHeader) == "200" {
				t.Fatal("the write succeeded")
			}

			h.assertRead("k", "value", 1)
			wantReads := 1
			if !tt.cacheable {
				wantReads = 2
			}
			h.assertRead("k", "value", wantReads)
		})
	}
}

// A failed read leaves nothing in the cache.
func TestPointCache_FailuresAreNotCached(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(readRequest("k")), ErrorCodeNotFound, "")
	assertReply(t, h.request(readRequest("k")), ErrorCodeNotFound, "")
	if got := h.readsFromStorage("k"); got != 2 {
		t.Errorf("the store was read %d times, want 2", got)
	}

	h.store.put("k/0.bin", "now there")
	h.assertRead("k", "now there", 3)
}

// The limit of a reply can be lower than when the object was cached, because the
// connection is now to a NATS server with a smaller maximum payload.
func TestPointCache_HitChecksTheSizeAgain(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.PointCacheMb = 64 })
	limit := int(h.server.nc.MaxPayload()) - replyHeaderSize
	h.server.points.Set("fits", make([]byte, limit))
	h.server.points.Set("too-large", make([]byte, limit+1))

	if reply := h.request(readRequest("fits")); len(reply.Data) != limit {
		t.Errorf("read of the largest object returned %d bytes with status %s", len(reply.Data), reply.Header.Get(StatusHeader))
	}
	assertReply(t, h.request(readRequest("too-large")), ErrorCodeTooLarge, "")
	if calls := h.store.callList(); len(calls) != 0 {
		t.Errorf("store calls = %v, want none", calls)
	}
}

func TestPointCache_SizeZeroSwitchesItOff(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.PointCacheMb = 0 })
	h.store.put("k/0.bin", "value")
	h.assertRead("k", "value", 1)
	h.assertRead("k", "value", 2)
}

func TestUncacheableKeys(t *testing.T) {
	keys := newUncacheableKeys()
	if keys.has("k") {
		t.Fatal("an empty set has a key")
	}
	if !keys.mark("k") {
		t.Error("the first mark did not report a new bit")
	}
	if keys.mark("k") {
		t.Error("the second mark reported a new bit")
	}
	if !keys.has("k") {
		t.Error("a marked key is not in the set")
	}
	for _, other := range []string{"j", "kk", "K", "k/k"} {
		if keys.has(other) {
			t.Errorf("%q is in the set, only k was marked", other)
		}
	}
	if len(keys.words)*8 != 1<<20 {
		t.Errorf("the set takes %d bytes, want 1 MiB", len(keys.words)*8)
	}
}
