package load

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// LineLedger remembers what clients appended to a set of lines, and decides afterwards whether each line is right. Every
// attempt has a content of its own, so an object that was lost, stored twice, damaged or put into another line shows.
type LineLedger struct {
	// bucket holds the lines.
	bucket string
	// size is the length of each object in bytes.
	size int

	// mu guards the attempts.
	mu sync.Mutex
	// attempts holds every write by line, in the order of sending.
	attempts map[string][]attempt
}

// attempt is what the client knows about one line write.
type attempt struct {
	// sent and answered are the times of the request and of its acknowledgement.
	sent, answered time.Time
	// position is where the server says that the object is, or 0 without an acknowledgement.
	position int
}

// NewLineLedger starts with a set of lines that do not exist yet.
//
// params:
//   - bucket: The bucket of the lines.
//   - size: The length of each object in bytes, at least 128.
//
// return:
//   - *LineLedger: The empty ledger.
func NewLineLedger(bucket string, size int) *LineLedger {
	return &LineLedger{bucket: bucket, size: max(size, smallestSize), attempts: map[string][]attempt{}}
}

// Write announces the next object of a line. Send it at once.
//
// params:
//   - line: The name of the line.
//
// return:
//   - body: What to append.
//   - acknowledged: Has to be called with the position when the write was answered with 200, right after the reply came.
func (l *LineLedger) Write(line string) (body []byte, acknowledged func(position int)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	number := len(l.attempts[line])
	l.attempts[line] = append(l.attempts[line], attempt{sent: time.Now()})
	return numberedContent(line, number, l.size), func(position int) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.attempts[line][number].position = position
		l.attempts[line][number].answered = time.Now()
	}
}

// SubmitWrite sends the next object of a line without waiting for the reply.
//
// params:
//   - audit: Sends it and checks the reply.
//   - db: Builds the request.
//   - line: The name of the line.
//
// return:
//   - error: Why it could not be sent.
func (l *LineLedger) SubmitWrite(audit *Audit, db *harness.DB, line string) error {
	body, acknowledged := l.Write(line)
	return audit.Submit(db.LineWriteRequest(l.bucket, line, body), func(status int, body []byte) error {
		if status != harness.OK {
			return nil
		}
		position, err := harness.ParseLineWriteBody(body)
		if err == nil {
			acknowledged(position)
		}
		return err
	})
}

// SubmitRead sends a line read without waiting for its page. Each object must be one of this line, at its position.
//
// params:
//   - audit: Sends it and checks the messages.
//   - db: Builds the request.
//   - line: The name of the line.
//   - options: Changes to the request, such as harness.From.
//
// return:
//   - error: Why it could not be sent.
func (l *LineLedger) SubmitRead(audit *Audit, db *harness.DB, line string, options ...harness.Option) error {
	return audit.SubmitLineRead(db.LineReadRequest(l.bucket, line, options...), func(position int, body []byte) error {
		number, err := numberOfContent(line, body, l.size)
		if err != nil {
			return err
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if number >= len(l.attempts[line]) {
			return fmt.Errorf("%s: position %d holds object %d, which nobody has sent", line, position, number)
		}
		if said := l.attempts[line][number].position; said != 0 && said != position {
			return fmt.Errorf("%s: object %d came with position %d, but the reply to its write said %d", line, number, position, said)
		}
		return nil
	})
}

// Judge decides whether a line may hold these objects: every acknowledged one exactly once and at its position, every other
// one at most once, and nothing else. An object that was sent after the acknowledgement of another one must be behind it.
//
// params:
//   - line: The name of the line.
//   - objects: The objects in order.
//
// return:
//   - error: The first few problems, or nil.
func (l *LineLedger) Judge(line string, objects [][]byte) error {
	l.mu.Lock()
	attempts := slices.Clone(l.attempts[line])
	l.mu.Unlock()
	var problems []error
	report := func(format string, values ...any) {
		if len(problems) < maxExamples {
			problems = append(problems, fmt.Errorf("%s: %w", line, fmt.Errorf(format, values...)))
		}
	}
	found := map[int]int{}
	for i, content := range objects {
		position := i + 1
		number, err := numberOfContent(line, content, l.size)
		if err != nil {
			report("position %d: %w", position, err)
			continue
		}
		if number >= len(attempts) {
			report("position %d holds object %d, but only %d were sent", position, number, len(attempts))
			continue
		}
		if first, twice := found[number]; twice {
			report("object %d is at the positions %d and %d", number, first, position)
			continue
		}
		found[number] = position
		if said := attempts[number].position; said != 0 && said != position {
			report("object %d is at position %d, but the reply said %d", number, position, said)
		}
	}
	for number, write := range attempts {
		if _, there := found[number]; write.position != 0 && !there {
			report("object %d was acknowledged at position %d of %d and is lost", number, write.position, len(objects))
		}
	}
	return errors.Join(append(problems, orderOf(line, attempts))...)
}

// orderOf compares the times of the acknowledged writes with their positions.
func orderOf(line string, attempts []attempt) error {
	var bySending, byReply []attempt
	for _, write := range attempts {
		if write.position != 0 {
			bySending, byReply = append(bySending, write), append(byReply, write)
		}
	}
	slices.SortFunc(bySending, func(a, b attempt) int { return a.sent.Compare(b.sent) })
	slices.SortFunc(byReply, func(a, b attempt) int { return a.answered.Compare(b.answered) })
	highest, answered := 0, 0
	for _, write := range bySending {
		for ; answered < len(byReply) && byReply[answered].answered.Before(write.sent); answered++ {
			highest = max(highest, byReply[answered].position)
		}
		if write.position <= highest {
			return fmt.Errorf("%s: an object got position %d after another one had been acknowledged at %d", line, write.position, highest)
		}
	}
	return nil
}

// Verify reads every line from the storage itself and reports each that is wrong. Call it when all requests are answered.
//
// params:
//   - t: The running test.
//   - storage: The storage behind the server.
//
// return:
//   - int: How many writes were acknowledged.
func (l *LineLedger) Verify(t testing.TB, storage *harness.Storage) int {
	t.Helper()
	return l.verify(t, func(line string) ([][]byte, error) { return storage.Line(l.bucket, line) })
}

// VerifyThrough does the same through a server, page by page.
//
// params:
//   - t: The running test.
//   - db: The server to ask.
func (l *LineLedger) VerifyThrough(t testing.TB, db *harness.DB) {
	t.Helper()
	l.verify(t, func(line string) ([][]byte, error) {
		if l.acknowledged(line) == 0 {
			return nil, nil
		}
		return db.ReadLine(l.bucket, line), nil
	})
}

// verify judges every line as a function reads it.
func (l *LineLedger) verify(t testing.TB, read func(line string) ([][]byte, error)) int {
	t.Helper()
	l.mu.Lock()
	var lines []string
	for line := range l.attempts {
		lines = append(lines, line)
	}
	l.mu.Unlock()
	acknowledged, wrong := 0, 0
	for _, line := range lines {
		acknowledged += l.acknowledged(line)
		objects, err := read(line)
		if err == nil {
			err = l.Judge(line, objects)
		}
		if err == nil {
			continue
		}
		if wrong++; wrong <= maxExamples {
			t.Error(err)
		}
	}
	if wrong > maxExamples {
		t.Errorf("%d of %d lines are wrong", wrong, len(lines))
	}
	return acknowledged
}

// acknowledged returns how many writes of a line were answered with 200.
func (l *LineLedger) acknowledged(line string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := 0
	for _, write := range l.attempts[line] {
		if write.position != 0 {
			count++
		}
	}
	return count
}
