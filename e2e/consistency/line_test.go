package consistency

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// roomyLines leaves room for all line requests of appendTogether. It has up to 19 line reads open at one server, and by
// default 8 run, 8 wait and the next one gets a 503. With 32 readers there is one for each.
var roomyLines = harness.Env{"DB_WORKER_QUEUE_SIZE": "4096", "DB_LINE_READERS": "32"}

// TestLineWritersOfOneServer lets many clients append to a few lines at once.
func TestLineWritersOfOneServer(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(roomyLines).Connect()
	appendTogether(t, db.NewBucket(), 3, db)
}

// TestLineWritersOfTwoServers does the same through two servers, both of which remember the end of the line. They collide
// all the time, and only the storage decides who gets a position.
func TestLineWritersOfTwoServers(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	first, second := lab.StartServer(roomyLines).Connect(), lab.StartServer(roomyLines).Connect()
	appendTogether(t, first.NewBucket(), 2, first, second)
}

// appendTogether lets 16 clients append 40 objects each, while readers follow the lines. The ledger knows what every line
// must hold in the end.
func appendTogether(t *testing.T, bucket string, lines int, servers ...*harness.DB) {
	t.Helper()
	const clients, rounds = 16, 40
	ledger := load.NewLineLedger(bucket, 200)
	name := func(number int) string { return fmt.Sprintf("line-%d", number%lines) }
	for line := range lines {
		body, acknowledged := ledger.Write(name(line))
		acknowledged(servers[0].LineWrite(bucket, name(line), body).Position())
	}
	done := make(chan struct{})
	var readers, writers sync.WaitGroup
	for _, db := range servers {
		for line := range lines {
			readers.Go(func() { followLine(t, db, bucket, name(line), done) })
		}
	}
	for client := range clients {
		db := servers[client%len(servers)]
		writers.Go(func() {
			for range rounds {
				body, acknowledged := ledger.Write(name(client / len(servers)))
				position := db.LineWrite(bucket, name(client/len(servers)), body).Position()
				if position == 0 {
					return
				}
				acknowledged(position)
				// Whoever has an answer must find the object, through any server.
				reader := servers[(client+1)%len(servers)]
				if page := reader.LineRead(bucket, name(client/len(servers)), harness.From(position), harness.Limit(1)); len(page.Objects) != 1 || !bytes.Equal(page.Objects[0], body) {
					t.Errorf("position %d does not hold what was just acknowledged there: %s", position, page.Outcome())
				}
			}
		})
	}
	writers.Wait()
	close(done)
	readers.Wait()
	if acknowledged := ledger.Verify(t, servers[0].Storage); acknowledged != clients*rounds+lines {
		t.Errorf("%d writes were acknowledged, want all %d", acknowledged, clients*rounds+lines)
	}
	for _, db := range servers {
		ledger.VerifyThrough(t, db)
	}
}

// followLine reads a line from the start to the end again and again while others append to it. What was there once must
// stay the same, and the line must never become shorter.
func followLine(t *testing.T, db *harness.DB, bucket, line string, done <-chan struct{}) {
	var seen [][]byte
	for {
		select {
		case <-done:
			return
		default:
		}
		page := db.LineRead(bucket, line)
		page.EndsWith(page.Next, page.End)
		if t.Failed() {
			return
		}
		if len(page.Objects) < len(seen) {
			t.Errorf("%s had %d objects and now has %d", line, len(seen), len(page.Objects))
			return
		}
		for i := range seen {
			if !bytes.Equal(seen[i], page.Objects[i]) {
				t.Errorf("%s: the object at position %d has changed", line, i+1)
				return
			}
		}
		seen = page.Objects
	}
}

// TestOrderedLineWrites sends line writes and reads in turn without waiting for the replies. The positions must follow the
// order of sending, and each read must see exactly the objects that were sent before it, no later one missing.
func TestOrderedLineWrites(t *testing.T) {
	t.Parallel()
	const objects, lines = 200, 3
	db := harness.CalmLab(t).StartServer(harness.Env{"DB_WORKER_QUEUE_SIZE": "4096", "DB_LINE_READERS": "256"}).Connect()
	bucket := db.NewBucket()
	audit := load.NewAudit(t, db.Conn, objects*lines)
	var pages []*harness.PageStream
	var least []int
	line := harness.NumberedObjects(1, objects)
	name := func(number int) string { return []string{"line-%d", "/line-%d"}[number%2] }
	for i, body := range line {
		for number := range lines {
			audit.MustSubmit(t, db.LineWriteRequest(bucket, fmt.Sprintf(name(i), number), body), func(status int, reply []byte) error {
				if status != harness.OK {
					return fmt.Errorf("a line write failed with %d", status)
				}
				position, err := harness.ParseLineWriteBody(reply)
				if err == nil && position != i+1 {
					err = fmt.Errorf("object %d got position %d", i+1, position)
				}
				return err
			})
			if i%5 == 4 {
				from := harness.From(i - 3)
				pages = append(pages, db.OpenLineRead(db.LineReadRequest(bucket, fmt.Sprintf(name(i+1), number), from)))
				least = append(least, i+1)
			}
		}
	}
	result := audit.Finish(60 * time.Second)
	result.EveryRequestAnsweredOnce(t)
	for i, stream := range pages {
		page := stream.Finish()
		if page.Status != harness.OK || page.Err != nil || page.Next <= least[i] {
			t.Errorf("a read after write %d goes on at %d, so it missed writes before it: %s", least[i], page.Next, page.Outcome())
			continue
		}
		page.Holds(line[least[i]-5 : page.Next-1]...)
	}
	for number := range lines {
		db.Storage.HoldsLine(bucket, fmt.Sprintf("line-%d", number), line...)
	}
}

// TestLineWritesOfOneLineNeverOverlap lets the storage hang and appends to one line many times. Only one write may be on its
// way, or two would aim at the same position. Reads and writes of the point under the same key wait behind it as well.
func TestLineWritesOfOneLineNeverOverlap(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "1m"}).Connect()
	bucket := db.NewBucket()
	db.LineWrite(bucket, "line", []byte("first")).IsStoredAt(1)
	gate.Forget()
	gate.Close()
	audit := load.NewAudit(t, db.Conn, 20)
	for range 10 {
		audit.MustSubmit(t, db.LineWriteRequest(bucket, "line", []byte("x")), nil)
	}
	for i := range 10 {
		audit.MustSubmit(t, db.LineWriteRequest(bucket, fmt.Sprintf("other-%d", i), []byte("x")), nil)
	}
	harness.Eventually(t, 10*time.Second, "other lines are processed meanwhile", func() error {
		if waiting := gate.Waiting(); waiting < 2 {
			return fmt.Errorf("%d requests are at the storage", waiting)
		}
		return nil
	})
	if requests := gate.Requests(bucket, "line/*"); len(requests) != 1 {
		t.Errorf("%v are at the storage at the same time for one line, want one PUT", requests)
	}
	gate.Open()
	audit.Finish(20 * time.Second).EveryRequestAnsweredOnce(t)
	db.LineRead(bucket, "line").EndsWith(12, true)
}

// TestNoLineWriteIsAcknowledgedBeforeItIsStored holds an object back on its way to the storage.
func TestNoLineWriteIsAcknowledgedBeforeItIsStored(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "1m"}).Connect()
	bucket := db.NewBucket()
	db.LineWrite(bucket, "line", []byte("1")).IsStoredAt(1)
	gate.Close()
	audit := load.NewAudit(t, db.Conn, 1)
	audit.MustSubmit(t, db.LineWriteRequest(bucket, "line", []byte("2")), nil)
	harness.Eventually(t, 10*time.Second, "the write is on its way to the storage", func() error {
		if gate.Waiting() == 0 {
			return errors.New("nothing arrived")
		}
		return nil
	})
	db.ShardCount()
	if audit.Open() == 0 {
		t.Error("the line write was answered before the storage had the object")
	}
	gate.Open()
	audit.Finish(10 * time.Second).EveryRequestAnsweredOnce(t)
	db.Storage.HoldsLine(bucket, "line", []byte("1"), []byte("2"))
}

// TestCachedReadYourWrite lets each client replace and read its own point again and again, several times per write, so that
// most reads come from the cache. None may return an older object. Refused create-only writes in between change nothing.
func TestCachedReadYourWrite(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(harness.Env{"DB_POINT_CACHE_MB": "1"}).Connect()
	bucket := db.NewBucket()
	var clients sync.WaitGroup
	for client := range 16 {
		clients.Go(func() {
			file := fmt.Sprintf("client-%d", client)
			for round := range 60 {
				// Together the objects are larger than the cache, so entries come and go.
				body := bytes.Repeat(fmt.Appendf(nil, "client %d round %d|", client, round), 5000)
				db.Write(bucket, file, body).IsAcknowledged()
				db.Read(bucket, file).Returns(body)
				db.Write(bucket, file, []byte("x"), harness.CreateOnly()).FailsWith(harness.Conflict)
				db.Read(bucket, file).Returns(body)
				db.Read(bucket, "/"+file).Returns(body)
				if t.Failed() {
					return
				}
			}
		})
	}
	clients.Wait()
}
