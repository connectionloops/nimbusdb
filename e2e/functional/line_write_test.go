package functional

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// TestLineWriteThenRead covers the plain round trip of a line, and what it leaves in the storage: one file per object with
// exactly its bytes, numbered from 1, and no manifest yet.
func TestLineWriteThenRead(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.Storage.NewVersionedBucket()
	line := harness.NumberedObjects(1, 12)
	for i, body := range line {
		if i > 0 {
			db.LineRead(bucket, "folder/line", harness.From(i+1)).Holds().EndsWith(i+1, true)
		}
		db.LineWrite(bucket, "folder/line", body).IsStoredAt(i + 1)
	}
	db.LineRead(bucket, "folder/line").Holds(line...).EndsWith(13, true)
	db.Storage.HoldsLine(bucket, "folder/line", line...)
	versions := db.Storage.Versions(bucket)
	for position := range line {
		if key := harness.LineFile("folder/line", position+1); versions[key] != 1 {
			t.Errorf("%s was written %d times, want once", key, versions[key])
		}
	}
	if len(versions) != len(line) {
		t.Errorf("the bucket holds %v, want only the %d files of the line", versions, len(line))
	}
}

// TestPointAndLineDoNotMix proves that a point and a line under one key do not see each other, in either order.
func TestPointAndLineDoNotMix(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	db.Write(bucket, "point", []byte("point")).IsAcknowledged()
	db.LineRead(bucket, "point").FailsWith(harness.NotFound, 0)
	db.LineWrite(bucket, "line", []byte("one")).IsStoredAt(1)
	db.Read(bucket, "line").FailsWith(harness.NotFound)

	db.LineWrite(bucket, "point", []byte("one")).IsStoredAt(1)
	db.Write(bucket, "line", []byte("point"), harness.CreateOnly()).IsAcknowledged()
	for _, file := range []string{"point", "line"} {
		db.Read(bucket, file).Returns([]byte("point"))
		db.LineRead(bucket, file).Holds([]byte("one")).EndsWith(2, true)
		db.Write(bucket, file, []byte("new")).IsAcknowledged()
		db.LineWrite(bucket, file, []byte("two")).IsStoredAt(2)
		db.Read(bucket, file).Returns([]byte("new"))
		db.LineRead(bucket, file).Holds([]byte("one"), []byte("two")).EndsWith(3, true)
	}
}

// TestKeysInsideKeys uses names that are the beginning of other names, and some that look almost like the files of the server.
// All of them hold a point and a line of their own. A full listing of the bucket must show every file, because that is what a
// backup copies. MinIO leaves out what lies below the path of another object, so no file may be a folder of others.
func TestKeysInsideKeys(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	keys := []string{
		"a", "a/b", "a/b/c", "b/c/d", "b/c", "b", "a/0", "0", "a/x0.bin", "a/x0.bin/c", "a/Manifest.json", "a/Manifest.json/c", "long", "long/er",
	}
	want := map[string]bool{}
	lines := map[string][][]byte{}
	for i, key := range keys {
		length := 1 + i%3
		if key == "long" {
			length = harness.ManifestInterval + 1
			want[harness.Manifest(key)] = true
		}
		db.Write(bucket, key, []byte("point "+key)).IsAcknowledged()
		want[harness.Point(key)] = true
		for position := 1; position <= length; position++ {
			body := fmt.Appendf(nil, "%s %d", key, position)
			db.LineWrite(bucket, key, body).IsStoredAt(position)
			lines[key] = append(lines[key], body)
			want[harness.LineFile(key, position)] = true
		}
	}
	for _, key := range keys {
		db.Read(bucket, key).Returns([]byte("point " + key))
		db.LineRead(bucket, key).Holds(lines[key]...).EndsWith(len(lines[key])+1, true)
		db.Storage.Holds(bucket, harness.Point(key), []byte("point "+key))
		db.Storage.HoldsLine(bucket, key, lines[key]...)
	}
	db.Storage.ManifestRecords(bucket, "long", harness.ManifestInterval)
	listed := db.Storage.Versions(bucket)
	for file := range want {
		if _, there := listed[file]; !there {
			t.Errorf("the listing of the bucket does not show %s", file)
		}
	}
	for file := range listed {
		if !want[file] {
			t.Errorf("the bucket holds %s, which nobody asked for", file)
		}
	}
}

// TestLinesOfTwoBuckets proves that the bucket is part of the key everywhere, also in what the server remembers.
func TestLinesOfTwoBuckets(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	first, second := db.NewBucket(), db.NewBucket()
	db.LineWrite(first, "line", []byte("first 1")).IsStoredAt(1)
	db.LineWrite(first, "line", []byte("first 2")).IsStoredAt(2)
	db.LineWrite(second, "line", []byte("second 1")).IsStoredAt(1)
	db.LineWrite(first, "line", []byte("first 3")).IsStoredAt(3)
	db.LineRead(second, "line").Holds([]byte("second 1")).EndsWith(2, true)
	db.LineRead(first, "line").Holds([]byte("first 1"), []byte("first 2"), []byte("first 3")).EndsWith(4, true)
}

// TestLargestLineWrite walks byte by byte to the documented limit, max_payload minus 256 bytes. What is just below it must
// be readable, and what is above must not be stored.
func TestLargestLineWrite(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	limit := int(db.Conn.MaxPayload()) - 256
	var line [][]byte
	for size := limit - 2; size <= limit; size++ {
		line = append(line, harness.RandomBytes(size))
		db.LineWrite(bucket, "l", line[len(line)-1]).IsStoredAt(len(line))
	}
	db.LineWrite(bucket, "l", make([]byte, limit+1)).FailsWith(harness.TooLarge)
	db.LineWrite(bucket, "l", make([]byte, db.LargestWrite(bucket, "l"))).FailsWith(harness.TooLarge)
	db.LineWrite(bucket, "new", make([]byte, limit+1)).FailsWith(harness.TooLarge)
	db.LineRead(bucket, "l").Holds(line...).EndsWith(len(line)+1, true)
	db.Storage.HoldsLine(bucket, "l", line...)
	db.Storage.HoldsLine(bucket, "new")
	db.LineWrite(bucket, "l", []byte("goes on")).IsStoredAt(len(line) + 1)
}

// gatedServer starts a server whose requests to the storage can be watched and disturbed.
func gatedServer(t *testing.T, settings harness.Env) (*harness.Gate, *harness.DB) {
	t.Helper()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	return gate, lab.StartServer(settings).Connect()
}

// TestOnePUTPerLineWrite counts what a line write costs: one conditional PUT, once the server knows the line.
func TestOnePUTPerLineWrite(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	db.LineWrite(bucket, "line", []byte("x")).IsStoredAt(1)
	// GET of the manifest, HEAD of the first file, PUT.
	if first := gate.Requests(bucket, "line/*"); len(first) > 4 {
		t.Errorf("the first write of a line needed %v, want no more than a look for the line and one PUT", first)
	}
	gate.Forget()
	const more = 40
	for i := range more {
		db.LineWrite(bucket, "line", []byte("x")).IsStoredAt(i + 2)
	}
	requests := gate.Requests(bucket, "line/*")
	if len(requests) != more {
		t.Errorf("%d line writes needed %d storage requests: %.500v", more, len(requests), requests)
	}
	for i, request := range requests {
		want := harness.StorageRequest{Method: "PUT", Path: "/" + bucket + "/" + harness.LineFile("line", i+2), IfNoneMatch: "*"}
		if request != want {
			t.Errorf("the storage was asked for %+v, want %+v", request, want)
			break
		}
	}
}

// TestLostAnswersOfLineWrites lets the storage store an object and loses its answer. The outcome is unknown, so the client
// hears 503. The object stays where it is, and the next one goes behind it.
func TestLostAnswersOfLineWrites(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	for title, lose := range map[string]harness.Intercept{
		"connection breaks": harness.LoseAnswer(t),
		"gateway answers 503": func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
			forward(discard{http.Header{}}, request)
			answer.WriteHeader(http.StatusServiceUnavailable)
		},
	} {
		db.LineWrite(bucket, title, []byte("first")).IsStoredAt(1)
		gate.Treat("PUT", bucket, harness.LineFile(title, 2), 1, lose)
		db.LineWrite(bucket, title, []byte("lost")).FailsWith(harness.Busy)
		if puts := gate.Arrived("PUT", bucket, title+"/*"); puts != 2 {
			t.Errorf("%s: two line writes led to %d PUTs, want 2", title, puts)
		}
		db.LineWrite(bucket, title, []byte("repeated")).IsStoredAt(3)
		want := [][]byte{[]byte("first"), []byte("lost"), []byte("repeated")}
		db.LineRead(bucket, title).Holds(want...).EndsWith(4, true)
		db.Storage.HoldsLine(bucket, title, want...)
	}

	// Also for the very first object of a line, and when a read comes next.
	gate.Treat("PUT", bucket, harness.LineFile("new", 1), 1, harness.LoseAnswer(t))
	db.LineWrite(bucket, "new", []byte("lost")).FailsWith(harness.Busy)
	db.LineRead(bucket, "new").Holds([]byte("lost")).EndsWith(2, true)
	db.LineWrite(bucket, "new", []byte("next")).IsStoredAt(2)
}

// discard is an answer that nobody gets.
type discard struct {
	// header is what the storage sets.
	header http.Header
}

// Header returns the header of the answer.
func (d discard) Header() http.Header { return d.header }

// Write drops the body.
func (d discard) Write(body []byte) (int, error) { return len(body), nil }

// WriteHeader drops the status.
func (d discard) WriteHeader(int) {}

// TestLateLineWrites catches a PUT on its way to the storage until the server has given up. It arrives when the next object
// has its place already, or when it is still free. In both cases the line must have no gap and nothing may be replaced.
func TestLateLineWrites(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, harness.Env{"DB_REQUEST_TIMEOUT": "2s"})
	bucket := db.NewBucket()

	db.LineWrite(bucket, "too-late", []byte("1")).IsStoredAt(1)
	late := gate.Postpone("PUT", bucket, harness.LineFile("too-late", 2))
	db.LineWrite(bucket, "too-late", []byte("late")).FailsWith(harness.Busy)
	db.LineWrite(bucket, "too-late", []byte("2")).IsStoredAt(2)
	if status := late.Land(t); status != http.StatusPreconditionFailed {
		t.Errorf("the storage answered the late write with %d, want 412: it must be conditional", status)
	}
	db.LineWrite(bucket, "too-late", []byte("3")).IsStoredAt(3)
	db.LineRead(bucket, "too-late").Holds([]byte("1"), []byte("2"), []byte("3")).EndsWith(4, true)
	db.Storage.HoldsLine(bucket, "too-late", []byte("1"), []byte("2"), []byte("3"))

	db.LineWrite(bucket, "in-time", []byte("1")).IsStoredAt(1)
	late = gate.Postpone("PUT", bucket, harness.LineFile("in-time", 2))
	db.LineWrite(bucket, "in-time", []byte("late")).FailsWith(harness.Busy)
	db.LineRead(bucket, "in-time").Holds([]byte("1")).EndsWith(2, true)
	if status := late.Land(t); status != http.StatusOK {
		t.Fatalf("the storage answered the late write with %d, want 200", status)
	}
	db.LineRead(bucket, "in-time").Holds([]byte("1"), []byte("late")).EndsWith(3, true)
	db.LineWrite(bucket, "in-time", []byte("3")).IsStoredAt(3)
	db.Storage.HoldsLine(bucket, "in-time", []byte("1"), []byte("late"), []byte("3"))
}

// TestRepeatedLineWrites covers a proxy on the way that sends a PUT again by itself. The second one finds the first, and the
// server must recognise its own object instead of storing it once more.
func TestRepeatedLineWrites(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 6)
	gate.Treat("PUT", bucket, "line/0*", harness.Always, harness.Repeat())
	for i, body := range line {
		db.LineWrite(bucket, "line", body).IsStoredAt(i + 1)
	}
	// The same bytes again are another object. Only the attempt counts, not the content.
	db.LineWrite(bucket, "line", line[5]).IsStoredAt(7)
	line = append(line, line[5])
	db.LineRead(bucket, "line").Holds(line...).EndsWith(8, true)
	db.Storage.HoldsLine(bucket, "line", line...)
}

// TestLineWriteBehindFilesOfOthers puts files into the bucket that the server does not know, some with the very content that
// it is about to write. It must take the first free number, and it must not walk through hundreds of files to find it.
func TestLineWriteBehindFilesOfOthers(t *testing.T) {
	t.Parallel()
	for _, others := range []int{1, 2, 3, 50, 700} {
		t.Run(fmt.Sprintf("%d files", others), func(t *testing.T) {
			t.Parallel()
			gate, db := gatedServer(t, nil)
			bucket := db.NewBucket()
			db.LineWrite(bucket, "line", []byte("mine")).IsStoredAt(1)
			foreign := make([][]byte, others)
			for i := range foreign {
				foreign[i] = []byte("mine")
			}
			db.Storage.PutLine(bucket, "line", 2, foreign...)
			gate.Forget()
			db.LineWrite(bucket, "line", []byte("mine")).IsStoredAt(others + 2)
			if requests := gate.Requests(bucket, "line/*"); len(requests) > 30 {
				t.Errorf("the server needed %d storage requests to find the end behind %d files", len(requests), others)
			}
			db.LineWrite(bucket, "line", []byte("next")).IsStoredAt(others + 3)
			db.Storage.HoldsLine(bucket, "line", append(append(foreign, []byte("mine")), []byte("mine"), []byte("next"))...)
		})
	}
}

// TestStorageErrorsOfLineWrites covers every refusal of the storage. After each the line goes on at the same position,
// because nothing was stored.
func TestStorageErrorsOfLineWrites(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	for _, test := range []struct {
		// answer and code are what the storage says.
		answer int
		code   string
		// status is what the client must get.
		status int
	}{
		{http.StatusForbidden, "AccessDenied", harness.Forbidden},
		{http.StatusNotFound, "NoSuchBucket", harness.NotFound},
		{http.StatusConflict, "ConditionalRequestConflict", harness.Busy},
		{http.StatusInternalServerError, "InternalError", harness.Busy},
		{http.StatusServiceUnavailable, "SlowDown", harness.Busy},
		{http.StatusTooManyRequests, "TooManyRequests", harness.Busy},
		{http.StatusGatewayTimeout, "GatewayTimeout", harness.Busy},
	} {
		db.LineWrite(bucket, test.code, []byte("1")).IsStoredAt(1)
		gate.Treat("PUT", bucket, harness.LineFile(test.code, 2), 1, harness.Answer(test.answer, test.code))
		reply := db.LineWrite(bucket, test.code, []byte("refused")).FailsWith(test.status)
		hidesSecrets(t, string(reply.Body), test.code, "treated")
		if puts := gate.Arrived("PUT", bucket, test.code+"/*"); puts != 2 {
			t.Errorf("%s: two line writes led to %d PUTs, want 2: they must never be sent again", test.code, puts)
		}
		db.LineWrite(bucket, test.code, []byte("2")).IsStoredAt(2)
		db.LineRead(bucket, test.code).Holds([]byte("1"), []byte("2")).EndsWith(3, true)
	}
}

// TestLineWriteWhileTheEndIsUnknown lets the storage fail when the server looks for the end of a line. It must not guess: a
// wrong position would leave a gap.
func TestLineWriteWhileTheEndIsUnknown(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 70)
	for title, test := range map[string]struct {
		// method and key are the request that fails.
		method, key string
	}{
		"manifest": {"GET", "manifest.json"}, "files": {"HEAD", "0*"},
	} {
		db.Storage.PutLine(bucket, title, 1, line...)
		db.Storage.Put(bucket, harness.Manifest(title), harness.ManifestContent(64))
		gate.Treat(test.method, bucket, title+"/"+test.key, harness.Always, harness.Answer(http.StatusServiceUnavailable, "SlowDown"))
		db.LineWrite(bucket, title, []byte("x")).FailsWith(harness.Busy)
		if puts := gate.Arrived("PUT", bucket, title+"/*"); puts != 0 {
			t.Errorf("%s: the server wrote %d files although it could not know the end of the line", title, puts)
		}
		db.LineRead(bucket, title).Holds().FailsWith(harness.Busy, 0)
		gate.Cure()
		db.LineWrite(bucket, title, []byte("x")).IsStoredAt(71)
	}
}

// TestLineWriteDeadline proves that a line write also ends at its deadline.
func TestLineWriteDeadline(t *testing.T) {
	t.Parallel()
	const requestTimeout = 2 * time.Second
	gate, db := gatedServer(t, harness.Env{"DB_REQUEST_TIMEOUT": requestTimeout.String()})
	bucket := db.NewBucket()
	db.LineWrite(bucket, "line", []byte("1")).IsStoredAt(1)
	gate.Close()
	db.LineWrite(bucket, "line", []byte("x")).FailsWith(harness.Busy).Within(requestTimeout + 1500*time.Millisecond)
	db.LineWrite(bucket, "new", []byte("x")).FailsWith(harness.Busy).Within(requestTimeout + 1500*time.Millisecond)
	db.LineRead(bucket, "new").FailsWith(harness.Busy, 0).Within(requestTimeout + 1500*time.Millisecond)
	gate.Open()
	db.LineWrite(bucket, "line", []byte("2")).IsStoredAt(2)
	db.LineWrite(bucket, "new", []byte("1")).IsStoredAt(1)
}
