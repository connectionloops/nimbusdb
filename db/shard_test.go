package db

import (
	"fmt"
	"testing"

	"NimbusDb/configurations"

	"github.com/nats-io/nats.go"
)

// shardVectors are the test vectors of devdocs/api.md. They were made with the C
// reference library xxHash 0.8.4, not with the Go library this server uses.
// Names over 32 bytes take another code path of XXH64, and several hashes have the top
// bit set, so that signed arithmetic gives another shard for 10 shards.
var shardVectors = []struct {
	fileName             string
	hash                 uint64
	mod16, mod10, mod256 uint64
}{
	{"a", 0xd24ec4f1a98c6e5b, 11, 5, 91},
	{"42", 0x6de6f5d076d742b9, 9, 1, 185},
	{"tenant-7", 0xbbca4da734d085ff, 15, 1, 255},
	{"tenant-8", 0x3184859a4d8f6dbc, 12, 0, 188},
	{"visits/42", 0x5cf1f2e7cf359361, 1, 5, 97},
	{"visits/43", 0x1c1c9f7da1f459b1, 1, 1, 177},
	{"Zürich", 0x85f1debcbb1a8279, 9, 3, 121},
	{"東京", 0x954cd0c831e41454, 4, 4, 84},
	{"3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90", 0x8cb4d84f6624c81a, 10, 4, 26},
	{"customers/3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90/orders/2026-12-24/000042", 0xac1db7229685b76c, 12, 2, 108},
}

func TestShardOf_MatchesTheReferenceVectors(t *testing.T) {
	for _, vector := range shardVectors {
		t.Run(vector.fileName, func(t *testing.T) {
			// With 2^64 shards the shard id would be the hash itself; the largest divisor
			// that fits shows all but the highest bit of it.
			if got := ShardOf(vector.fileName, 1<<63); got != vector.hash&(1<<63-1) {
				t.Errorf("hash without its top bit = %x, want %x", got, vector.hash&(1<<63-1))
			}
			for shardCount, want := range map[uint64]uint64{16: vector.mod16, 10: vector.mod10, 256: vector.mod256, 1: 0} {
				if got := ShardOf(vector.fileName, shardCount); got != want {
					t.Errorf("ShardOf(%q, %d) = %d, want %d", vector.fileName, shardCount, got, want)
				}
			}
		})
	}
}

// onShard builds a point request for a file in bucket "bucket", sent to the given shard.
func onShard(operationType string, shard int, fileName string) *nats.Msg {
	msg := shardRequest("data", "type", operationType, "bucketName", "bucket", "fileName", fileName)
	msg.Subject = fmt.Sprintf("nimbus.shards.%d.op", shard)
	return msg
}

// Every file name of the vectors is served on its own shard and refused with 400 on
// all others, for writes and for reads. A refused request does not reach the object store.
func TestShard_ObjectIsServedOnItsShardOnly(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 10 })

	served, refused := 0, 0
	for _, vector := range shardVectors {
		for shard := range 10 {
			want := ErrorCodeBadRequest
			if uint64(shard) == vector.mod10 {
				want = SuccessCode
				served++
			} else {
				refused++
			}
			for _, operationType := range []string{"0", "1"} {
				reply := h.request(onShard(operationType, shard, vector.fileName))
				if got := reply.Header.Get(StatusHeader); got != fmt.Sprint(want) {
					t.Errorf("type %s for %q on shard %d = %s, want %d", operationType, vector.fileName, shard, got, want)
				}
			}
		}
	}

	if calls := h.store.callList(); len(calls) != 2*served {
		t.Errorf("storage was called %d times, want %d: only for requests on the right shard", len(calls), 2*served)
	}
	assertMetric(t, h.metrics, fmt.Sprintf(`nimbusdb_requests_total{operation="write",status="400"} %d`, refused))
	assertMetric(t, h.metrics, fmt.Sprintf(`nimbusdb_requests_total{operation="read",status="400"} %d`, refused))
	assertMetric(t, h.metrics, fmt.Sprintf(`nimbusdb_requests_total{operation="write",status="200"} %d`, served))
}

// "/visits/42" and "visits/42" are the same object, so both spellings belong to the
// shard of the name without the slash, shard 1 of 16. On the other 15 shards both are
// refused. One of them is shard 15, where a hash over the name with its slash would
// send "/visits/42".
func TestShard_LeadingSlashDoesNotChangeTheShard(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 16 })

	for shard := range 16 {
		want := "400"
		if shard == 1 {
			want = "200"
		}
		for _, fileName := range []string{"/visits/42", "visits/42"} {
			if got := h.request(onShard("0", shard, fileName)).Header.Get(StatusHeader); got != want {
				t.Errorf("write of %q on shard %d = %s, want %s", fileName, shard, got, want)
			}
		}
	}
	if writes := h.store.writeList(); len(writes) != 2 {
		t.Errorf("storage has seen %d writes, want 2: %v", len(writes), writes)
	}
}

// A request on the wrong shard is refused in the callback: the requests are given to
// the callback of a server whose workers do not run, so anything accepted would stay
// in a queue.
func TestShard_WrongShardTouchesNeitherQueueNorStorage(t *testing.T) {
	h := newHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 16 })

	for shard := range uint64(16) {
		if shard == 1 {
			continue
		}
		for _, operationType := range []string{"0", "1"} {
			h.server.handleShardOperation(shard, onShard(operationType, 0, "visits/42"))
			if queued := h.server.queued(); queued != 0 {
				t.Fatalf("type %s for visits/42 on shard %d was queued", operationType, shard)
			}
		}
	}
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="write",status="400"} 15`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="read",status="400"} 15`)
	assertMetric(t, h.metrics, `nimbusdb_queued_requests 0`)

	h.server.handleShardOperation(1, onShard("0", 0, "visits/42"))
	if queued := h.server.queued(); queued != 1 {
		t.Fatalf("a request for visits/42 on shard 1: %d requests queued, want 1", queued)
	}
	if calls := h.store.callList(); len(calls) != 0 {
		t.Errorf("storage was called without a worker: %v", calls)
	}
}

// The bucket is not part of the hash: a file name is on the same shard in every bucket.
func TestShard_SameFileNameInTwoBucketsIsOnTheSameShard(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 16 })

	for _, vector := range shardVectors {
		for _, bucket := range []string{"bucket", "another-bucket", "zzz"} {
			for shard := range 16 {
				want := "400"
				if uint64(shard) == vector.mod16 {
					want = "200"
				}
				msg := onShard("0", shard, vector.fileName)
				msg.Header.Set("bucketName", bucket)
				if got := h.request(msg).Header.Get(StatusHeader); got != want {
					t.Errorf("write of %q in bucket %q on shard %d = %s, want %s", vector.fileName, bucket, shard, got, want)
				}
			}
		}
	}
}

// Collection operations are answered with 501 on every shard, whatever their file name is.
func TestShard_IsNotCheckedForCollectionOperations(t *testing.T) {
	h := startHarness(t, func(cfg *configurations.Config) { cfg.ShardCount = 16 })

	for shard := range 16 {
		for _, operationType := range []string{"2", "3"} {
			for _, fileName := range []string{"visits/42", ""} {
				if got := h.request(onShard(operationType, shard, fileName)).Header.Get(StatusHeader); got != "501" {
					t.Errorf("type %s with file name %q on shard %d = %s, want 501", operationType, fileName, shard, got)
				}
			}
		}
	}
}
