package db

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go"
)

// lineWriteRequest builds a line write for shard 0.
func lineWriteRequest(key, body string, headers ...string) *nats.Msg {
	return shardRequest(body, append([]string{"type", "2", "bucketName", "bucket", "partitionKey", key}, headers...)...)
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

// lineReadRequest builds a line read for shard 0. headers are name, value pairs, for
// example "from", "5", "limit", "10".
func lineReadRequest(key string, headers ...string) *nats.Msg {
	return shardRequest("", append([]string{"type", "3", "bucketName", "bucket", "partitionKey", key}, headers...)...)
}

// linePage is what a client got for one line read.
type linePage struct {
	// positions and objects are the nimbusPosition headers and the bodies of the
	// object messages, in the order they arrived.
	positions []int64
	objects   []string
	// status is the nimbusStatus header of the final message, body its body.
	status int
	body   string
	// final is the body of the final message, if it has the fields of a LineReadResponse.
	final LineReadResponse
}

// summary describes a page in one line, for comparing: "1,2,3 | 200 next=4 end=false".
// After a failure before the first object the final message has no next and end,
// which shows as "| 404 plain".
func (p linePage) summary() string {
	var positions []string
	for _, position := range p.positions {
		positions = append(positions, strconv.FormatInt(position, 10))
	}
	if !strings.Contains(p.body, `"next"`) {
		return fmt.Sprintf("%s | %d plain", strings.Join(positions, ","), p.status)
	}
	return fmt.Sprintf("%s | %d next=%d end=%t", strings.Join(positions, ","), p.status, p.final.Next, p.final.End)
}

// collectPage reads the messages of one line read from an inbox, up to and including
// the first one without a position, and checks them against the wire contract.
func (h *harness) collectPage(inbox *nats.Subscription) linePage {
	h.t.Helper()
	var page linePage
	for {
		msg, err := inbox.NextMsg(testWait)
		if err != nil {
			h.t.Fatalf("no final message after %d objects: %v", len(page.positions), err)
		}
		position := msg.Header.Get(PositionHeader)
		if position == "" {
			page.status, _ = strconv.Atoi(msg.Header.Get(StatusHeader))
			page.body = string(msg.Data)
			if err := json.Unmarshal(msg.Data, &page.final); err != nil || page.final.Status != page.status {
				h.t.Fatalf("final message has status %q and body %q (%v)", msg.Header.Get(StatusHeader), msg.Data, err)
			}
			if (page.status == SuccessCode) != (page.final.Error == "") {
				h.t.Fatalf("final message with status %d has the error text %q", page.status, page.final.Error)
			}
			return page
		}
		if msg.Header.Get(StatusHeader) != "200" {
			h.t.Fatalf("object message has status %q", msg.Header.Get(StatusHeader))
		}
		number, err := strconv.ParseInt(position, 10, 64)
		if err != nil {
			h.t.Fatalf("object message has position %q", position)
		}
		page.positions = append(page.positions, number)
		page.objects = append(page.objects, string(msg.Data))
	}
}

// startLineRead sends a line read and returns a function that waits for its page.
func (h *harness) startLineRead(msg *nats.Msg) (await func() linePage) {
	h.t.Helper()
	msg.Reply = nats.NewInbox()
	inbox, err := h.client.SubscribeSync(msg.Reply)
	if err != nil {
		h.t.Fatalf("failed to subscribe to the reply inbox: %v", err)
	}
	if err := h.client.PublishMsg(msg); err != nil {
		h.t.Fatalf("failed to send to %s: %v", msg.Subject, err)
	}
	return func() linePage {
		h.t.Helper()
		page := h.collectPage(inbox)
		h.assertNothingMore(inbox)
		return page
	}
}

// assertNothingMore fails the test if a message follows the final message of a page.
// When both flushes have returned, everything the Server has published so far has
// passed through NATS and reached the client.
func (h *harness) assertNothingMore(inbox *nats.Subscription) {
	h.t.Helper()
	if h.server.nc.IsConnected() {
		if err := h.server.nc.Flush(); err != nil {
			h.t.Fatalf("flush of the server connection failed: %v", err)
		}
	}
	if err := h.client.Flush(); err != nil {
		h.t.Fatalf("flush of the client connection failed: %v", err)
	}
	if pending, _, _ := inbox.Pending(); pending != 0 {
		extra, _ := inbox.NextMsg(testWait)
		h.t.Fatalf("%d messages after the final message, the first with headers %v and body %q", pending, extra.Header, extra.Data)
	}
	_ = inbox.Unsubscribe()
}

// readLine sends a line read and waits for its page.
func (h *harness) readLine(key string, headers ...string) linePage {
	h.t.Helper()
	return h.startLineRead(lineReadRequest(key, headers...))()
}

// assertPage reads a page and compares its summary and its objects, which must be
// the ones fill has put at their positions.
func (h *harness) assertPage(want string, key string, headers ...string) {
	h.t.Helper()
	page := h.readLine(key, headers...)
	if got := page.summary(); got != want {
		h.t.Errorf("line read of %q with %v:\n got  %s\n want %s (final body %s)", key, headers, got, want, page.body)
	}
	for i, position := range page.positions {
		if want := fmt.Sprintf("object-%d", position); page.objects[i] != want {
			h.t.Errorf("object at position %d = %q, want %q", position, page.objects[i], want)
		}
	}
}
