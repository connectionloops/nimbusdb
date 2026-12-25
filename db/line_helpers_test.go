package db

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go"
)

// lineWriteRequest builds a line write for shard 0.
func lineWriteRequest(key, body string, headers ...string) *nats.Msg {
	return shardRequest(body, append([]string{"type", "2", "bucketName", "bucket", "fileName", key}, headers...)...)
}

// add writes an object to the line of a key and returns the position it got.
func (h *harness) add(key, body string) int64 {
	h.t.Helper()
	reply := h.request(lineWriteRequest(key, body))
	assertReply(h.t, reply, SuccessCode, "")
	var answer LineWriteResponse
	if err := json.Unmarshal(reply.Data, &answer); err != nil || answer.Status != SuccessCode || answer.Error != "" {
		h.t.Fatalf("reply to a line write = %q (%v)", reply.Data, err)
	}
	return answer.Position
}

// linePath returns the "bucket/file" of a line object in the test bucket.
func linePath(key string, position int64) string {
	return "bucket/" + lineObject(key, position)
}

// manifestPath returns the "bucket/file" of the manifest of a line in the test bucket.
func manifestPath(key string) string {
	return "bucket/" + manifestObject(key)
}

// fill puts the objects first to last into a line directly, as another writer would.
// The object at position n has the content "object-n".
func (h *harness) fill(key string, first, last int64) {
	for position := first; position <= last; position++ {
		h.store.put(linePath(key, position), fmt.Sprintf("object-%d", position))
	}
}

// lineCalls returns the store calls for one key in a short form: "head 5" for the
// line object 5, "read manifest", "create 6", "read point" and so on.
func (h *harness) lineCalls(key string) string {
	var short []string
	prefix := "bucket/" + key + "/"
	for _, call := range h.store.callList() {
		operation, path, _ := strings.Cut(call, " ")
		file, ofKey := strings.CutPrefix(path, prefix)
		if !ofKey {
			continue
		}
		switch file {
		case "manifest.json":
			file = "manifest"
		case "0.bin":
			file = "point"
		default:
			file = strings.TrimLeft(strings.TrimSuffix(file, ".bin"), "0")
		}
		short = append(short, operation+" "+file)
	}
	return strings.Join(short, ", ")
}

// assertLineCalls checks the store calls for a key since the last check, and forgets them.
func (h *harness) assertLineCalls(key, want string) {
	h.t.Helper()
	if got := h.lineCalls(key); got != want {
		h.t.Errorf("store calls for %q:\n got  %s\n want %s", key, got, want)
	}
	h.store.clearCalls()
}

// assertLine checks that the line of a key consists of exactly the given objects.
func (h *harness) assertLine(key string, want ...string) {
	h.t.Helper()
	for i, content := range want {
		if got, exists := h.store.object(linePath(key, int64(i+1))); !exists || string(got) != content {
			h.t.Errorf("object %d of %q = %q (exists %t), want %q", i+1, key, got, exists, content)
		}
	}
	if _, exists := h.store.object(linePath(key, int64(len(want)+1))); exists {
		h.t.Errorf("the line of %q has more than %d objects", key, len(want))
	}
}

// assertManifest checks the content of the manifest of a line, "" for no manifest.
func (h *harness) assertManifest(key, want string) {
	h.t.Helper()
	if got, _ := h.store.object(manifestPath(key)); string(got) != want {
		h.t.Errorf("manifest of %q = %q, want %q", key, got, want)
	}
}

// settled returns once the worker of a key has finished everything it had to do for
// earlier requests, including work after their replies: a worker takes its next
// request only then, and this sends one and waits for its answer.
func (h *harness) settled(key string) {
	h.t.Helper()
	h.request(readRequest(key))
}
