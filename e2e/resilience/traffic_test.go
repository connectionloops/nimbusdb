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

	"github.com/nats-io/nats.go"
)

// traffic is a group of clients that write new objects, one after the other, until they are told to stop.
type traffic struct {
	// db is the client all of them use.
	db *harness.DB
	// bucket receives the objects.
	bucket string
	// stop ends the clients when it is closed.
	stop chan struct{}
	// clients waits for them.
	clients sync.WaitGroup

	// mu guards the fields below.
	mu sync.Mutex
	// acknowledged lists the objects whose write was answered with 200.
	acknowledged []string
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
	load := &traffic{db: db, bucket: bucket, stop: make(chan struct{}), refused: map[int]int{}}
	for client := range 20 {
		load.clients.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-load.stop:
					return
				case <-time.After(2 * time.Millisecond):
					load.write(fmt.Sprintf("traffic/%d/%d", client, i))
				}
			}
		})
	}
	return load
}

// write stores one object whose content is its own name and books the outcome.
func (l *traffic) write(file string) {
	reply := l.db.Write(l.bucket, file, []byte(file))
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
		l.acknowledged = append(l.acknowledged, file)
	default:
		l.refused[reply.Status]++
	}
}

// successes returns how many writes were acknowledged so far.
func (l *traffic) successes() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.acknowledged)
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
// only refusal is 503, and every acknowledged write is still there, in the storage and through NimbusDb.
func (l *traffic) finish(t *testing.T) {
	t.Helper()
	close(l.stop)
	l.clients.Wait()
	t.Logf("%d writes acknowledged, refused %v, no responder %d, unanswered %d",
		len(l.acknowledged), l.refused, l.noResponder, l.unanswered)
	if len(l.broken) > 0 {
		t.Errorf("%d broken replies, the first: %v", len(l.broken), l.broken[0])
	}
	for _, status := range slices.Sorted(maps.Keys(l.refused)) {
		if status != harness.Busy {
			t.Errorf("%d writes were refused with status %d, want only 503", l.refused[status], status)
		}
	}
	for _, file := range l.acknowledged {
		if content, err := l.db.Storage.Get(l.bucket, file); err != nil || string(content) != file {
			t.Fatalf("the acknowledged write of %s is lost: the storage has %s, error %v", file, harness.Preview(content), err)
		}
	}
	for _, file := range l.acknowledged[max(0, len(l.acknowledged)-100):] {
		l.db.Read(l.bucket, file).Returns([]byte(file))
	}
}
