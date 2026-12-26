package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

func TestLineWrite_AddsObjectsInOrder(t *testing.T) {
	h := startHarness(t, nil)

	reply := h.request(lineWriteRequest("/visits/42", "first"))
	assertReply(t, reply, SuccessCode, `{"error":"","status":200,"position":1}`)
	// The overwrite header means nothing for a line, whatever it says
	if got := h.add("visits/42", "second"); got != 2 {
		t.Errorf("second object got position %d, want 2", got)
	}
	if got := h.request(lineWriteRequest("visits/42", "", "overwrite", "maybe")); string(got.Data) != `{"error":"","status":200,"position":3}` {
		t.Errorf("third write = %q", got.Data)
	}

	h.assertLine("visits/42", "first", "second", "")
	h.assertLineCalls("visits/42", "read manifest, head 1, create 1, create 2, create 3")
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="line_write",status="200"} 3`)
	assertMetric(t, h.metrics, `nimbusdb_payload_bytes_sum{operation="line_write"} 11`)
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="create",result="ok"} 3`)
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="head",result="not_found"} 1`)
}

// The point object and the line of a key do not know of each other, and lines of
// the same name in two buckets are two lines.
func TestLineWrite_KeepsPointsAndBucketsApart(t *testing.T) {
	h := startHarness(t, nil)
	assertReply(t, h.request(writeRequest("k", "the point")), SuccessCode, okBody)
	if got := h.add("k", "of the line"); got != 1 {
		t.Errorf("first line object got position %d", got)
	}
	inOther := lineWriteRequest("k", "other bucket")
	inOther.Header.Set("bucketName", "other")
	assertReply(t, h.request(inOther), SuccessCode, `{"error":"","status":200,"position":1}`)

	assertReply(t, h.request(readRequest("k")), SuccessCode, "the point")
	h.assertLine("k", "of the line")
	if got, _ := h.store.object("other/k/0000000001.bin"); string(got) != "other bucket" {
		t.Errorf("object in the other bucket = %q", got)
	}
}

func TestLineWrite_IsRefusedOnTheWrongShard(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 16 })
	for shard := range 16 {
		msg := lineWriteRequest("visits/42", "x")
		msg.Subject = fmt.Sprintf("nimbus.shards.%d.op", shard)
		want := ErrorCodeBadRequest
		if uint64(shard) == ShardOf("visits/42", 16) {
			want = SuccessCode
		}
		assertReply(t, h.request(msg), want, "")
	}
	h.assertLine("visits/42", "x")
}

// A server that knows nothing about a line finds its end with few requests:
// first at doubling distances, then by halving the range that is left.
func TestLineWrite_ColdStartSearchesTheEnd(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 5)

	if got := h.add("k", "new"); got != 6 {
		t.Errorf("position = %d, want 6", got)
	}
	h.assertLineCalls("k", "read manifest, head 1, head 2, head 4, head 8, head 6, head 5, create 6")

	// From now on the end is known
	if got := h.add("k", "next"); got != 7 {
		t.Errorf("position = %d, want 7", got)
	}
	h.assertLineCalls("k", "create 7")
	assertMetric(t, h.metrics, `nimbusdb_storage_operation_duration_seconds_count{operation="head",result="ok"} 4`)
	assertMetric(t, h.metrics, `nimbusdb_line_end_searches_total 1`)
	assertMetric(t, h.metrics, `nimbusdb_cache_misses_total{cache="manifest"} 1`)
	assertMetric(t, h.metrics, `nimbusdb_cache_hits_total{cache="manifest"} 1`)
}

// The manifest says where the end was. The search starts there, after a look whether
// that object really exists.
func TestLineWrite_ColdStartBeginsAtTheManifest(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 70)
	h.store.put(manifestPath("k"), `{"format":1,"last":64}`)

	if got := h.add("k", "new"); got != 71 {
		t.Errorf("position = %d, want 71", got)
	}
	h.assertLineCalls("k", "read manifest, head 64, head 65, head 66, head 68, head 72, head 70, head 71, create 71")
}

// The manifest is exactly right: one request shows that its object exists, one that nothing follows.
func TestLineWrite_ColdStartWithAnExactManifest(t *testing.T) {
	h := startHarness(t, nil)
	h.fill("k", 1, 64)
	h.store.put(manifestPath("k"), `{"format":1,"last":64}`)

	if got := h.add("k", "new"); got != 65 {
		t.Errorf("position = %d, want 65", got)
	}
	h.assertLineCalls("k", "read manifest, head 64, head 65, create 65")
}

// A manifest that names an object that does not exist is not believed at all. Writing
// behind it would leave a gap in the line.
func TestLineWrite_ManifestThatIsTooHighIsNotTrusted(t *testing.T) {
	for _, content := range []string{`{"format":1,"last":100}`, `{"format":1,"last":4}`} {
		h := startHarness(t, nil)
		h.fill("k", 1, 3)
		h.store.put(manifestPath("k"), content)

		if got := h.add("k", "new"); got != 4 {
			t.Errorf("manifest %s: position = %d, want 4", content, got)
		}
		if calls := h.lineCalls("k"); !strings.HasSuffix(calls, ", head 1, head 2, head 4, head 3, create 4") {
			t.Errorf("manifest %s: store calls = %s, want a search from the beginning", content, calls)
		}
	}
}

// The search finds the end of every line from every start, with about 2*log2(n) requests.
func TestSearchEnd(t *testing.T) {
	h := newHarness(t, nil)
	for length := int64(0); length <= 70; length++ {
		if length > 0 {
			h.fill("k", length, length)
		}
		for start := int64(0); start <= length; start++ {
			h.store.clearCalls()
			got, err := h.server.searchEnd(context.Background(), "bucket", "k", start)
			if err != nil || got != length {
				t.Fatalf("searchEnd from %d in a line of %d = %d, %v", start, length, got, err)
			}
			if requests := len(h.store.callList()); requests > 14 {
				t.Fatalf("searchEnd from %d in a line of %d needed %d requests", start, length, requests)
			}
		}
	}

	h.fill("long", 1, 100000)
	h.store.clearCalls()
	if got, err := h.server.searchEnd(context.Background(), "bucket", "long", 0); err != nil || got != 100000 {
		t.Fatalf("searchEnd in a line of 100000 = %d, %v", got, err)
	}
	if requests := len(h.store.callList()); requests > 34 {
		t.Errorf("searchEnd in a line of 100000 needed %d requests, want at most 34", requests)
	}
}

// Another writer has added an object behind our back. The object store refuses our
// file because it exists, and it is not ours: the object goes to the next position.
func TestLineWrite_PositionTakenByAnotherWriter(t *testing.T) {
	h := startHarness(t, nil)
	h.add("k", "one")
	h.store.clearCalls()
	h.fill("k", 2, 2)

	if got := h.add("k", "ours"); got != 3 {
		t.Errorf("position = %d, want 3", got)
	}
	h.assertLineCalls("k", "create 2, head 2, create 3")
	h.assertLine("k", "one", "object-2", "ours")
}

// After the second refusal in a row the end is searched instead of walked to.
func TestLineWrite_FarBehindSearchesInsteadOfWalking(t *testing.T) {
	h := startHarness(t, nil)
	h.add("k", "one")
	h.store.clearCalls()
	h.fill("k", 2, 40)

	if got := h.add("k", "ours"); got != 41 {
		t.Errorf("position = %d, want 41", got)
	}
	h.assertLineCalls("k", "create 2, head 2, create 3, head 3, head 4, head 5, head 7, head 11, head 19, head 35, head 67, "+
		"head 51, head 43, head 39, head 41, head 40, create 41")
	// One search at the cold start of the first write, one now
	assertMetric(t, h.metrics, `nimbusdb_line_end_searches_total 2`)
}

// The request was sent twice on its way. The object store answers "exists", but the
// file carries our attempt id: the write succeeded, once.
func TestLineWrite_RepeatedRequestIsOurOwnObject(t *testing.T) {
	h := startHarness(t, nil)
	h.add("k", "one")
	h.store.repeatCreates(func(string) bool { return true })

	if got := h.add("k", "two"); got != 2 {
		t.Errorf("position = %d, want 2", got)
	}
	h.store.repeatCreates(nil)
	if got := h.add("k", "three"); got != 3 {
		t.Errorf("position = %d, want 3", got)
	}
	h.assertLine("k", "one", "two", "three")
}

// Without a definite answer nothing is assumed: the client is told so, and the next
// write tries the same position again. Had the server counted the object as written,
// the next one would leave a gap.
func TestLineWrite_UnknownOutcomeDoesNotMoveTheEnd(t *testing.T) {
	h := startHarness(t, nil)
	h.add("k", "one")
	h.store.setHook(func(_ context.Context, operation, _, _ string) error {
		if operation == "create" {
			return fmt.Errorf("%w: timeout", blob.ErrUnavailable)
		}
		return nil
	})
	reply := h.request(lineWriteRequest("k", "never arrived"))
	assertReply(t, reply, ErrorCodeUnavailable, "")
	if !strings.Contains(string(reply.Data), "may or may not") {
		t.Errorf("body = %q, want it to say that the outcome is unknown", reply.Data)
	}
	h.store.setHook(nil)

	if got := h.add("k", "two"); got != 2 {
		t.Errorf("position after an unknown outcome = %d, want 2", got)
	}
	h.assertLine("k", "one", "two")
}

// The answer was lost, but the object did arrive. The next write finds it in its way
// and passes it.
func TestLineWrite_LostAnswerIsFoundByTheNextWrite(t *testing.T) {
	h := startHarness(t, nil)
	h.add("k", "one")
	h.store.loseAnswers(func(operation, _ string) bool { return operation == "create" })
	assertReply(t, h.request(lineWriteRequest("k", "arrived")), ErrorCodeUnavailable, "")
	h.store.loseAnswers(nil)
	h.store.clearCalls()

	if got := h.add("k", "three"); got != 3 {
		t.Errorf("position = %d, want 3", got)
	}
	h.assertLineCalls("k", "create 2, head 2, create 3")
	h.assertLine("k", "one", "arrived", "three")
}

// The object store says the file exists, and then cannot be asked whose it is.
func TestLineWrite_UnknownOwnerIsAnUnknownOutcome(t *testing.T) {
	for _, headError := range []error{blob.ErrUnavailable, blob.ErrNotFound, blob.ErrAccessDenied} {
		h := startHarness(t, nil)
		h.add("k", "one")
		h.fill("k", 2, 2)
		h.store.setHook(func(_ context.Context, operation, _, _ string) error {
			if operation == "head" {
				return headError
			}
			return nil
		})
		assertReply(t, h.request(lineWriteRequest("k", "x")), ErrorCodeUnavailable, "")
		h.store.setHook(nil)

		if got := h.add("k", "three"); got != 3 {
			t.Errorf("head error %v: position of the next write = %d, want 3", headError, got)
		}
	}
}

// What the object store answers to the write of the object decides the status.
func TestLineWrite_StorageAnswers(t *testing.T) {
	tests := []struct {
		operation string
		err       error
		want      int
	}{
		{"create", blob.ErrNotFound, ErrorCodeNotFound},
		{"create", blob.ErrAccessDenied, ErrorCodeForbidden},
		{"create", blob.ErrInvalidName, ErrorCodeBadRequest},
		{"create", blob.ErrUnavailable, ErrorCodeUnavailable},
		{"create", blob.ErrTooLarge, ErrorCodeUnavailable},
		{"create", errors.New("unexpected http://storage.internal:9000"), ErrorCodeUnavailable},
		// Looking for the end writes nothing, so its failures are what they are
		{"read", blob.ErrAccessDenied, ErrorCodeForbidden},
		{"read", blob.ErrUnavailable, ErrorCodeUnavailable},
		{"read", errors.New("unexpected http://storage.internal:9000"), ErrorCodeInternalServerError},
		{"head", blob.ErrAccessDenied, ErrorCodeForbidden},
		{"head", blob.ErrUnavailable, ErrorCodeUnavailable},
		{"head", errors.New("unexpected http://storage.internal:9000"), ErrorCodeInternalServerError},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s %v", tt.operation, tt.err), func(t *testing.T) {
			logged := captureLog(t)
			h := startHarness(t, nil)
			h.store.setHook(func(_ context.Context, operation, _, _ string) error {
				if operation == tt.operation {
					return tt.err
				}
				return nil
			})
			reply := h.request(lineWriteRequest("k", "x"))
			assertReply(t, reply, tt.want, "")
			if strings.Contains(string(reply.Data), "storage.internal") {
				t.Errorf("body = %q, it must not contain the storage error", reply.Data)
			}
			if !strings.Contains(logged.String(), `"fileName":"k"`) {
				t.Errorf("log = %s, want the failure with the file name", logged.String())
			}
			// Nothing of the failure stays behind
			h.store.setHook(nil)
			if got := h.add("k", "x"); got != 1 {
				t.Errorf("position of the next write = %d, want 1", got)
			}
		})
	}
}

// A failure while the end is searched after two refusals.
func TestLineWrite_SearchAfterRefusalsFails(t *testing.T) {
	h := startHarness(t, nil)
	h.add("k", "one")
	h.fill("k", 2, 9)
	h.store.setHook(func(_ context.Context, operation, _, fileName string) error {
		if operation == "head" && fileName == lineObject("k", 5) {
			return blob.ErrUnavailable
		}
		return nil
	})
	assertReply(t, h.request(lineWriteRequest("k", "x")), ErrorCodeUnavailable, "")
	h.store.setHook(nil)

	// What was learned before the search is kept: position 2 is known to be taken
	h.store.clearCalls()
	if got := h.add("k", "ten"); got != 10 {
		t.Errorf("position = %d, want 10", got)
	}
	if calls := h.lineCalls("k"); !strings.HasPrefix(calls, "create 3, head 3, create 4, head 4, head 5") {
		t.Errorf("store calls = %s, want the walk to go on at 3", calls)
	}
}

// An object of a line must fit into a reply together with the headers of a line read.
func TestLineWrite_SizeLimit(t *testing.T) {
	const maxPayload = 4096
	natsURL := startNATS(t, &natsserver.Options{MaxPayload: maxPayload}).ClientURL()
	h := newHarnessOn(t, natsURL, nil).start()

	if got := h.add("k", strings.Repeat("x", maxPayload-256)); got != 1 {
		t.Errorf("position of the largest object = %d", got)
	}
	h.store.clearCalls()
	assertReply(t, h.request(lineWriteRequest("k", strings.Repeat("x", maxPayload-255))), ErrorCodeTooLarge, "")
	h.assertLineCalls("k", "")
}

// A failure at any request of a cold start fails the write, and nothing wrong is remembered.
func TestLineWrite_ColdStartFailsAtAnyRequest(t *testing.T) {
	// The cold start of this line asks for: manifest, 64, 65, 66, 68, 72, 70, 71
	for _, failing := range []int64{64, 65, 68, 70, 71} {
		h := startHarness(t, nil)
		h.fill("k", 1, 70)
		h.store.put(manifestPath("k"), `{"format":1,"last":64}`)
		h.store.setHook(func(_ context.Context, operation, _, fileName string) error {
			if operation == "head" && fileName == lineObject("k", failing) {
				return blob.ErrUnavailable
			}
			return nil
		})
		assertReply(t, h.request(lineWriteRequest("k", "x")), ErrorCodeUnavailable, "")
		h.store.setHook(nil)
		if got := h.add("k", "x"); got != 71 {
			t.Errorf("failure at %d: position of the next write = %d, want 71", failing, got)
		}
	}
}
