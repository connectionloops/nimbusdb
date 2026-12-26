// Package consistency checks what clients may rely on when they work at the same time: reads see earlier writes, ordered
// writes stay ordered, create-only writes have one winner, and no request is processed twice.
package consistency

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"

	"github.com/nats-io/nats.go"
)

// TestMain refuses to start without a stack and a server image.
func TestMain(m *testing.M) {
	harness.RunSuite(m, harness.SharedStackIsUp, harness.ServerImageExists)
}

// roomyQueue lets a test keep many requests for one object waiting without a 503.
var roomyQueue = harness.Env{"DB_WORKER_QUEUE_SIZE": "4096"}

// TestReadYourWrite lets many clients write and immediately read their own object, over any shard.
func TestReadYourWrite(t *testing.T) {
	t.Parallel()
	readYourWrite(t, harness.OpenShared(t))
}

// TestReadYourWriteAcrossInstances repeats it with two instances, where the read usually lands on another process.
func TestReadYourWriteAcrossInstances(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	both := sharing("read-your-write")
	lab.StartServer(both)
	readYourWrite(t, lab.StartServer(both).Connect())
}

// noPointCache is for servers that work on the same bucket. The point cache only knows the writes of its own server, so it
// has to be off. The manifest cache stays on, because lines must be right with several servers as well.
var noPointCache = harness.Env{"DB_POINT_CACHE_MB": "0"}

// sharing returns the settings of servers that also share their subjects, so that NATS spreads the requests over them.
func sharing(prefix string) harness.Env {
	return harness.Env{"DB_POINT_CACHE_MB": "0", "NATS_SUBJECT_PREFIX": prefix}
}

// readYourWrite runs the read-your-write check with 16 clients.
func readYourWrite(t *testing.T, db *harness.DB) {
	t.Helper()
	bucket := db.NewBucket()
	var clients sync.WaitGroup
	for client := range 16 {
		clients.Go(func() {
			file := fmt.Sprintf("client-%d", client)
			for round := range 50 {
				body := fmt.Appendf(nil, "client %d round %d", client, round)
				db.Write(bucket, file, body).IsAcknowledged()
				db.Read(bucket, file).Returns(body)
				if t.Failed() {
					return
				}
			}
		})
	}
	clients.Wait()
}

// TestOrderedRequestsForOneObject sends write, read, write, read... for the same objects without waiting for replies.
// One instance handles the requests of a shard subject in the order of arrival, so each read must return exactly the
// write before it, and the last write must be the one that stays. The writes and the reads use the two names of the
// object, with and without a leading slash.
func TestOrderedRequestsForOneObject(t *testing.T) {
	t.Parallel()
	const objects, rounds = 20, 60
	db := harness.CalmLab(t).StartServer(roomyQueue).Connect()
	bucket := db.NewBucket()
	audit := load.NewAudit(t, db.Conn, 2*objects*rounds)
	content := func(object, round int) []byte { return fmt.Appendf(nil, "object %d round %d", object, round) }

	for round := range rounds {
		for object := range objects {
			file := fmt.Sprintf("object-%d", object)
			want := content(object, round)
			audit.MustSubmit(t, db.WriteRequest(bucket, file, want), acknowledged)
			audit.MustSubmit(t, db.ReadRequest(bucket, "/"+file), func(status int, body []byte) error {
				if status != harness.OK || !bytes.Equal(body, want) {
					return fmt.Errorf("the read after write %q returned status %d, %s", want, status, harness.Preview(body))
				}
				return nil
			})
		}
	}
	result := audit.Finish(60 * time.Second)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	for object := range objects {
		db.Storage.Holds(bucket, harness.Point(fmt.Sprintf("object-%d", object)), content(object, rounds-1))
	}
}

// TestOneObjectIsNeverProcessedTwiceAtOnce lets the storage hang and asks for one object many times, by both of its names
// and with every kind of request. Only one of them may be in progress, although 64 workers are free. Other objects on the
// same shard go on meanwhile. So it is the object that has to wait, not the shard: a server that simply handles the
// messages of a shard one by one, or all at once, does not pass.
func TestOneObjectIsNeverProcessedTwiceAtOnce(t *testing.T) {
	t.Parallel()
	const requests = 15
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(nil).Connect()
	bucket := db.NewBucket()
	// The first request for a bucket can need another one to the storage, for writes and for reads. After this only objects are
	// asked for.
	db.Write(bucket, "warm-up", nil).IsAcknowledged()
	db.Read(bucket, "warm-up").Returns(nil)
	gate.Close()

	audit := load.NewAudit(t, db.Conn, 2*requests)
	for i := range requests {
		request := []*nats.Msg{
			db.ReadRequest(bucket, "one"),
			db.ReadRequest(bucket, "/one"),
			db.WriteRequest(bucket, "one", []byte("x")),
			db.WriteRequest(bucket, "/one", []byte("x"), harness.CreateOnly()),
			db.LineWriteRequest(bucket, "one", []byte("x")),
		}[i%5]
		audit.MustSubmit(t, request, nil)
	}
	// Waiting for the sum first means that no request is still on its way when the split is judged.
	split := func(metrics harness.Metrics) (running, waiting float64) {
		return metrics.Value(harness.InFlightRequests, nil), metrics.Value(harness.QueuedRequests, nil)
	}
	metrics := db.HTTP.WaitForMetrics("the server has all requests", func(metrics harness.Metrics) error {
		if running, waiting := split(metrics); running+waiting != requests || running == 0 {
			return fmt.Errorf("%v in progress and %v waiting, want %d together", running, waiting, requests)
		}
		return nil
	})
	if running, waiting := split(metrics); running != 1 || gate.Waiting() > 1 {
		t.Errorf("%v requests for one object are in progress (%d at the storage) and %v wait, want 1 in progress",
			running, gate.Waiting(), waiting)
	}
	// One of these other objects certainly has a worker of its own.
	for i := range requests {
		audit.MustSubmit(t, db.ReadRequest(bucket, db.FileOn(harness.ShardOf("one", db.Shards), fmt.Sprintf("other-%d", i))), nil)
	}
	harness.Eventually(t, 10*time.Second, "other objects of the shard are processed meanwhile", func() error {
		if waiting := gate.Waiting(); waiting < 2 {
			return fmt.Errorf("%d requests are at the storage", waiting)
		}
		return nil
	})
	if arrived := len(gate.Requests(bucket, "one/*")); arrived != 1 {
		t.Errorf("%d requests for one object are at the storage at the same time, want 1", arrived)
	}
	gate.Open()
	audit.Finish(20 * time.Second).EveryRequestAnsweredOnce(t)
}

// TestNoWriteIsAcknowledgedBeforeItIsStored holds writes back on their way to the storage. Meanwhile nobody may hear that
// they succeeded.
func TestNoWriteIsAcknowledgedBeforeItIsStored(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "1m"}).Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "exists", []byte("old")).IsAcknowledged()

	for file, options := range map[string][]harness.Option{
		"new": nil, "exists": nil, "created": {harness.CreateOnly()},
	} {
		gate.Close()
		audit := load.NewAudit(t, db.Conn, 1)
		audit.MustSubmit(t, db.WriteRequest(bucket, file, []byte("x"), options...), acknowledged)
		harness.Eventually(t, 10*time.Second, "the write is on its way to the storage", func() error {
			if gate.Waiting() == 0 {
				return errors.New("nothing arrived")
			}
			return nil
		})
		// This reply takes the same way back, so an earlier one would be here by now.
		db.ShardCount()
		if audit.Open() == 0 {
			t.Errorf("the write of %q was answered before the storage had it", file)
		}
		gate.Open()
		audit.Finish(10 * time.Second).EveryRequestAnsweredOnce(t)
		db.Storage.Holds(bucket, harness.Point(file), []byte("x"))
	}
}

// TestLastWriteWinsAcrossInstances writes one object again and again, each time after the previous reply, through two
// instances. The last acknowledged write must be the stored one, everywhere.
func TestLastWriteWinsAcrossInstances(t *testing.T) {
	t.Parallel()
	first, second := twoInstances(t)
	bucket := first.NewBucket()
	for round := range 100 {
		body := fmt.Appendf(nil, "round %d", round)
		writer, reader := first, second
		if round%2 == 1 {
			writer, reader = second, first
		}
		writer.Write(bucket, "object", body).IsAcknowledged()
		first.Storage.Holds(bucket, harness.Point("object"), body)
		reader.Read(bucket, "object").Returns(body)
	}
}

// TestAcknowledgedWritesAreNeverUndone lets every fifth write get lost on the way: the connection breaks, or something answers
// that is no storage. The write itself arrives later, often after the next one. Clients wait for each reply. A write that ended
// with 503 or 500 may show up whenever it likes, but an acknowledged one must never give way to an older acknowledged one,
// neither in a read nor in the storage. That needs a server that sends every write exactly once: if it tried again and said
// 200, the first try could still replace what the client wrote afterwards.
func TestAcknowledgedWritesAreNeverUndone(t *testing.T) {
	t.Parallel()
	const clients, objects, rounds = 16, 10, 15
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(nil).Connect()
	bucket := db.NewBucket()
	var writes, broken, strange atomic.Int32
	var late sync.WaitGroup
	gate.Treat("PUT", bucket, "*", harness.Always, func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		respond := harness.Answer(http.StatusTeapot, "E2EStrange")
		switch writes.Add(1) % 10 {
		case 0:
			strange.Add(1)
		case 5:
			broken.Add(1)
			respond = func(answer http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
				harness.DropConnection(t, answer)
			}
		default:
			forward(answer, request)
			return
		}
		late.Add(1)
		harness.Stray(rand.N(30*time.Millisecond), late.Done, respond)(answer, request, forward)
	})

	// Without a time limit in the ledger, even a quick failure can be followed by a late write.
	ledger := load.NewLedger(bucket, 200, 0)
	var sent, busy, failed atomic.Int32
	var running sync.WaitGroup
	for client := range clients {
		running.Go(func() {
			for object := range objects {
				// Each object starts anew with one that the server may cache.
				file := fmt.Sprintf("client-%d-object-%d", client, object)
				for range rounds {
					body, answered := ledger.Write(file)
					sent.Add(1)
					reply := db.Write(bucket, file, body)
					answered(reply.Status)
					switch reply.Status {
					case harness.OK:
					case harness.Busy:
						busy.Add(1)
					case harness.InternalError:
						failed.Add(1)
					default:
						t.Errorf("a write got status %d, want 200, 500 or 503", reply.Status)
						return
					}
					for range 2 {
						check := ledger.Read(file)
						seen := db.Read(bucket, file)
						if err := check(seen.Status, seen.Body); err != nil {
							t.Error(err)
							return
						}
					}
				}
			}
		})
	}
	running.Wait()
	late.Wait()
	if t.Failed() {
		return
	}
	ledger.Verify(t, db.Storage)
	if arrived := writes.Load(); arrived != sent.Load() {
		t.Errorf("%d writes of the clients became %d at the storage", sent.Load(), arrived)
	}
	if busy.Load() != broken.Load() || failed.Load() != strange.Load() {
		t.Errorf("%d connections broke, but %d writes ended with 503; %d answers were strange, but %d writes ended with 500",
			broken.Load(), busy.Load(), strange.Load(), failed.Load())
	}
	t.Logf("%d writes, %d of them late", sent.Load(), broken.Load()+strange.Load())
}

// TestReadsNeverSeeHalfAWrite lets readers and writers fight over one object. Every read must return one complete write.
func TestReadsNeverSeeHalfAWrite(t *testing.T) {
	t.Parallel()
	first, second := twoInstances(t)
	bucket := first.NewBucket()
	const size = 200_000
	first.Write(bucket, "object", bytes.Repeat([]byte("a"), size)).IsAcknowledged()

	var clients sync.WaitGroup
	for client := range 8 {
		db := []*harness.DB{first, second}[client%2]
		clients.Go(func() {
			for round := range 25 {
				letter := []byte{byte('a' + (client+round)%26)}
				if client < 4 {
					db.Write(bucket, "object", bytes.Repeat(letter, size)).IsAcknowledged()
					continue
				}
				reply := db.Read(bucket, "object")
				if len(reply.Body) == 0 {
					t.Errorf("status %d, error %v and no data", reply.Status, reply.Err)
					return
				}
				reply.Returns(bytes.Repeat(reply.Body[:1], size))
			}
		})
	}
	clients.Wait()
}

// TestCreateOnlyRaceInOneInstance races 16 create-only writes for each object through all shards of one instance.
func TestCreateOnlyRaceInOneInstance(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(roomyQueue).Connect()
	raceCreates(t, db.NewBucket(), db)
}

// TestCreateOnlyRaceAcrossInstances races them through two processes that share nothing but the storage. Each instance
// has its own subject prefix, so every race certainly involves both.
func TestCreateOnlyRaceAcrossInstances(t *testing.T) {
	t.Parallel()
	first, second := twoInstances(t)
	raceCreates(t, first.NewBucket(), first, second)
}

// raceCreates lets 16 writers start at the same moment, 40 times, and expects one winner whose data stays.
func raceCreates(t *testing.T, bucket string, instances ...*harness.DB) {
	t.Helper()
	const writers = 16
	for round := range 40 {
		file := fmt.Sprintf("race-%d", round)
		bodies := make([][]byte, writers)
		replies := make([]*harness.Reply, writers)
		start := make(chan struct{})
		var racers sync.WaitGroup
		for writer := range writers {
			bodies[writer] = fmt.Appendf(nil, "round %d writer %d", round, writer)
			racers.Go(func() {
				<-start
				replies[writer] = instances[writer%len(instances)].Write(bucket, file, bodies[writer], harness.CreateOnly())
			})
		}
		close(start)
		racers.Wait()

		var winners []int
		for writer, reply := range replies {
			if reply.Err == nil && reply.Status == harness.OK {
				winners = append(winners, writer)
				continue
			}
			reply.FailsWith(harness.Conflict)
		}
		if len(winners) != 1 {
			t.Fatalf("round %d has the winners %v, want exactly one", round, winners)
		}
		for _, db := range instances {
			db.Read(bucket, file).Returns(bodies[winners[0]])
		}
	}
}

// TestNothingIsProcessedTwice sends writes to two instances that share their subjects and counts, in three independent
// ways, that each was handled by exactly one of them: one reply each, one count in the metrics each, and one version in
// the versioned bucket each.
func TestNothingIsProcessedTwice(t *testing.T) {
	t.Parallel()
	const writes = 2000
	lab := harness.CalmLab(t)
	both := sharing("not-twice")
	both["DB_WORKER_QUEUE_SIZE"] = "4096"
	servers := []*harness.Server{lab.StartServer(both), lab.StartServer(both)}
	db := servers[0].Connect()
	bucket := db.Storage.NewVersionedBucket()

	audit := load.NewAudit(t, db.Conn, 500)
	ledger := load.NewLedger(bucket, 200, time.Minute)
	for i := range writes {
		if err := ledger.SubmitWrite(audit, db, fmt.Sprintf("f-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	result := audit.Finish(60 * time.Second)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK)
	ledger.Verify(t, db.Storage)

	written := harness.Labels{"operation": "write"}
	servers[0].HTTP.WaitForMetrics("both instances have counted their share", func(metrics harness.Metrics) error {
		others, err := servers[1].HTTP.Scrape()
		if err != nil {
			return err
		}
		first, second := metrics.Value(harness.RequestsTotal, written), others.Value(harness.RequestsTotal, written)
		if first+second != writes || first == 0 || second == 0 {
			return fmt.Errorf("they counted %v and %v, want a sum of %d with both taking part", first, second, writes)
		}
		return nil
	})
	versions := db.Storage.Versions(bucket)
	if len(versions) != writes {
		t.Errorf("the bucket has %d objects, want %d", len(versions), writes)
	}
	for file, count := range versions {
		if count != 1 {
			t.Errorf("%s was written %d times", file, count)
		}
	}
}

// TestRepliesNeverGetMixedUp reads many objects at once in random order and checks that each reply has the data of the
// object that was asked for.
func TestRepliesNeverGetMixedUp(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(roomyQueue).Connect()
	bucket := db.NewBucket()
	const objects = 100
	bodies := make([][]byte, objects)
	audit := load.NewAudit(t, db.Conn, 200)
	for i := range bodies {
		// Neighbouring sizes share a buffer class, which is where a wrongly reused buffer would show.
		bodies[i] = fmt.Appendf(nil, "object %d %s", i, strings.Repeat(fmt.Sprint(i%10), 1000+i))
		db.Write(bucket, fmt.Sprint(i), bodies[i]).IsAcknowledged()
	}
	for range 5000 {
		i := rand.IntN(objects)
		audit.MustSubmit(t, db.ReadRequest(bucket, fmt.Sprint(i)), func(status int, body []byte) error {
			if status == harness.OK && !bytes.Equal(body, bodies[i]) {
				return fmt.Errorf("asked for object %d, got %s", i, harness.Preview(body))
			}
			return nil
		})
	}
	result := audit.Finish(60 * time.Second)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK)
}

// twoInstances starts two servers on one storage. Their subject prefixes differ, so a test decides who gets a request.
func twoInstances(t *testing.T) (first, second *harness.DB) {
	t.Helper()
	lab := harness.CalmLab(t)
	return lab.StartServer(noPointCache).Connect(), lab.StartServer(noPointCache).Connect()
}

// acknowledged checks that a write succeeded.
func acknowledged(status int, body []byte) error {
	if status != harness.OK {
		return fmt.Errorf("a write failed with status %d, body %s", status, harness.Preview(body))
	}
	return harness.CheckWriteBody(body)
}
