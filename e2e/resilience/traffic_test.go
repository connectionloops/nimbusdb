package resilience

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"

	"github.com/nats-io/nats.go"
)

// traffic is a group of clients that write objects, each waiting for its reply, until they are told to stop. Every
// round writes a new object, so that nothing hides its loss, replaces one of a few objects, so that a lost or late overwrite
// shows, and appends to a line that several clients share.
type traffic struct {
	// db is the client all of them use.
	db *harness.DB
	// bucket receives the objects.
	bucket string
	// ledger knows what the objects may hold in the end, and lines the same for the lines.
	ledger *load.Ledger
	lines  *load.LineLedger
	// stop ends the clients when it is closed.
	stop chan struct{}
	// clients waits for them.
	clients sync.WaitGroup

	// mu guards the fields below.
	mu sync.Mutex
	// acknowledged counts the writes that were answered with 200.
	acknowledged int
	// refused counts the other replies by status.
	refused map[int]int
	// noResponder counts requests that reached no server.
	noResponder int
	// unanswered counts requests that a server may have received but nobody answered.
	unanswered int
	// broken lists replies that violate the contract.
	broken []error
}

// startTraffic starts the clients. They pause briefly between requests: the point is constant traffic, not overload.
func startTraffic(db *harness.DB, bucket string) *traffic {
	// While something is broken, a write may reach the storage after its 503, however quick that was.
	l := &traffic{db: db, bucket: bucket, ledger: load.NewLedger(bucket, 200, 0), lines: load.NewLineLedger(bucket, 200), stop: make(chan struct{}), refused: map[int]int{}}
	for client := range 20 {
		l.clients.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-l.stop:
					return
				case <-time.After(2 * time.Millisecond):
					l.write(fmt.Sprintf("traffic/%d/new-%d", client, i))
					l.write(fmt.Sprintf("traffic/%d/again-%d", client, i%5))
					l.append(fmt.Sprintf("traffic/line-%d", client%4))
				}
			}
		})
	}
	return l
}

// write stores one object and books the outcome.
func (l *traffic) write(file string) {
	body, answered := l.ledger.Write(file)
	reply := l.db.Write(l.bucket, file, body)
	if reply.Err == nil {
		answered(reply.Status)
	}
	l.book(reply)
}

// append adds one object to a line and books the outcome.
func (l *traffic) append(line string) {
	body, acknowledged := l.lines.Write(line)
	reply := l.db.LineWrite(l.bucket, line, body)
	if reply.Err == nil && reply.Status == harness.OK {
		acknowledged(reply.Position())
	}
	l.book(reply)
}

// book counts one reply.
func (l *traffic) book(reply *harness.Reply) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case errors.Is(reply.Err, nats.ErrNoResponders):
		l.noResponder++
	case errors.Is(reply.Err, nats.ErrTimeout):
		l.unanswered++
	case reply.Err != nil:
		l.broken = append(l.broken, reply.Err)
	case reply.Status == harness.OK:
		l.acknowledged++
	default:
		l.refused[reply.Status]++
	}
}

// successes returns how many writes were acknowledged so far.
func (l *traffic) successes() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acknowledged
}

// waitForProgress waits until this many more writes have been acknowledged.
func (l *traffic) waitForProgress(t *testing.T, more int) {
	t.Helper()
	goal := l.successes() + more
	harness.Eventually(t, recovery, "the clients make progress", func() error {
		if now := l.successes(); now < goal {
			return fmt.Errorf("%d writes acknowledged, want %d", now, goal)
		}
		return nil
	})
}

// finish stops the clients and checks the promises that hold through every outage: no reply breaks the contract, the
// only refusal is 503, and the storage holds every acknowledged write or a later one.
func (l *traffic) finish(t *testing.T) {
	t.Helper()
	close(l.stop)
	l.clients.Wait()
	t.Logf("%d writes acknowledged, refused %v, no responder %d, unanswered %d",
		l.acknowledged, l.refused, l.noResponder, l.unanswered)
	if len(l.broken) > 0 {
		t.Errorf("%d broken replies, the first: %v", len(l.broken), l.broken[0])
	}
	for _, status := range slices.Sorted(maps.Keys(l.refused)) {
		if status != harness.Busy {
			t.Errorf("%d writes were refused with status %d, want only 503", l.refused[status], status)
		}
	}
	l.ledger.Verify(t, l.db.Storage)
	if l.lines.Verify(t, l.db.Storage) == 0 {
		t.Error("no line write was acknowledged, the test proves nothing about lines")
	}
	l.lines.VerifyThrough(t, l.db)
}
