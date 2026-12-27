package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

// addMany writes count objects to the line of a key.
func (h *harness) addMany(key string, count int) {
	h.t.Helper()
	for range count {
		h.add(key, "x")
	}
}

// The manifest is written after every 64th object, the first time create-only and
// then only over the manifest this server wrote before.
func TestManifest_IsWrittenEvery64Objects(t *testing.T) {
	h := startHarness(t, nil)
	h.addMany("k", 63)
	h.settled("k")
	h.assertManifest("k", "")

	h.addMany("k", 1)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":64}`)

	h.store.clearCalls()
	h.addMany("k", 64)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":128}`)
	assertMetric(t, h.metrics, `nimbusdb_manifest_write_failures_total 0`)
	if calls := h.lineCalls("k"); !strings.HasSuffix(calls, "create 128, replace manifest, read point") || strings.Count(calls, "manifest") != 1 {
		t.Errorf("store calls = %s, want one write of the manifest after object 128 and no read of it", calls)
	}
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="replace",result="ok"} 2`)
}

// The client has its answer before the manifest is written.
func TestManifest_IsWrittenAfterTheReply(t *testing.T) {
	h := startHarness(t, nil)
	h.addMany("k", 63)
	entered, release := make(chan struct{}), make(chan struct{})
	h.store.setHook(func(_ context.Context, operation, _ string) error {
		if operation == "replace" {
			close(entered)
			<-release
		}
		return nil
	})

	if got := h.add("k", "x"); got != 64 {
		t.Fatalf("position = %d, want 64", got)
	}
	receive(t, entered, "the write of the manifest")
	h.assertManifest("k", "")
	close(release)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":64}`)
}

// A manifest in valid JSON that is not of format 1 belongs to something else. The
// line is not touched, neither the manifest nor the objects.
func TestManifest_OfAnotherFormatStopsTheLine(t *testing.T) {
	foreign := []string{
		`{"format":2,"last":5}`, `{"last":5}`, `{"format":"1","last":5}`, `[1,2,3]`, `"text"`, `7`, `null`,
		`{"format":1,"last":"5"}`, strings.Repeat(" ", maxManifestSize) + `{"format":1,"last":5}`,
	}
	for _, content := range foreign {
		logged := captureLog(t)
		h := startHarness(t, nil)
		h.fill("k", 1, 5)
		h.store.put(manifestPath("k"), content)

		for range 2 {
			reply := h.request(lineWriteRequest("k", "x"))
			assertReply(t, reply, ErrorCodeInternalServerError, "")
			if !strings.Contains(string(reply.Data), "manifest") {
				t.Errorf("manifest %.30q: body = %q, want it to name the manifest", content, reply.Data)
			}
		}
		h.assertLineCalls("k", "read manifest, read manifest")
		h.assertManifest("k", content)
		if !strings.Contains(logged.String(), "manifest.json was not written by NimbusDb") {
			t.Errorf("manifest %.30q: log = %s, want a clear message", content, logged.String())
		}
	}
}

// A manifest that is not JSON at all is a broken file: it is ignored as a hint, and
// the next write of the manifest replaces it.
func TestManifest_DamagedIsIgnoredAndReplaced(t *testing.T) {
	for _, content := range []string{`{"format":1,"la`, ``, `not json`, "\x00\x01"} {
		h := startHarness(t, nil)
		h.fill("k", 1, 62)
		h.store.put(manifestPath("k"), content)

		if got := h.add("k", "x"); got != 63 {
			t.Errorf("manifest %q: position = %d, want 63", content, got)
		}
		h.assertManifest("k", content)
		h.addMany("k", 1)
		h.settled("k")
		h.assertManifest("k", `{"format":1,"last":64}`)
	}
}

// A manifest of our format with a position that cannot be one is no hint.
func TestManifest_NegativeLastIsNoHint(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 3)
	h.store.put(manifestPath("k"), `{"format":1,"last":-7}`)
	if got := h.add("k", "x"); got != 4 {
		t.Errorf("position = %d, want 4", got)
	}
	h.assertLineCalls("k", "read manifest, head 1, head 2, head 4, head 3, create 4")
}

// A failed write of the manifest changes nothing for the client. The etag is
// forgotten, so the next time the manifest is read before it is written.
func TestManifest_FailedWriteIsIgnoredAndTheEtagForgotten(t *testing.T) {
	logged := captureLog(t)
	h := startHarness(t, nil)
	h.addMany("k", 64)
	h.settled("k")

	h.store.setHook(func(_ context.Context, operation, _ string) error {
		if operation == "replace" {
			return fmt.Errorf("%w: fake", blob.ErrUnavailable)
		}
		return nil
	})
	h.addMany("k", 64)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":64}`)
	if !strings.Contains(logged.String(), "Failed to write the manifest of a line") {
		t.Errorf("log = %s, want a warning about the manifest", logged.String())
	}
	assertMetric(t, h.metrics, `nimbusdb_manifest_write_failures_total 1`)

	h.store.setHook(nil)
	h.store.clearCalls()
	h.addMany("k", 64)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":192}`)
	if calls := h.lineCalls("k"); !strings.HasSuffix(calls, "create 192, read manifest, replace manifest, read point") {
		t.Errorf("store calls = %s, want the manifest to be read before it is written", calls)
	}
}

// Somebody else has written the manifest since this server saw it. The write is
// refused by the object store, and what is there is looked at before the next one.
func TestManifest_ChangedBySomebodyElseIsNotOverwrittenBlindly(t *testing.T) {
	h := startHarness(t, nil)
	h.addMany("k", 64)
	h.settled("k")

	// Another server is far ahead with its manifest, and the file it names exists
	h.store.put(manifestPath("k"), `{"format":1,"last":640}`)
	h.store.put(linePath("k", 640), "of the other server")
	h.addMany("k", 64)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":640}`)

	// Now it is read first, and the better hint of the other server is kept
	h.store.clearCalls()
	h.addMany("k", 64)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":640}`)
	if calls := h.lineCalls("k"); !strings.HasSuffix(calls, "create 192, read manifest, head 640, read point") {
		t.Errorf("store calls = %s, want the manifest to be read and left alone", calls)
	}

	// A manifest that is behind is replaced, with the etag that was just read
	h.store.put(manifestPath("k"), `{"format":1,"last":7}`)
	h.addMany("k", 64)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":7}`)
	h.addMany("k", 64)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":320}`)
}

// After a restore the manifest can be newer than the files. It names a file that
// does not exist, so every cold start searches the end from the beginning. A server
// that does not know the etag of the manifest must not take it for the hint of a
// server that is ahead, or it would never be put right.
func TestManifest_ThatNamesAMissingFileIsReplaced(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.ManifestCacheMb = 0 })
	h.fill("k", 1, 190)
	h.store.put(manifestPath("k"), `{"format":1,"last":100000}`)
	h.addMany("k", 1)
	h.store.clearCalls()
	if got := h.add("k", "x"); got != 192 {
		t.Fatalf("position = %d, want 192", got)
	}
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":192}`)
	if calls := h.lineCalls("k"); !strings.HasSuffix(calls, "create 192, read manifest, head 100000, replace manifest, read point") {
		t.Errorf("store calls = %s, want one HEAD of the file the manifest names before it is replaced", calls)
	}
	assertMetric(t, h.metrics, `nimbusdb_manifest_write_failures_total 0`)
}

// When the file a manifest names cannot be looked for, the manifest is left alone:
// it may be the hint of a server that is ahead.
func TestManifest_ThatMayBeAheadIsKeptWhenItsFileCannotBeChecked(t *testing.T) {
	captureLog(t)
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.ManifestCacheMb = 0 })
	h.fill("k", 1, 63)
	h.store.put(manifestPath("k"), `{"format":1,"last":100000}`)
	// The cold start looks for the same file; only the look after the write fails
	var written atomic.Bool
	h.store.setHook(func(_ context.Context, operation, file string) error {
		if operation == "create" {
			written.Store(true)
		}
		if operation == "head" && strings.HasSuffix(file, lineObject("k", 100000)) && written.Load() {
			return blob.ErrUnavailable
		}
		return nil
	})
	if got := h.add("k", "x"); got != 64 {
		t.Fatalf("position = %d, want 64", got)
	}
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":100000}`)
	assertMetric(t, h.metrics, `nimbusdb_manifest_write_failures_total 1`)
}

// The client has its answer when the manifest is written, so a problem with the bucket
// shows only in the log. An operator has to look at that one; anything else passes by itself.
func TestManifest_LogLevelOfAFailedWrite(t *testing.T) {
	for err, level := range map[error]string{
		blob.ErrBucketNotFound: "error", blob.ErrAccessDenied: "error", blob.ErrCredentialsRefused: "error",
		blob.ErrUnavailable: "warn", blob.ErrAlreadyExists: "warn",
	} {
		t.Run(err.Error(), func(t *testing.T) {
			logged := captureLog(t)
			h := startHarness(t, nil)
			h.fill("k", 1, 63)
			h.store.setHook(func(_ context.Context, operation, _ string) error {
				if operation == "replace" {
					return err
				}
				return nil
			})
			if got := h.add("k", "x"); got != 64 {
				t.Fatalf("position = %d, want 64", got)
			}
			h.settled("k")
			for line := range strings.Lines(logged.String()) {
				if strings.Contains(line, "Failed to write the manifest") {
					if !strings.Contains(line, `"level":"`+level+`"`) {
						t.Errorf("log line %s, want level %s", line, level)
					}
					return
				}
			}
			t.Errorf("log = %s, want the failed write", logged.String())
		})
	}
}

// A manifest that names the same position needs no write.
func TestManifest_ThatIsUpToDateIsNotWrittenAgain(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.ManifestCacheMb = 0 })
	h.fill("k", 1, 63)
	h.store.put(manifestPath("k"), `{"format":1,"last":64}`)
	h.store.clearCalls()
	if got := h.add("k", "x"); got != 64 {
		t.Fatalf("position = %d, want 64", got)
	}
	h.settled("k")
	if calls := h.lineCalls("k"); !strings.HasSuffix(calls, "create 64, read manifest, read point") {
		t.Errorf("store calls = %s, want the manifest to be read and left alone", calls)
	}
}

// A manifest of another format can also appear while the line is in use.
func TestManifest_OfAnotherFormatIsNeverOverwrittenLater(t *testing.T) {
	logged := captureLog(t)
	h := startHarness(t, nil)
	h.addMany("k", 64)
	h.settled("k")
	h.store.put(manifestPath("k"), `{"format":2}`)

	h.addMany("k", 128)
	h.settled("k")
	h.assertManifest("k", `{"format":2}`)
	if !strings.Contains(logged.String(), "unknown format") {
		t.Errorf("log = %s, want the reason the manifest was not written", logged.String())
	}
}

// Without the manifest cache every request looks for the end again, and the
// manifest is still written.
func TestManifest_WithoutTheCache(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.Db.ManifestCacheMb = 0 })
	h.addMany("k", 2)
	h.assertLineCalls("k", "read manifest, head 1, create 1, read manifest, head 1, head 2, create 2")

	h.addMany("k", 126)
	h.settled("k")
	h.assertManifest("k", `{"format":1,"last":128}`)
}

// A panic while the manifest is written must not take the worker down.
func TestManifest_PanicDoesNotStopTheWorker(t *testing.T) {
	logged := captureLog(t)
	h := startHarness(t, nil)
	h.addMany("k", 63)
	h.store.setHook(func(_ context.Context, operation, _ string) error {
		if operation == "replace" {
			panic("test panic in the store")
		}
		return nil
	})
	if got := h.add("k", "x"); got != 64 {
		t.Errorf("position = %d, want 64", got)
	}
	h.settled("k")
	h.store.setHook(nil)
	if !strings.Contains(logged.String(), "Recovered from panic while writing a manifest") {
		t.Errorf("log = %s, want the recovered panic", logged.String())
	}
	assertMetric(t, h.metrics, `nimbusdb_manifest_write_failures_total 1`)

	// The state of the line was dropped with the panic and is found again
	h.store.clearCalls()
	if got := h.add("k", "x"); got != 65 {
		t.Errorf("position after the panic = %d, want 65", got)
	}
	if calls := h.lineCalls("k"); !strings.HasPrefix(calls, "read manifest, head 1,") {
		t.Errorf("store calls = %s, want a cold start", calls)
	}
}
