package db

import (
	"fmt"
	"strings"
	"testing"

	"NimbusDb/configurations"

	"github.com/nats-io/nats.go"
)

// shardVectors are the test vectors of devdocs/api.md. They were made with the C
// reference library xxHash 0.8.4, not with the Go library this server uses.
// Keys over 32 bytes take another code path of XXH64, and several hashes have the top
// bit set, so that signed arithmetic gives another shard for 10 shards.
var shardVectors = []struct {
	key                  string
	hash                 uint64
	mod16, mod10, mod256 uint64
}{
	{"a", 0xd24ec4f1a98c6e5b, 11, 5, 91},
	{"42", 0x6de6f5d076d742b9, 9, 1, 185},
	{"tenant-7", 0xbbca4da734d085ff, 15, 1, 255},
	{"tenant-8", 0x3184859a4d8f6dbc, 12, 0, 188},
	{"visits/42", 0x5cf1f2e7cf359361, 1, 5, 97},
	{"Zürich", 0x85f1debcbb1a8279, 9, 3, 121},
	{"東京", 0x954cd0c831e41454, 4, 4, 84},
	{"3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90", 0x8cb4d84f6624c81a, 10, 4, 26},
	{"customers/3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90/orders/2026-12-24/000042", 0xac1db7229685b76c, 12, 2, 108},
}

func TestShardOf_MatchesTheReferenceVectors(t *testing.T) {
	for _, vector := range shardVectors {
		t.Run(vector.key, func(t *testing.T) {
			// With 2^64 shards the shard id would be the hash itself; the largest divisor
			// that fits shows all but the lowest bit of it.
			if got := ShardOf(vector.key, 1<<63); got != vector.hash&(1<<63-1) {
				t.Errorf("hash without its top bit = %x, want %x", got, vector.hash&(1<<63-1))
			}
			for shardCount, want := range map[uint64]uint64{16: vector.mod16, 10: vector.mod10, 256: vector.mod256, 1: 0} {
				if got := ShardOf(vector.key, shardCount); got != want {
					t.Errorf("ShardOf(%q, %d) = %d, want %d", vector.key, shardCount, got, want)
				}
			}
		})
	}
}

// keyRequest builds a point request with the given partition key for the given shard subject.
func keyRequest(operationType string, shard int, partitionKey string) *nats.Msg {
	msg := shardRequest("data", "type", operationType, "bucketName", "bucket", "fileName", "file")
	if partitionKey != "" {
		msg.Header.Set("partitionKey", partitionKey)
	}
	msg.Subject = fmt.Sprintf("nimbus.shards.%d.op", shard)
	return msg
}

// Every key of the vectors is served on its own shard and refused with 400 on all
// others, for writes and for reads. A refused request reaches neither a queue nor the
// object store.
func TestPartitionKey_IsServedOnItsShardOnly(t *testing.T) {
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
			write := h.request(keyRequest("0", shard, vector.key))
			if got := write.Header.Get(StatusHeader); got != fmt.Sprint(want) {
				t.Errorf("write with key %q on shard %d = %s, want %d", vector.key, shard, got, want)
			}
			read := h.request(keyRequest("1", shard, vector.key))
			if got := read.Header.Get(StatusHeader); got != fmt.Sprint(want) {
				t.Errorf("read with key %q on shard %d = %s, want %d", vector.key, shard, got, want)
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

// The partition key is required for writes and reads, and its form is checked before
// anything is queued: the requests are given to the callback of a server whose workers
// do not run, so anything accepted would stay in a queue.
func TestPartitionKey_RefusedRequestsTouchNeitherQueueNorStorage(t *testing.T) {
	h := newHarness(t, nil)

	refused := map[string]string{
		"missing":           "",
		"too long":          strings.Repeat("k", 1025),
		"bad UTF-8":         "a\xffb",
		"control character": "a\tb",
		"of another shard":  "a", // shard 3 of 4
	}
	for name, key := range refused {
		for _, operationType := range []string{"0", "1"} {
			h.server.handleShardOperation(0, keyRequest(operationType, 0, key))
			if queued := h.server.queued(); queued != 0 {
				t.Fatalf("partition key %s, type %s: the request was queued", name, operationType)
			}
		}
	}
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="write",status="400"} 5`)
	assertMetric(t, h.metrics, `nimbusdb_requests_total{operation="read",status="400"} 5`)
	assertMetric(t, h.metrics, `nimbusdb_queued_requests 0`)

	// The longest key is accepted, on its shard
	longest := strings.Repeat("k", 1024)
	h.server.handleShardOperation(ShardOf(longest, 4), keyRequest("0", 0, longest))
	if queued := h.server.queued(); queued != 1 {
		t.Fatalf("a request with a partition key of 1024 bytes on its shard: %d requests queued, want 1", queued)
	}
	if calls := h.store.callList(); len(calls) != 0 {
		t.Errorf("storage was called without a worker: %v", calls)
	}
}

// Collection operations are answered with 501 whatever their other headers say:
// without a partition key, with an invalid one and with one of another shard.
func TestPartitionKey_IsNotCheckedForCollectionOperations(t *testing.T) {
	h := startHarness(t, nil)

	for name, key := range map[string]string{"missing": "", "invalid": "a\x7fb", "of another shard": "a", "of this shard": shard0Key} {
		for _, operationType := range []string{"2", "3"} {
			reply := h.request(keyRequest(operationType, 0, key))
			if got := reply.Header.Get(StatusHeader); got != "501" {
				t.Errorf("type %s with a partition key that is %s = %s, want 501", operationType, name, got)
			}
		}
	}
}

// The object is its bucket and file name. Requests for one object with different
// partition keys arrive on different shards and must still meet in the queue of one
// worker, which is what keeps them from overlapping. The workers do not run here, so
// the requests stay where the callback has put them.
func TestPartitionKey_DoesNotChooseTheWorker(t *testing.T) {
	h := newHarness(t, func(cfg *configurations.Config) {
		cfg.ShardCount = 10
		cfg.Db.WorkerCount = 8
		cfg.Db.WorkerQueueSize = 16
	})

	for _, vector := range shardVectors {
		h.server.handleShardOperation(vector.mod10, keyRequest("0", 0, vector.key))
	}

	queue := h.server.queues[workerIndex("bucket", "file", 8)]
	if len(queue) != len(shardVectors) {
		t.Errorf("the queue of the worker of the object has %d of the %d requests for it", len(queue), len(shardVectors))
	}
}
