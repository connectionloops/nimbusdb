package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// PositionHeader is the header that a message with an object of a line has. The last message of a page lacks it.
const PositionHeader = "nimbusPosition"

// Limits of the line operations in the contract.
const (
	// MaxPageObjects is the default and the maximum of the header limit.
	MaxPageObjects = 1000
	// MaxPageBytes is the amount of data after which a page ends.
	MaxPageBytes = 8 << 20
	// LineWriteReserve is how much smaller than max_payload the body of a line write has to be.
	LineWriteReserve = 256
	// ManifestInterval is the number of objects after which the manifest of a line is written.
	ManifestInterval = 64
)

// From sets the first position of a line read.
//
// params:
//   - position: The position.
//
// return:
//   - Option: The change to apply to the request.
func From(position int) Option { return With("from", strconv.Itoa(position)) }

// Limit sets the largest number of objects of a page.
//
// params:
//   - objects: The number.
//
// return:
//   - Option: The change to apply to the request.
func Limit(objects int) Option { return With("limit", strconv.Itoa(objects)) }

// LineWriteRequest builds a line write without sending it.
//
// params:
//   - bucket: The bucketName header.
//   - file: The fileName header.
//   - body: The object to append.
//   - options: Changes to the plain request.
//
// return:
//   - *nats.Msg: The request message.
func (db *DB) LineWriteRequest(bucket, file string, body []byte, options ...Option) *nats.Msg {
	return db.request(TypeLineWrite, bucket, file, body, options)
}

// LineReadRequest builds a line read without sending it.
//
// params:
//   - bucket: The bucketName header.
//   - file: The fileName header.
//   - options: Changes to the plain request.
//
// return:
//   - *nats.Msg: The request message.
func (db *DB) LineReadRequest(bucket, file string, options ...Option) *nats.Msg {
	return db.request(TypeLineRead, bucket, file, nil, options)
}

// LineWrite appends an object to a line.
//
// params:
//   - bucket: The bucket name.
//   - file: The name of the line.
//   - body: The object.
//   - options: Changes to the plain request.
//
// return:
//   - *Reply: The answer.
func (db *DB) LineWrite(bucket, file string, body []byte, options ...Option) *Reply {
	return db.Send(db.LineWriteRequest(bucket, file, body, options...))
}

// IsStoredAt asserts that a line write succeeded and that the object got this position.
//
// params:
//   - want: The position.
//
// return:
//   - *Reply: The same reply, for chaining.
func (r *Reply) IsStoredAt(want int) *Reply {
	r.t.Helper()
	if got := r.Position(); got != 0 && got != want {
		r.t.Errorf("%s: stored at position %d, want %d", r.about, got, want)
	}
	return r
}

// Position asserts that a line write succeeded and returns where the object is.
//
// return:
//   - int: The position, 0 when the write failed.
func (r *Reply) Position() int {
	r.t.Helper()
	if !r.hasStatus(OK) {
		return 0
	}
	position, err := ParseLineWriteBody(r.Body)
	if err != nil {
		r.t.Errorf("%s: %v", r.about, err)
	}
	return position
}

// LineMessage is one message of the answer to a line read.
type LineMessage struct {
	// Position is that of the object in Body, or 0 in the last message of the page.
	Position int
	// Body is the object, or the JSON of the last message.
	Body []byte
	// Status is the outcome of the page, or 200 in a message with an object.
	Status int
	// Next is the position to go on with. It is 0 when the last message has none.
	Next int
	// End says that the page reached the end of the line.
	End bool
}

// ParseLineMessage reads one message of the answer to a line read and checks the rules that hold for each of them: a
// message with an object has exactly the headers nimbusStatus, which is 200, and nimbusPosition; the last message has only
// nimbusStatus and the documented JSON.
//
// params:
//   - msg: The message as it came from NATS.
//
// return:
//   - LineMessage: What it says.
//   - error: The first rule that it breaks, or nil.
func ParseLineMessage(msg *nats.Msg) (LineMessage, error) {
	positions, hasPosition := msg.Header[PositionHeader]
	if !hasPosition {
		return parseLastMessage(msg)
	}
	status := msg.Header[StatusHeader]
	if len(msg.Header) != 2 || len(positions) != 1 || len(status) != 1 || status[0] != "200" {
		return LineMessage{}, fmt.Errorf("a message with an object must have the headers %s: 200 and %s, but has %v", StatusHeader, PositionHeader, msg.Header)
	}
	position, err := parsePosition(positions[0])
	if err != nil {
		return LineMessage{}, err
	}
	// The size on the wire shows what the client library trims.
	want := replyHeaderSize + len(PositionHeader) + len(": \r\n") + len(positions[0])
	if size := msg.Size() - len(msg.Subject) - len(msg.Reply) - len(msg.Data); size != want {
		return LineMessage{}, fmt.Errorf("the header block of object %d has %d bytes, want %d", position, size, want)
	}
	return LineMessage{Position: position, Body: msg.Data, Status: OK}, nil
}

// parseLastMessage reads the message that ends a page. A request that was refused before the first object gets the same
// answer as any other refused request, without next and end.
func parseLastMessage(msg *nats.Msg) (LineMessage, error) {
	status, err := parseStatus(msg)
	last := LineMessage{Body: msg.Data, Status: status}
	if err != nil {
		return last, err
	}
	fields, err := parseObject(msg.Data, "error", "status", "next", "end")
	if err != nil {
		if status != OK {
			return last, checkFailureBody(status, msg.Data)
		}
		return last, fmt.Errorf("the body of the last message is not the documented JSON: %w (body %s)", err, Preview(msg.Data))
	}
	text, err := parseOutcome(status, fields, msg.Data)
	if err != nil {
		return last, err
	}
	if status == OK && text != "" {
		return last, fmt.Errorf("a successful page carries the error text %q", text)
	}
	if status != OK {
		if err := checkFailureText(status, text); err != nil {
			return last, err
		}
	}
	if last.Next, err = parsePosition(string(fields["next"])); err != nil {
		return last, fmt.Errorf("next: %w", err)
	}
	if err := json.Unmarshal(fields["end"], &last.End); err != nil || string(fields["end"]) == "null" {
		return last, fmt.Errorf("end is %s, want true or false", fields["end"])
	}
	return last, nil
}

// Page is the answer to one line read. Like Reply, its assertions report problems with t.Errorf.
type Page struct {
	// From is the position that was asked for.
	From int
	// Objects holds the objects in the order of their arrival. The first one has the position From.
	Objects [][]byte
	// Status, Next and End are from the last message.
	Status int
	// Next is the position to go on with, 0 when the last message has none.
	Next int
	// End says that the page reached the end of the line.
	End bool
	// Err says why the answer is not a valid page: no responder, no last message in time, or a broken rule of the contract.
	Err error
	// Elapsed is the time from sending the request to the last message.
	Elapsed time.Duration
	// LastBody is the body of the last message.
	LastBody []byte

	// t is the test that sent the request.
	t testing.TB
	// about describes the request in failure messages.
	about string
}

// PageRules follows the messages of one page as they arrive and checks the rules that hold for every page. The zero value
// with a request position is ready for use.
type PageRules struct {
	// From is the position that was asked for.
	From int
	// Limit is the largest number of objects that was asked for.
	Limit int

	// objects and bytes count what has come so far, and last is the size of the newest object.
	objects, bytes, last int
}

// Check takes the next message of the page.
//
// params:
//   - msg: The message as it came from NATS.
//
// return:
//   - LineMessage: What it says.
//   - bool: True when it is the last one.
//   - error: The first rule that is broken, or nil.
func (p *PageRules) Check(msg *nats.Msg) (LineMessage, bool, error) {
	message, err := ParseLineMessage(msg)
	expected := p.From + p.objects
	if err != nil {
		return message, message.Position == 0, err
	}
	if message.Position == 0 {
		return message, true, p.checkLast(message, expected)
	}
	if message.Position != expected {
		return message, false, fmt.Errorf("the object of position %d came where %d belongs", message.Position, expected)
	}
	p.objects++
	p.bytes += len(message.Body)
	p.last = len(message.Body)
	if p.objects > p.Limit {
		return message, false, fmt.Errorf("the page has more than the %d objects of its limit", p.Limit)
	}
	if p.bytes-p.last >= MaxPageBytes {
		return message, false, fmt.Errorf("the page went on after %d bytes", p.bytes-p.last)
	}
	return message, false, nil
}

// checkLast compares the last message with the objects before it.
func (p *PageRules) checkLast(message LineMessage, expected int) error {
	switch {
	case message.Next == 0 && p.objects > 0:
		return fmt.Errorf("the last message after %d objects lacks next and end: %s", p.objects, Preview(message.Body))
	case message.Next == 0:
		return nil
	case message.Status != OK && p.objects == 0:
		return fmt.Errorf("a line read that failed before its first object must be answered like any failure, without next and end: %s", Preview(message.Body))
	case message.Status != OK && message.End:
		return fmt.Errorf("a page that failed with %d claims to have reached the end", message.Status)
	case p.objects == 0 && message.Status == OK && !message.End:
		return errors.New("a page without an object and without an error must say that the line ends here")
	case p.objects == 0 && message.Next <= expected, message.Next == expected:
		// Behind the end of the line, next is a smaller position than the one that was asked for.
		return nil
	}
	return fmt.Errorf("next is %d after the objects %d to %d", message.Next, p.From, expected-1)
}

// numberIn returns the number in a request header, or a fallback when it has none that is valid.
func numberIn(msg *nats.Msg, name string, fallback int) int {
	if values := msg.Header[name]; len(values) > 0 {
		if number, err := strconv.Atoi(values[0]); err == nil {
			return number
		}
	}
	return fallback
}

// NewPageRules prepares the check of the answer to a line read.
//
// params:
//   - request: The request.
//
// return:
//   - *PageRules: The check, ready for the first message.
func NewPageRules(request *nats.Msg) *PageRules {
	return &PageRules{From: numberIn(request, "from", 1), Limit: numberIn(request, "limit", MaxPageObjects)}
}

// LineRead reads one page of a line.
//
// params:
//   - bucket: The bucket name.
//   - file: The name of the line.
//   - options: Changes to the plain request, such as From and Limit.
//
// return:
//   - *Page: The answer.
func (db *DB) LineRead(bucket, file string, options ...Option) *Page {
	db.t.Helper()
	return db.SendLineRead(db.LineReadRequest(bucket, file, options...))
}

// SendLineRead sends any line read and collects its messages until the last one. Whatever comes after that makes the test
// fail when it ends.
//
// params:
//   - msg: The request. Its reply subject is set here.
//
// return:
//   - *Page: The answer, or the reason there is none.
func (db *DB) SendLineRead(msg *nats.Msg) *Page {
	db.t.Helper()
	stream := db.OpenLineRead(msg)
	return stream.Finish()
}

// PageStream is a page that is still arriving.
type PageStream struct {
	// page is what has come so far.
	page *Page
	// rules check each message.
	rules *PageRules
	// messages receives them.
	messages *nats.Subscription
	// started is when the request was sent.
	started time.Time
}

// OpenLineRead sends a line read and returns at once, for tests that do something while the page arrives.
//
// params:
//   - msg: The request. Its reply subject is set here.
//
// return:
//   - *PageStream: The page to come.
func (db *DB) OpenLineRead(msg *nats.Msg) *PageStream {
	db.t.Helper()
	msg.Reply = nats.NewInbox()
	messages, err := db.Conn.SubscribeSync(msg.Reply)
	if err == nil {
		// The client must never be the one that drops messages.
		err = messages.SetPendingLimits(-1, -1)
	}
	if err != nil {
		db.t.Fatalf("subscribe to the reply subject: %v", err)
	}
	rules := NewPageRules(msg)
	about := fmt.Sprintf("%s from=%q limit=%q", describe(msg), msg.Header["from"], msg.Header["limit"])
	stream := &PageStream{page: &Page{From: rules.From, t: db.t, about: about}, rules: rules, messages: messages, started: time.Now()}
	db.t.Cleanup(func() {
		if count, _, err := messages.Pending(); err == nil && count > 0 {
			db.t.Errorf("%s: %d messages came after the last one", about, count)
		}
		_ = messages.Unsubscribe()
	})
	if err := db.Conn.PublishMsg(msg); err != nil {
		db.t.Fatalf("send a line read: %v", err)
	}
	return stream
}

// Next waits for one more message.
//
// params:
//   - limit: How long to wait.
//
// return:
//   - bool: False when the page is complete, or when its error is set.
func (s *PageStream) Next(limit time.Duration) bool {
	if s.page.Err != nil || s.page.Status != 0 {
		return false
	}
	msg, err := s.messages.NextMsg(limit)
	s.page.Elapsed = time.Since(s.started)
	if err != nil {
		s.page.Err = fmt.Errorf("after %d objects: %w", len(s.page.Objects), err)
		return false
	}
	if len(msg.Data) == 0 && msg.Header.Get("Status") == "503" {
		s.page.Err = nats.ErrNoResponders
		return false
	}
	message, last, err := s.rules.Check(msg)
	s.page.Err = err
	if last {
		s.page.Status, s.page.Next, s.page.End, s.page.LastBody = message.Status, message.Next, message.End, message.Body
		return false
	}
	s.page.Objects = append(s.page.Objects, message.Body)
	return err == nil
}

// Finish waits for the rest of the page.
//
// return:
//   - *Page: The complete page, or the reason why it is not complete.
func (s *PageStream) Finish() *Page {
	for s.Next(replyTimeout) {
	}
	return s.page
}

// Stop ends the subscription in the middle of the page, like a client that disappears.
func (s *PageStream) Stop() { _ = s.messages.Unsubscribe() }

// Outcome describes how the page ended, for failure messages. The body of the last message is in it, because it says why the
// server refused something.
//
// return:
//   - string: For example `status 503 after 0 objects, last message "...", error <nil>`.
func (p *Page) Outcome() string {
	return fmt.Sprintf("status %d after %d objects, last message %s, error %v", p.Status, len(p.Objects), Preview(p.LastBody), p.Err)
}

// hasStatus reports whether a valid page with this status came, and fails the test otherwise.
func (p *Page) hasStatus(want int) bool {
	p.t.Helper()
	if p.Err != nil {
		p.t.Errorf("%s: %v", p.about, p.Err)
		return false
	}
	if p.Status != want {
		p.t.Errorf("%s: got %s, want status %d", p.about, p.Outcome(), want)
		return false
	}
	return true
}

// Holds asserts that the page has exactly these objects, whatever its status is.
//
// params:
//   - want: The objects in order.
//
// return:
//   - *Page: The same page, for chaining.
func (p *Page) Holds(want ...[]byte) *Page {
	p.t.Helper()
	if len(p.Objects) != len(want) {
		p.t.Errorf("%s: got %s, want %d objects", p.about, p.Outcome(), len(want))
	}
	for i := range min(len(want), len(p.Objects)) {
		if !bytes.Equal(p.Objects[i], want[i]) {
			p.t.Errorf("%s: position %d holds %s, want %s", p.about, p.From+i, Preview(p.Objects[i]), Preview(want[i]))
			break
		}
	}
	return p
}

// EndsWith asserts that the page succeeded and what its last message says.
//
// params:
//   - next: The position to go on with.
//   - end: Whether the line ends there.
//
// return:
//   - *Page: The same page, for chaining.
func (p *Page) EndsWith(next int, end bool) *Page {
	p.t.Helper()
	if p.hasStatus(OK) && (p.Next != next || p.End != end) {
		p.t.Errorf("%s: the last message says next %d and end %v, want %d and %v", p.about, p.Next, p.End, next, end)
	}
	return p
}

// FailsWith asserts that the page ended with an error at this position.
//
// params:
//   - status: The expected status code.
//   - next: The first position that was not sent, or 0 when the request must be refused as a whole.
//
// return:
//   - *Page: The same page, for chaining.
func (p *Page) FailsWith(status, next int) *Page {
	p.t.Helper()
	if p.hasStatus(status) && (p.Next != next || p.End) {
		p.t.Errorf("%s: the last message says next %d and end %v, want %d and false: %s", p.about, p.Next, p.End, next, Preview(p.LastBody))
	}
	return p
}

// Within asserts that the page was complete quickly enough.
//
// params:
//   - limit: The longest acceptable time.
//
// return:
//   - *Page: The same page, for chaining.
func (p *Page) Within(limit time.Duration) *Page {
	p.t.Helper()
	if p.Elapsed > limit {
		p.t.Errorf("%s: complete after %v, want at most %v", p.about, p.Elapsed.Round(time.Millisecond), limit)
	}
	return p
}

// HasNoResponder asserts that nobody listens on the subject of the request.
func (p *Page) HasNoResponder() {
	p.t.Helper()
	if !errors.Is(p.Err, nats.ErrNoResponders) {
		p.t.Errorf("%s: got %s, want no responder", p.about, p.Outcome())
	}
}

// ReadLine reads a line page by page, as a client has to, until it hears that the line ends.
//
// params:
//   - bucket: The bucket name.
//   - file: The name of the line.
//   - options: Changes to each request, such as Limit. From is set by this function.
//
// return:
//   - [][]byte: All objects. A page that fails ends the test.
func (db *DB) ReadLine(bucket, file string, options ...Option) [][]byte {
	db.t.Helper()
	var objects [][]byte
	for {
		page := db.LineRead(bucket, file, append([]Option{From(len(objects) + 1)}, options...)...)
		if !page.hasStatus(OK) {
			db.t.FailNow()
		}
		objects = append(objects, page.Objects...)
		if page.End {
			return objects
		}
	}
}

// LargestLineWrite returns how many bytes the largest object of a line can have.
//
// return:
//   - int: The size, 256 bytes below max_payload.
func (db *DB) LargestLineWrite() int { return int(db.Conn.MaxPayload()) - LineWriteReserve }
