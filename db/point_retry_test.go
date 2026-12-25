package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"NimbusDb/metrics"
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

// failWrites makes the first count calls of an operation fail with err.
func (h *harness) failWrites(operation string, count int32, err error) {
	var calls atomic.Int32
	h.store.setHook(func(_ context.Context, called, _, _ string) error {
		if called == operation && calls.Add(1) <= count {
			return err
		}
		return nil
	})
}

// A short trouble of the object store does not reach the client of a plain write:
// the server tries again. But a try without an answer may still arrive later, so
// the key is not cached any more, although the write succeeded in the end.
func TestPointWrite_IsTriedAgainAndTheKeyIsNeverCachedAgain(t *testing.T) {
	h := startHarness(t, nil)
	h.failWrites("write", 2, blob.ErrUnavailable)

	assertReply(t, h.request(writeRequest("k", "value")), SuccessCode, okBody)
	if got := h.store.count("write bucket/k/0.bin"); got != 3 {
		t.Errorf("the write was sent %d times, want 3", got)
	}
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="write",result="unavailable"} 2`)
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="write",result="ok"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_uncacheable_keys_total 1`)

	h.assertRead("k", "value", 1)
	h.assertRead("k", "value", 2)
}

// After three tries the client is told that the outcome is unknown.
func TestPointWrite_GivesUpAfterThreeTries(t *testing.T) {
	captureLog(t)
	h := startHarness(t, nil)
	h.failWrites("write", 100, blob.ErrUnavailable)

	assertReply(t, h.request(writeRequest("k", "value")), ErrorCodeUnavailable, "")
	if got := h.store.count("write bucket/k/0.bin"); got != 3 {
		t.Errorf("the write was sent %d times, want 3", got)
	}
}

// An answer that would be the same the next time is not asked for again, and a
// create-only write is never sent twice: its second try could not tell the object of
// the first from one that was there before.
func TestPointWrite_WhatIsNotTriedAgain(t *testing.T) {
	captureLog(t)
	tests := []struct {
		name      string
		operation string
		headers   []string
		outcome   error
	}{
		{"no bucket", "write", nil, blob.ErrNotFound},
		{"denied", "write", nil, blob.ErrAccessDenied},
		{"name refused", "write", nil, blob.ErrInvalidName},
		{"too large", "write", nil, blob.ErrTooLarge},
		{"create-only without an answer", "write_if_absent", []string{"overwrite", "false"}, blob.ErrUnavailable},
		{"create-only with an unexpected answer", "write_if_absent", []string{"overwrite", "false"}, errors.New("unexpected")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := startHarness(t, nil)
			h.failWrites(tt.operation, 100, tt.outcome)
			if reply := h.request(writeRequest("k", "value", tt.headers...)); reply.Header.Get(StatusHeader) == "200" {
				t.Fatal("the write succeeded")
			}
			if got := h.store.count(tt.operation + " bucket/k/0.bin"); got != 1 {
				t.Errorf("the write was sent %d times, want once", got)
			}
		})
	}
}

// The pause before the next try ends with the time of the request: the client gets
// its answer in time, and nothing is sent for a request that is over.
func TestPointWrite_PauseEndsWithTheRequest(t *testing.T) {
	captureLog(t)
	h := newHarness(t, func(cfg *configurations.Config) { cfg.Db.RequestTimeout = 50 * time.Millisecond })
	h.server.writeRetryPause = time.Hour
	h.start()
	h.failWrites("write", 100, blob.ErrUnavailable)

	assertReply(t, h.request(writeRequest("k", "value")), ErrorCodeUnavailable, "")
	if got := h.store.count("write bucket/k/0.bin"); got != 1 {
		t.Errorf("the write was sent %d times, want once", got)
	}
}

func TestPause(t *testing.T) {
	if !pause(context.Background(), 0) || !pause(context.Background(), time.Millisecond) {
		t.Error("pause reports an ended context, want a pause that ran to its end")
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if pause(ended, time.Hour) || pause(ended, 0) {
		t.Error("pause did not notice that the context had ended")
	}
}

// The server starts with a pause that is worth the name.
func TestNewServer_PausesBetweenTheTriesOfAWrite(t *testing.T) {
	cfg := testConfig()
	server, err := NewServer(cfg, connect(t, startNATS(t, &natsserver.Options{}).ClientURL()), newFakeStore(), metrics.New(metrics.BuildInfo{}), allShards(cfg))
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if server.writeRetryPause != defaultWriteRetryPause {
		t.Errorf("pause = %s, want %s", server.writeRetryPause, defaultWriteRetryPause)
	}
}

// The reason for all this, with the real storage client: the first try of a write is
// cut off on its way and arrives late, after the write has succeeded with its second
// try and after a newer write. The object store then holds the older content again.
// The server cannot prevent that, but it must not go on serving the newer content
// from its cache.
func TestPointWrite_LateFirstTryIsNotHiddenByTheCache(t *testing.T) {
	m := newModel(t, 1)
	m.advance(modelCacheDelay) // the servers fill their caches from now on
	key := modelKey(0)
	home := m.homeServer(0)
	read := func() string {
		status, body := m.do(m.request(home, "1", key, ""))
		if status != SuccessCode {
			t.Fatalf("read = %d %s", status, body)
		}
		return body
	}
	write := func(value string) {
		if status, body := m.do(m.request(home, "0", key, value)); status != SuccessCode {
			t.Fatalf("write of %s = %d %s", value, status, body)
		}
	}

	var held atomic.Bool
	m.fake.HoldPuts(func(r *http.Request) bool { return isPointFile(r, key) && held.CompareAndSwap(false, true) })
	write("A") // the first try is held back, the second one succeeds
	m.fake.HoldPuts(nil)
	write("B")
	if got := read(); got != "B" {
		t.Fatalf("read = %q, want B", got)
	}

	if released := m.fake.ReleaseHeld(); released != 1 {
		t.Fatalf("%d held writes arrived, want the first try of A", released)
	}
	if stored, _ := m.storedPoint(key); stored != "A" {
		t.Fatalf("the object store has %q, want A from the late try", stored)
	}
	if got := read(); got != "A" {
		t.Errorf("read = %q, but the object store has A now", got)
	}
}
