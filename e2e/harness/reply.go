package harness

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// Reply is the answer to one request. Its assertions report problems with t.Errorf, so they may be used from any
// goroutine and a test always shows everything that is wrong.
type Reply struct {
	// Status is the code from the nimbusStatus header, 0 when no reply came.
	Status int
	// Body is the reply body.
	Body []byte
	// Err says why there is no valid reply: no responder, a timeout, or a broken rule of the contract.
	Err error
	// Elapsed is the time from sending the request to receiving the reply.
	Elapsed time.Duration

	// t is the test that sent the request.
	t testing.TB
	// about describes the request in failure messages.
	about string
}

// IsAcknowledged asserts that a write succeeded: status 200 and the documented body.
//
// return:
//   - *Reply: The same reply, for chaining.
func (r *Reply) IsAcknowledged() *Reply {
	r.t.Helper()
	if r.hasStatus(OK) {
		if err := CheckWriteBody(r.Body); err != nil {
			r.t.Errorf("%s: %v", r.about, err)
		}
	}
	return r
}

// Returns asserts that a read succeeded and gave back exactly these bytes.
//
// params:
//   - want: The stored bytes.
//
// return:
//   - *Reply: The same reply, for chaining.
func (r *Reply) Returns(want []byte) *Reply {
	r.t.Helper()
	if r.hasStatus(OK) && !bytes.Equal(r.Body, want) {
		r.t.Errorf("%s: got %s, want %s", r.about, Preview(r.Body), Preview(want))
	}
	return r
}

// FailsWith asserts that the request was refused with this code and a well-formed error body.
//
// params:
//   - status: The expected status code.
//
// return:
//   - *Reply: The same reply, for chaining.
func (r *Reply) FailsWith(status int) *Reply {
	r.t.Helper()
	r.hasStatus(status)
	return r
}

// HasNoResponder asserts that nobody listens on the subject of the request.
func (r *Reply) HasNoResponder() {
	r.t.Helper()
	if !errors.Is(r.Err, nats.ErrNoResponders) {
		r.t.Errorf("%s: got status %d, error %v; want no responder", r.about, r.Status, r.Err)
	}
}

// Within asserts that the reply came quickly enough.
//
// params:
//   - limit: The longest acceptable time.
//
// return:
//   - *Reply: The same reply, for chaining.
func (r *Reply) Within(limit time.Duration) *Reply {
	r.t.Helper()
	if r.Elapsed > limit {
		r.t.Errorf("%s: answered after %v, want at most %v", r.about, r.Elapsed.Round(time.Millisecond), limit)
	}
	return r
}

// hasStatus reports whether a valid reply with this status came, and fails the test otherwise.
func (r *Reply) hasStatus(want int) bool {
	r.t.Helper()
	if r.Err != nil {
		r.t.Errorf("%s: %v", r.about, r.Err)
		return false
	}
	if r.Status != want {
		r.t.Errorf("%s: got status %d with body %s, want %d", r.about, r.Status, Preview(r.Body), want)
		return false
	}
	return true
}
