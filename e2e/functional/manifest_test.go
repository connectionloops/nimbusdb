package functional

import (
	"fmt"
	"math/bits"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// noManifestCache makes a server look for the end of a line at every request, as it has to after a restart.
var noManifestCache = harness.Env{"DB_MANIFEST_CACHE_MB": "0"}

// TestManifestIsWrittenEvery64Objects follows a line over the points where its manifest changes. Each time it is replaced
// only if nobody else has changed it.
func TestManifestIsWrittenEvery64Objects(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 130)
	for i, body := range line {
		position := i + 1
		db.LineWrite(bucket, "line", body).IsStoredAt(position)
		switch position {
		case 63:
			db.Storage.ManifestRecords(bucket, "line", 0)
		case 64, 65, 127, 128, 129:
			db.Storage.ManifestRecords(bucket, "line", position/64*64)
		}
	}
	db.LineRead(bucket, "line").Holds(line...).EndsWith(131, true)

	var writes []harness.StorageRequest
	for _, request := range gate.Requests(bucket, harness.Manifest("line")) {
		if request.Method == "PUT" {
			writes = append(writes, request)
		}
	}
	if len(writes) != 2 || writes[0].IfNoneMatch != "*" || writes[1].IfMatch == "" {
		t.Errorf("the manifest was written with %+v, want one write that creates it and one that replaces a certain version", writes)
	}
}

// TestManifestIsWrittenAfterTheReply holds the manifest back. The client must not wait for it.
func TestManifestIsWrittenAfterTheReply(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, harness.Env{"DB_REQUEST_TIMEOUT": "1m"})
	bucket := db.NewBucket()
	db.Storage.PutLine(bucket, "line", 1, harness.NumberedObjects(1, 63)...)
	release := make(chan struct{})
	gate.Treat("PUT", bucket, harness.Manifest("line"), harness.Always, harness.Hold(release))
	db.LineWrite(bucket, "line", []byte("64")).IsStoredAt(64).Within(atOnce)
	db.Storage.IsMissing(bucket, harness.Manifest("line"))
	close(release)
	db.Storage.ManifestRecords(bucket, "line", 64)
	db.LineWrite(bucket, "line", []byte("65")).IsStoredAt(65)
}

// TestFindingTheEndOfALine starts with nothing but the files, as after a restart, for lines of every interesting length, with
// and without the manifest. The end must be right, and a dozen requests or so must be enough to find it.
func TestFindingTheEndOfALine(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, noManifestCache)
	bucket := db.NewBucket()
	for _, length := range []int{1, 2, 3, 4, 7, 8, 31, 63, 64, 65, 127, 128, 129, 200, 3000} {
		for _, recorded := range slices.Compact([]int{0, length / 64 * 64}) {
			title := fmt.Sprintf("%d files, manifest %d", length, recorded)
			line := harness.NumberedObjects(1, length)
			db.Storage.PutLine(bucket, title, 1, line...)
			if recorded > 0 {
				db.Storage.Put(bucket, harness.Manifest(title), harness.ManifestContent(recorded))
			}
			// Growing steps until a file is missing, then halves. Next to that the manifest, the file it names and the PUT.
			enough := 2*bits.Len(uint(length-recorded)) + 4

			db.LineRead(bucket, title, harness.From(length)).Holds(line[length-1]).EndsWith(length+1, true)
			// The page itself needs the last file and a look behind it.
			if requests := gate.Requests(bucket, title+"/*"); len(requests) > enough+2 {
				t.Errorf("%s: a read needed %d storage requests, want at most %d", title, len(requests), enough+2)
			}
			gate.Forget()
			db.LineWrite(bucket, title, []byte("next")).IsStoredAt(length + 1)
			if requests := gate.Requests(bucket, title+"/*"); len(requests) > enough {
				t.Errorf("%s: a write needed %d storage requests, want at most %d: %v", title, len(requests), enough, requests)
			}
			// Whoever knows the end hits it. Trying one number after the other would be a search with the object in the bag.
			if puts := gate.Arrived("PUT", bucket, title+"/00*"); puts != 1 {
				t.Errorf("%s: a write sent the object %d times, want once", title, puts)
			}
			gate.Forget()
		}
	}
	// The length of every line grows now, so the end lies at every distance from the powers of two.
	for length := range 40 {
		db.LineWrite(bucket, "growing", []byte("x")).IsStoredAt(length + 1)
	}
}

// TestRestartGoesOnWithTheLine restarts the server between writes. Nothing is flushed at the end, and nothing is missing.
func TestRestartGoesOnWithTheLine(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	server := lab.StartServer(harness.Env{"NATS_SUBJECT_PREFIX": "line-restart"})
	db := server.Connect()
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 70)
	write := func(from, to int) {
		for position := from; position <= to; position++ {
			db.LineWrite(bucket, "line", line[position-1]).IsStoredAt(position)
		}
	}
	write(1, 5)
	for _, length := range []int{5, 64, 66} {
		server.Terminate()
		if code := server.ExitCode(30 * time.Second); code != 0 {
			t.Errorf("exit code %d, want 0", code)
		}
		db.Storage.HoldsLine(bucket, "line", line[:length]...)
		server.Start()
		server.WaitUntilReady()
		db.LineRead(bucket, "line").Holds(line[:length]...).EndsWith(length+1, true)
		write(length+1, map[int]int{5: 64, 64: 66, 66: 70}[length])
	}
	db.LineRead(bucket, "line").Holds(line...).EndsWith(71, true)
}

// TestTheManifestIsOnlyAHint spoils the manifest in every way that a crash, an old server or a person can. The files decide,
// and the next write at a multiple of 64 puts it right.
func TestTheManifestIsOnlyAHint(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, noManifestCache)
	bucket := db.NewBucket()
	const length = 190
	line := harness.NumberedObjects(1, length)
	for title, content := range map[string]string{
		"right":            `{"format":1,"last":128}`,
		"too low":          `{"format":1,"last":64}`,
		"no multiple":      `{"format":1,"last":77}`,
		"a little high":    `{"format":1,"last":192}`,
		"much too high":    `{"format":1,"last":100000}`,
		"above ten digits": `{"format":1,"last":12345678901}`,
		"zero":             `{"format":1,"last":0}`,
		"other spelling":   "{ \"last\" : 128,\n\"format\" : 1 }\n",
		"empty":            ``,
		"cut off":          `{"format":1,"la`,
		"no JSON":          "\x00\xff",
	} {
		t.Run(title, func(t *testing.T) {
			db := db.For(t)
			db.Storage.PutLine(bucket, title, 1, line...)
			db.Storage.Put(bucket, harness.Manifest(title), []byte(content))
			db.LineRead(bucket, title, harness.From(length-1)).Holds(line[length-2:]...).EndsWith(length+1, true)
			db.LineWrite(bucket, title, []byte("191")).IsStoredAt(191)
			db.LineWrite(bucket, title, []byte("192")).IsStoredAt(192)
			db.Storage.ManifestRecords(bucket, title, 192)
			db.LineWrite(bucket, title, []byte("193")).IsStoredAt(193)
			for _, request := range gate.Requests(bucket, harness.Manifest(title)) {
				if request.Method == "PUT" && request.IfMatch == "" {
					t.Errorf("the manifest was replaced without a condition: %+v", request)
				}
			}
		})
	}
	t.Run("deleted", func(t *testing.T) {
		db := db.For(t)
		db.Storage.PutLine(bucket, "deleted", 1, line...)
		db.LineRead(bucket, "deleted").Holds(line...).EndsWith(length+1, true)
		db.LineWrite(bucket, "deleted", []byte("191")).IsStoredAt(191)
	})
	t.Run("deleted while the server knows it", func(t *testing.T) {
		db := harness.CalmLab(t).StartServer(nil).Connect()
		bucket := db.NewBucket()
		db.Storage.PutLine(bucket, "line", 1, line[:63]...)
		db.LineWrite(bucket, "line", line[63]).IsStoredAt(64)
		db.Storage.ManifestRecords(bucket, "line", 64)
		db.Storage.Remove(bucket, harness.Manifest("line"))
		for position := 65; position <= length; position++ {
			db.LineWrite(bucket, "line", line[position-1]).IsStoredAt(position)
		}
		db.LineRead(bucket, "line").Holds(line...).EndsWith(length+1, true)
	})
}

// TestManifestOfAnotherFormat covers a line that a newer server has written. This one does not know the rules of that line,
// so it must not touch it. The point under the same key has nothing to do with it.
func TestManifestOfAnotherFormat(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 63)
	for title, content := range map[string]string{
		"newer": `{"format":2,"last":63}`, "more fields": `{"format":2,"parts":[1,2]}`, "zero": `{"format":0,"last":63}`,
	} {
		db.Storage.PutLine(bucket, title, 1, line...)
		db.Storage.Put(bucket, harness.Manifest(title), []byte(content))
		for range 2 {
			db.LineWrite(bucket, title, []byte("x")).FailsWith(harness.InternalError)
			db.LineRead(bucket, title).Holds().FailsWith(harness.InternalError, 0)
		}
		db.Storage.Holds(bucket, harness.Manifest(title), []byte(content))
		db.Storage.IsMissing(bucket, harness.LineFile(title, 64))
		db.Write(bucket, title, []byte("point")).IsAcknowledged()
		db.Read(bucket, title).Returns([]byte("point"))
	}

	// The other server comes while this one works on the line.
	db.Storage.PutLine(bucket, "later", 1, line[:62]...)
	db.LineWrite(bucket, "later", line[62]).IsStoredAt(63)
	db.Storage.Put(bucket, harness.Manifest("later"), []byte(`{"format":2,"last":63}`))
	db.LineWrite(bucket, "later", []byte("64")).IsStoredAt(64)
	db.LineWrite(bucket, "later", []byte("65"))
	db.Storage.Holds(bucket, harness.Manifest("later"), []byte(`{"format":2,"last":63}`))
}

// TestFailedManifestWritesDoNoHarm lets every write of a manifest fail. Clients must not notice.
func TestFailedManifestWritesDoNoHarm(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 200)
	for title, handle := range map[string]harness.Intercept{
		"error": harness.Answer(http.StatusInternalServerError, "InternalError"), "denied": harness.Answer(http.StatusForbidden, "AccessDenied"),
		"changed": harness.Answer(http.StatusPreconditionFailed, "PreconditionFailed"), "lost": harness.LoseAnswer(t),
	} {
		db.Storage.PutLine(bucket, title, 1, line[:60]...)
		times := harness.Always
		if title == "lost" {
			times = 1
		}
		gate.Treat("PUT", bucket, harness.Manifest(title), times, handle)
		for position := 61; position <= len(line); position++ {
			db.LineWrite(bucket, title, line[position-1]).IsStoredAt(position)
		}
		db.LineRead(bucket, title).Holds(line...).EndsWith(201, true)
		db.Storage.HoldsLine(bucket, title, line...)
		if times == 1 {
			db.Storage.ManifestRecords(bucket, title, 192)
		}
	}
}

// TestManifestIsWrittenAgainAfterAConflict changes the manifest behind the back of a server, as another one does. The next
// write of it must fail, because it would replace what the server has not seen. The one after that must work again.
func TestManifestIsWrittenAgainAfterAConflict(t *testing.T) {
	t.Parallel()
	_, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 192)
	db.Storage.PutLine(bucket, "line", 1, line[:63]...)
	for position := 64; position <= len(line); position++ {
		db.LineWrite(bucket, "line", line[position-1]).IsStoredAt(position)
		switch position {
		case 64:
			db.Storage.ManifestRecords(bucket, "line", 64)
			db.Storage.Put(bucket, harness.Manifest("line"), []byte(`{"format":1,"last":32}`))
		case 129:
			// The line write before this one waited until the manifest was dealt with.
			db.Storage.Holds(bucket, harness.Manifest("line"), []byte(`{"format":1,"last":32}`))
		}
	}
	db.Storage.ManifestRecords(bucket, "line", 192)
}

// TestManyLinesInASmallManifestCache writes to more lines than a cache of 1 MiB can remember. The names are long, because
// they count too. Whatever it forgets, the server has to find again.
func TestManyLinesInASmallManifestCache(t *testing.T) {
	t.Parallel()
	const lines, clients = 1500, 16
	db := harness.CalmLab(t).StartServer(harness.Env{"DB_MANIFEST_CACHE_MB": "1", "DB_WORKER_QUEUE_SIZE": "64"}).Connect()
	bucket := db.NewBucket()
	name := func(number int) string { return strings.Repeat("long/", 190) + fmt.Sprint(number) }
	for round := range 3 {
		var writers sync.WaitGroup
		for client := range clients {
			writers.Go(func() {
				for number := client; number < lines; number += clients {
					db.LineWrite(bucket, name(number), fmt.Append(nil, number, round)).IsStoredAt(round + 1)
				}
			})
		}
		writers.Wait()
	}
	metrics := db.HTTP.Metrics()
	cache := harness.Labels{"cache": "manifest"}
	if size := metrics.Value(harness.CacheBytes, cache); size <= 0 || size > 1<<20 {
		t.Errorf("the manifest cache holds %v bytes, want more than 0 and at most 1 MiB", size)
	}
	if metrics.Value(harness.CacheEvictions, cache) == 0 {
		t.Error("nothing was evicted, the test proves nothing")
	}
}
