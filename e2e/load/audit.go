// Package load sends large numbers of requests and accounts for every one of them.
//
// Audit is for correctness under load: it finds replies that are lost, duplicated or belong to another request.
// Ledger finds acknowledged writes of points that are lost, repeated, reordered or damaged. LineLedger does so for lines.
// Closed and Open are for measurements: closed-loop and open-loop load with latency percentiles.
package load

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/nats-io/nats.go"
)

// maxExamples limits how many broken replies are kept word for word.
const maxExamples = 5

// Check inspects a valid reply and returns an error when its content is wrong for the request it answers.
type Check func(status int, body []byte) error

// Audit sends requests without waiting for the replies and matches every reply to its request.
type Audit struct {
	// conn sends the requests and receives the replies.
	conn *nats.Conn
	// inbox is the common start of all reply subjects of this audit.
	inbox string
	// room holds one token per unanswered request and so limits how many there are.
	room chan struct{}

	// mu guards everything below.
	mu sync.Mutex
	// pending holds the requests that have no reply yet, by request number.
	pending map[int]pendingRequest
	// nextID is the number of the next request. Numbers are never reused.
	nextID int
	// result collects what came back.
	result Result
}

// pendingRequest is a request that waits for its reply.
type pendingRequest struct {
	// sentAt is when it was published.
	sentAt time.Time
	// check verifies the content of the reply.
	check Check
	// page follows the messages of a line read. It is nil for requests with a single reply.
	page *page
}

// page is the answer to a line read that is still arriving.
type page struct {
	// rules check each message.
	rules *harness.PageRules
	// check verifies each object. It may be nil.
	check ObjectCheck
	// problem is the first thing that was wrong.
	problem error
}

// ObjectCheck inspects one object of a line read and returns an error when it cannot be at this position.
type ObjectCheck func(position int, body []byte) error

// Result is the account of all requests of an audit.
type Result struct {
	// Sent is the number of requests.
	Sent int
	// ByStatus counts the replies by status code.
	ByStatus map[int]int
	// Latencies holds the time to reply of every request by status code.
	Latencies map[int]Latencies
	// NoResponder counts requests that reached nobody.
	NoResponder int
	// Lost counts requests without any reply.
	Lost int
	// Duplicates counts replies beyond the first one.
	Duplicates int
	// Broken counts replies that violate the contract or carry the wrong content.
	Broken int
	// Examples describes the first few broken replies.
	Examples []string
}

// NewAudit prepares an audit on a connection.
//
// params:
//   - t: The running test.
//   - conn: The connection to use. Several audits may share one.
//   - unanswered: How many requests may wait for a reply at the same time. Submit blocks above that.
//
// return:
//   - *Audit: The audit, ready for Submit.
func NewAudit(t testing.TB, conn *nats.Conn, unanswered int) *Audit {
	t.Helper()
	audit := &Audit{
		conn:    conn,
		inbox:   nats.NewInbox(),
		room:    make(chan struct{}, unanswered),
		pending: map[int]pendingRequest{},
		result:  Result{ByStatus: map[int]int{}, Latencies: map[int]Latencies{}},
	}
	subscription, err := conn.Subscribe(audit.inbox+".*", audit.receive)
	if err != nil {
		t.Fatalf("subscribe to replies: %v", err)
	}
	// The client must never be the one that drops replies.
	if err := subscription.SetPendingLimits(-1, -1); err != nil {
		t.Fatalf("lift the client's pending limits: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })
	return audit
}

// submitLimit is how long Submit waits for room. A server that never answers must not hang the test.
const submitLimit = time.Minute

// Submit sends one request and returns without waiting for the reply.
//
// params:
//   - msg: The request. Its reply subject is set by the audit.
//   - check: Verifies the content of the reply. It may be nil.
//
// return:
//   - error: Why the request could not be sent.
func (a *Audit) Submit(msg *nats.Msg, check Check) error {
	return a.submit(msg, pendingRequest{check: check})
}

// SubmitLineRead sends a line read and returns without waiting for its page. The request is answered when the last message
// of the page is here.
//
// params:
//   - msg: The request. Its reply subject is set by the audit.
//   - check: Verifies each object. It may be nil.
//
// return:
//   - error: Why the request could not be sent.
func (a *Audit) SubmitLineRead(msg *nats.Msg, check ObjectCheck) error {
	return a.submit(msg, pendingRequest{page: &page{rules: harness.NewPageRules(msg), check: check}})
}

// submit sends a request once there is room for it.
func (a *Audit) submit(msg *nats.Msg, request pendingRequest) error {
	if err := a.waitForRoom(); err != nil {
		return err
	}
	a.mu.Lock()
	id := a.nextID
	a.nextID++
	a.result.Sent++
	request.sentAt = time.Now()
	a.pending[id] = request
	a.mu.Unlock()

	msg.Reply = a.inbox + "." + strconv.Itoa(id)
	if err := a.conn.PublishMsg(msg); err != nil {
		a.book(func(r *Result) { r.Sent--; delete(a.pending, id) })
		<-a.room
		return err
	}
	return nil
}

// MustSubmit is Submit for the goroutine of the test itself, which ends when the request cannot be sent.
//
// params:
//   - t: The running test.
//   - msg: The request.
//   - check: Verifies the content of the reply. It may be nil.
func (a *Audit) MustSubmit(t testing.TB, msg *nats.Msg, check Check) {
	t.Helper()
	if err := a.Submit(msg, check); err != nil {
		t.Fatalf("send request: %v", err)
	}
}

// waitForRoom blocks while the allowed number of requests is unanswered.
func (a *Audit) waitForRoom() error {
	select {
	case a.room <- struct{}{}:
		return nil
	default: // No room yet, so a timer is worth its price.
	}
	timer := time.NewTimer(submitLimit)
	defer timer.Stop()
	select {
	case a.room <- struct{}{}:
		return nil
	case <-timer.C:
		return fmt.Errorf("%d requests are open and none was answered for %v", cap(a.room), submitLimit)
	}
}

// receive books one reply. NATS calls it for one message at a time.
func (a *Audit) receive(msg *nats.Msg) {
	now := time.Now()
	id, err := strconv.Atoi(msg.Subject[strings.LastIndexByte(msg.Subject, '.')+1:])
	if err != nil {
		return
	}
	a.mu.Lock()
	request, waiting := a.pending[id]
	a.mu.Unlock()
	if !waiting {
		a.book(func(r *Result) { r.Duplicates++ })
		return
	}
	if len(msg.Data) == 0 && msg.Header.Get("Status") == "503" {
		a.book(func(r *Result) { r.NoResponder++; delete(a.pending, id) })
		<-a.room
		return
	}
	status, problem, complete := request.judge(msg)
	if !complete {
		return
	}
	defer func() { <-a.room }()
	a.book(func(r *Result) {
		delete(a.pending, id)
		r.ByStatus[status]++
		r.Latencies[status] = append(r.Latencies[status], now.Sub(request.sentAt))
		if problem == nil {
			return
		}
		r.Broken++
		if len(r.Examples) < maxExamples {
			r.Examples = append(r.Examples, problem.Error())
		}
	})
}

// judge checks one message and reports whether the request is answered with it.
func (r pendingRequest) judge(msg *nats.Msg) (status int, problem error, complete bool) {
	if r.page == nil {
		status, problem = harness.ParseReply(msg)
		if problem == nil && r.check != nil {
			problem = r.check(status, msg.Data)
		}
		return status, problem, true
	}
	message, last, err := r.page.rules.Check(msg)
	if err == nil && !last && r.page.check != nil {
		err = r.page.check(message.Position, message.Body)
	}
	if r.page.problem == nil {
		r.page.problem = err
	}
	return message.Status, r.page.problem, last
}

// book changes the result under the lock. A request leaves the pending set in the same step that counts its reply, so
// Finish never sees one that is neither pending nor counted.
func (a *Audit) book(change func(*Result)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change(&a.result)
}

// Finish waits for the outstanding replies and returns the account. Requests still open after the limit are lost.
//
// params:
//   - limit: How long to wait for the last replies.
//
// return:
//   - Result: The final account.
func (a *Audit) Finish(limit time.Duration) Result {
	deadline := time.Now().Add(limit)
	_ = a.conn.FlushTimeout(limit)
	for a.Open() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// One more round trip lets a duplicate that is already on its way arrive.
	_ = a.conn.FlushTimeout(time.Second)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.result.Lost = len(a.pending)
	return a.result
}

// Answered returns how many replies of the server have arrived so far.
//
// return:
//   - int: The number of replies, without those of NATS that say nobody is there.
func (a *Audit) Answered() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	total := 0
	for _, count := range a.result.ByStatus {
		total += count
	}
	return total
}

// NoResponder returns how many requests have reached nobody so far.
//
// return:
//   - int: The number of requests.
func (a *Audit) NoResponder() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.result.NoResponder
}

// Open returns how many requests wait for a reply.
//
// return:
//   - int: The number of requests.
func (a *Audit) Open() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

// EveryRequestAnsweredOnce asserts that no reply was lost, duplicated or wrong.
//
// params:
//   - t: The running test.
func (r Result) EveryRequestAnsweredOnce(t testing.TB) {
	t.Helper()
	if r.Lost > 0 || r.Duplicates > 0 || r.Broken > 0 {
		t.Errorf("of %d requests: %d without a reply, %d replies too many, %d wrong replies %q",
			r.Sent, r.Lost, r.Duplicates, r.Broken, r.Examples)
	}
}

// OnlyStatuses asserts that no reply had a status outside the given ones.
//
// params:
//   - t: The running test.
//   - allowed: The acceptable status codes.
func (r Result) OnlyStatuses(t testing.TB, allowed ...int) {
	t.Helper()
	for status, count := range r.ByStatus {
		if !slices.Contains(allowed, status) {
			t.Errorf("%d replies had status %d, only %v are acceptable here", count, status, allowed)
		}
	}
}

// String summarises the result for the test log.
//
// return:
//   - string: One line.
func (r Result) String() string {
	text := fmt.Sprintf("%d requests:", r.Sent)
	for _, status := range slices.Sorted(maps.Keys(r.ByStatus)) {
		text += fmt.Sprintf(" %d×%d (%s)", r.ByStatus[status], status, r.Latencies[status].Summary())
	}
	return text + fmt.Sprintf(" no responder %d, lost %d, duplicates %d, broken %d",
		r.NoResponder, r.Lost, r.Duplicates, r.Broken)
}

// Merge adds up the accounts of several audits.
//
// params:
//   - results: The accounts to add.
//
// return:
//   - Result: Their sum.
func Merge(results ...Result) Result {
	total := Result{ByStatus: map[int]int{}, Latencies: map[int]Latencies{}}
	for _, result := range results {
		total.Sent += result.Sent
		total.NoResponder += result.NoResponder
		total.Lost += result.Lost
		total.Duplicates += result.Duplicates
		total.Broken += result.Broken
		total.Examples = append(total.Examples, result.Examples...)
		for status, count := range result.ByStatus {
			total.ByStatus[status] += count
			total.Latencies[status] = append(total.Latencies[status], result.Latencies[status]...)
		}
	}
	return total
}
