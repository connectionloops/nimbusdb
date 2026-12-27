package db

import (
	"NimbusDb/blob"
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

// A point write is sent to the object store once, whatever the answer is. A server
// that tried again could answer with success although its first try may still
// arrive, after newer writes too, and nobody would know.
func TestPointWrite_IsSentOnce(t *testing.T) {
	captureLog(t)
	tests := []struct {
		name       string
		operation  string
		headers    []string
		outcome    error
		wantStatus int
	}{
		{"no answer", "write", nil, blob.ErrUnavailable, ErrorCodeUnavailable},
		{"unexpected answer", "write", nil, errors.New("unexpected"), ErrorCodeInternalServerError},
		{"no bucket", "write", nil, blob.ErrBucketNotFound, ErrorCodeInternalServerError},
		{"denied", "write", nil, blob.ErrAccessDenied, ErrorCodeInternalServerError},
		{"name refused", "write", nil, blob.ErrInvalidName, ErrorCodeBadRequest},
		{"create-only without an answer", "write_if_absent", []string{"overwrite", "false"}, blob.ErrUnavailable, ErrorCodeUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := startHarness(t, nil)
			h.store.setHook(func(_ context.Context, operation, _ string) error {
				if operation == tt.operation {
					return tt.outcome
				}
				return nil
			})
			assertReply(t, h.request(writeRequest("k", "value", tt.headers...)), tt.wantStatus, "")
			if got := h.store.count(tt.operation + " k/0.bin"); got != 1 {
				t.Errorf("the write was sent %d times, want once", got)
			}
		})
	}
}

// The same with the real storage client, and what it is good for. The PUT of write A
// is cut off on its way. The client of A is told that the outcome is unknown, and
// the object store has seen one PUT for it, not more. B is written and acknowledged.
// Then the PUT of A arrives late and replaces B: the server cannot prevent that, but
// the client of A knew that it could happen, and the server does not go on serving
// B from its cache.
func TestPointWrite_LatePutIsReportedAndNotHiddenByTheCache(t *testing.T) {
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
	var puts atomic.Int32
	m.fake.HoldPuts(func(r *http.Request) bool {
		if isPointFile(r, key) {
			puts.Add(1)
		}
		return isPointFile(r, key) && puts.Load() == 1
	})

	if status, body := m.do(m.request(home, "0", key, "A")); status != ErrorCodeUnavailable {
		t.Fatalf("write of A = %d %s, want 503 for the PUT that got no answer", status, body)
	}
	if puts.Load() != 1 {
		t.Fatalf("the object store received %d PUTs for A, want 1", puts.Load())
	}
	if status, body := m.do(m.request(home, "0", key, "B")); status != SuccessCode {
		t.Fatalf("write of B = %d %s", status, body)
	}
	if puts.Load() != 2 {
		t.Fatalf("the object store received %d PUTs for A and B, want 2", puts.Load())
	}
	if got := read(); got != "B" {
		t.Fatalf("read = %q, want B", got)
	}

	if released := m.fake.ReleaseHeld(); released != 1 {
		t.Fatalf("%d held writes arrived, want the PUT of A", released)
	}
	if got := read(); got != "A" {
		t.Errorf("read = %q, but the object store has A now: the key must not be cached", got)
	}
}
