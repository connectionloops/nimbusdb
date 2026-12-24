// Package consistency checks what clients may rely on when they work at the same time: reads see earlier writes, ordered
// writes stay ordered, create-only writes have one winner, and no request is processed twice.
package consistency

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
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
	lab := harness.NewLab(t)
	lab.StartServer(nil)
	readYourWrite(t, lab.StartServer(nil).Connect())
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
				db.Write(bucket, file, body).Succeeds()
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
// write before it, and the last write must be the one that stays.
func TestOrderedRequestsForOneObject(t *testing.T) {
	t.Parallel()
	const objects, rounds = 20, 60
	db := harness.NewLab(t).StartServer(roomyQueue).Connect()
	bucket := db.NewBucket()
	audit := load.NewAudit(t, db.Conn, 2*objects*rounds)
	content := func(object, round int) []byte { return fmt.Appendf(nil, "object %d round %d", object, round) }

	for round := range rounds {
		for object := range objects {
			file, shard := fmt.Sprintf("object-%d", object), harness.OnShard(object%db.Shards)
			want := content(object, round)
			mustSubmit(t, audit.Submit(db.WriteRequest(bucket, file, want, shard), acknowledged))
			mustSubmit(t, audit.Submit(db.ReadRequest(bucket, file, shard), func(status int, body []byte) error {
				if status != harness.OK || !bytes.Equal(body, want) {
					return fmt.Errorf("the read after write %q returned status %d, %s", want, status, harness.Preview(body))
				}
				return nil
			}))
		}
	}
	result := audit.Finish(60 * time.Second)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	for object := range objects {
		db.Read(bucket, fmt.Sprintf("object-%d", object)).Returns(content(object, rounds-1))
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
		writer.Write(bucket, "object", body).Succeeds()
		reader.Read(bucket, "object").Returns(body)
	}
}

// TestReadsNeverSeeHalfAWrite lets readers and writers fight over one object. Every read must return one complete write.
func TestReadsNeverSeeHalfAWrite(t *testing.T) {
	t.Parallel()
	first, second := twoInstances(t)
	bucket := first.NewBucket()
	const size = 200_000
	first.Write(bucket, "object", bytes.Repeat([]byte("a"), size)).Succeeds()

	var clients sync.WaitGroup
	for client := range 8 {
		db := []*harness.DB{first, second}[client%2]
		clients.Go(func() {
			for round := range 25 {
				letter := []byte{byte('a' + (client+round)%26)}
				if client < 4 {
					db.Write(bucket, "object", bytes.Repeat(letter, size)).Succeeds()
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
	db := harness.NewLab(t).StartServer(roomyQueue).Connect()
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
	lab := harness.NewLab(t)
	servers := []*harness.Server{lab.StartServer(roomyQueue), lab.StartServer(roomyQueue)}
	db := servers[0].Connect()
	bucket := db.Storage.NewVersionedBucket()

	audit := load.NewAudit(t, db.Conn, 500)
	for i := range writes {
		mustSubmit(t, audit.Submit(db.WriteRequest(bucket, fmt.Sprintf("f-%d", i), []byte("x")), acknowledged))
	}
	result := audit.Finish(60 * time.Second)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)

	written := harness.Labels{"operation": "write"}
	harness.Eventually(t, 3*time.Second, "both instances have counted their share", func() error {
		first := servers[0].HTTP.Metrics().Value("nimbusdb_requests_total", written)
		second := servers[1].HTTP.Metrics().Value("nimbusdb_requests_total", written)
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
	db := harness.NewLab(t).StartServer(roomyQueue).Connect()
	bucket := db.NewBucket()
	const objects = 100
	bodies := make([][]byte, objects)
	audit := load.NewAudit(t, db.Conn, 200)
	for i := range bodies {
		// Neighbouring sizes share a buffer class, which is where a wrongly reused buffer would show.
		bodies[i] = fmt.Appendf(nil, "object %d %s", i, strings.Repeat(fmt.Sprint(i%10), 1000+i))
		db.Write(bucket, fmt.Sprint(i), bodies[i]).Succeeds()
	}
	for range 5000 {
		i := rand.IntN(objects)
		mustSubmit(t, audit.Submit(db.ReadRequest(bucket, fmt.Sprint(i)), func(status int, body []byte) error {
			if status == harness.OK && !bytes.Equal(body, bodies[i]) {
				return fmt.Errorf("asked for object %d, got %s", i, harness.Preview(body))
			}
			return nil
		}))
	}
	result := audit.Finish(60 * time.Second)
	t.Log(result)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.OK)
}

// twoInstances starts two servers on one storage. Their subject prefixes differ, so a test decides who gets a request.
func twoInstances(t *testing.T) (first, second *harness.DB) {
	t.Helper()
	lab := harness.NewLab(t)
	first = lab.StartServer(harness.Env{"NATS_SUBJECT_PREFIX": "first"}).Connect()
	second = lab.StartServer(harness.Env{"NATS_SUBJECT_PREFIX": "second"}).Connect()
	return first, second
}

// acknowledged checks that a write succeeded.
func acknowledged(status int, body []byte) error {
	if status != harness.OK {
		return fmt.Errorf("a write failed with status %d, body %s", status, harness.Preview(body))
	}
	return harness.CheckWriteBody(body)
}

// mustSubmit ends the test when a request could not be sent.
func mustSubmit(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("send request: %v", err)
	}
}
