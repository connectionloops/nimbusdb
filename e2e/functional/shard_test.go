package functional

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// TestShardVectors sends every documented file name to every shard. Only the documented one may accept it. The shards
// come from the documentation, so nothing is calculated here.
func TestShardVectors(t *testing.T) {
	t.Parallel()
	// The leading slash is not part of the name. With it, the shards would be 15, 3 and 111.
	vectors := append([]harness.ShardVector{{File: "/visits/42", Mod16: 1, Mod10: 5, Mod256: 97}}, harness.ShardVectors...)
	server := harness.CalmLab(t).StartServer(nil)
	for shards, documented := range map[int]func(harness.ShardVector) int{
		16:  func(vector harness.ShardVector) int { return vector.Mod16 },
		10:  func(vector harness.ShardVector) int { return vector.Mod10 },
		256: func(vector harness.ShardVector) int { return vector.Mod256 },
	} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			t.Parallel()
			db := server.Accepts(t, harness.Launch{Env: harness.Env{"SHARD_COUNT": fmt.Sprint(shards)}})
			// The bucket is not part of the calculation, so the same name has the same shard in both.
			bucket, other := db.NewBucket(), db.NewBucket()
			// How many objects each line has. One of the names occurs with and without its slash.
			written := map[string]int{}
			for _, vector := range vectors {
				content, right := []byte(vector.File), documented(vector)
				db.Write(bucket, vector.File, content, harness.OnShard(right)).IsAcknowledged()
				db.Write(other, vector.File, []byte("other"), harness.OnShard(right)).IsAcknowledged()
				for shard := range shards {
					if shard != right {
						db.Read(bucket, vector.File, harness.OnShard(shard)).FailsWith(harness.BadRequest)
						db.LineRead(bucket, vector.File, harness.OnShard(shard)).FailsWith(harness.BadRequest, 0)
					}
				}
				db.Write(bucket, vector.File, []byte("wrong"), harness.OnShard((right+1)%shards)).FailsWith(harness.BadRequest)
				db.LineWrite(bucket, vector.File, []byte("wrong"), harness.OnShard((right+1)%shards)).FailsWith(harness.BadRequest)
				line := strings.TrimPrefix(vector.File, "/")
				written[line]++
				db.LineWrite(bucket, vector.File, []byte("line"), harness.OnShard(right)).IsStoredAt(written[line])
				db.LineRead(bucket, vector.File, harness.OnShard(right)).EndsWith(written[line]+1, true)
				db.Read(bucket, vector.File, harness.OnShard(right)).Returns(content)
				db.Read(other, vector.File, harness.OnShard(right)).Returns([]byte("other"))
			}
		})
	}
}

// TestNamesAreHashedAsTheyAre uses names that a server could change before it calculates the shard. The changed name has
// another shard in every case.
func TestNamesAreHashedAsTheyAre(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	for title, test := range map[string]struct {
		// sent is the file name, and changed what a server must not turn it into.
		sent, changed string
	}{
		"lower case":           {"Tenant-7", "tenant-7"},
		"upper case":           {"tenant-7", "TENANT-7"},
		"decomposed":           {"Z\u00fcrich", "Zu\u0308rich"},
		"composed":             {"Zu\u0308rich", "Z\u00fcrich"},
		"compatibility form":   {"\ufb01le", "file"},
		"percent-encoding":     {"visits%2F42", "visits/42"},
		"number":               {"0042", "42"},
		"cut off after a word": {"a b", "a"},
		"last segment only":    {"visits/43", "43"},
		"first segment only":   {"visits/43", "visits"},
	} {
		t.Run(title, func(t *testing.T) {
			db := db.For(t)
			mistaken := harness.ShardOf(test.changed, db.Shards)
			if harness.ShardOf(test.sent, db.Shards) == mistaken {
				t.Fatalf("both names have shard %d of %d, the test proves nothing. Choose another name", mistaken, db.Shards)
			}
			db.Write(bucket, test.sent, []byte(title)).IsAcknowledged()
			db.Read(bucket, test.sent).Returns([]byte(title))
			db.Read(bucket, test.sent, harness.OnShard(mistaken)).FailsWith(harness.BadRequest)
		})
	}
}

// TestRequestsOnTheWrongShardNeverReachTheStorage looks at the storage itself, because a server could answer 400 and work
// on the request all the same.
func TestRequestsOnTheWrongShardNeverReachTheStorage(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(nil).Connect()
	bucket := db.NewBucket()

	var text []byte
	for shard := range db.Shards {
		file := db.FileOn(shard, "refused")
		for _, reply := range []*harness.Reply{
			db.Read(bucket, file, harness.OnWrongShard()),
			db.Write(bucket, file, []byte("x"), harness.OnWrongShard()),
			db.Write(bucket, file, []byte("x"), harness.OnWrongShard(), harness.CreateOnly()),
			db.LineWrite(bucket, file, []byte("x"), harness.OnWrongShard()),
			db.Read(bucket, file, harness.OnWrongShard(), harness.With("type", harness.TypeLineRead)),
		} {
			reply.FailsWith(harness.BadRequest)
			if text == nil {
				text = reply.Body
			}
			if !bytes.Equal(reply.Body, text) {
				t.Errorf("the text for a wrong shard is not always the same: %s and %s", text, reply.Body)
			}
		}
	}
	// These take the same way as anything that a refused request left behind, and come after it.
	for shard := range db.Shards {
		file := db.FileOn(shard, "accepted")
		db.Write(bucket, file, []byte("x")).IsAcknowledged()
		db.Read(bucket, file).Returns([]byte("x"))
		db.LineWrite(bucket, file, []byte("x")).IsStoredAt(1)
		db.LineRead(bucket, file).Holds([]byte("x"))
		if len(gate.Requests(bucket, harness.Point(file))) != 2 {
			t.Errorf("the gate did not see the write and the read of %s, the test proves nothing", file)
		}
	}
	for shard := range db.Shards {
		file := db.FileOn(shard, "refused")
		// Anything that starts with the name counts, also what does not follow the layout.
		if requests := gate.Requests(bucket, file+"*"); len(requests) != 0 {
			t.Errorf("%s: the refused requests led to %v at the storage", file, requests)
		}
		db.Storage.IsMissing(bucket, harness.Point(file))
		db.Storage.HoldsLine(bucket, file)
	}
}

// TestAnotherShardCountAfterARestart covers a client that still uses the shard count from before. It must hear that its
// shard is wrong, or that nobody is there, and find everything again with the new count.
func TestAnotherShardCountAfterARestart(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	settings := func(shards string) harness.Env {
		return harness.Env{"SHARD_COUNT": shards, "NATS_SUBJECT_PREFIX": "resized"}
	}
	before := lab.StartServer(settings("16"))
	db := before.Connect()
	bucket := db.NewBucket()
	for _, vector := range harness.ShardVectors {
		db.Write(bucket, vector.File, []byte("x"), harness.OnShard(vector.Mod16)).IsAcknowledged()
	}
	before.Terminate()
	if code := before.ExitCode(30 * time.Second); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}

	db = lab.StartServer(settings("10")).Connect()
	if db.Shards != 10 {
		t.Fatalf("the server reports %d shards, want 10", db.Shards)
	}
	for _, vector := range harness.ShardVectors {
		old := db.Read(bucket, vector.File, harness.OnShard(vector.Mod16))
		switch {
		case vector.Mod16 >= 10:
			old.HasNoResponder()
		case vector.Mod16 == vector.Mod10:
			old.Returns([]byte("x"))
		default:
			old.FailsWith(harness.BadRequest)
		}
		db.Read(bucket, vector.File, harness.OnShard(vector.Mod10)).Returns([]byte("x"))
	}
}
