package harness

import (
	"fmt"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/nats-io/nats.go"
)

// ShardVector is one line of the table of test vectors in the documentation.
type ShardVector struct {
	// Key is the partition key.
	Key string
	// Hash is its XXH64 with seed 0.
	Hash uint64
	// Mod16, Mod10 and Mod256 are the shards with that many shards.
	Mod16, Mod10, Mod256 int
}

// ShardVectors were made with the reference library of xxHash, written in C. Tests of the shard use these numbers and not
// ShardOf, so that a mistake in ShardOf cannot hide the same mistake in the server.
var ShardVectors = []ShardVector{
	{"a", 0xd24ec4f1a98c6e5b, 11, 5, 91},
	{"42", 0x6de6f5d076d742b9, 9, 1, 185},
	{"tenant-7", 0xbbca4da734d085ff, 15, 1, 255},
	{"tenant-8", 0x3184859a4d8f6dbc, 12, 0, 188},
	{"visits/42", 0x5cf1f2e7cf359361, 1, 5, 97},
	{"visits/43", 0x1c1c9f7da1f459b1, 1, 1, 177},
	{"Z\u00fcrich", 0x85f1debcbb1a8279, 9, 3, 121},
	{"東京", 0x954cd0c831e41454, 4, 4, 84},
	{"3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90", 0x8cb4d84f6624c81a, 10, 4, 26},
	{"customers/3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90/orders/2026-12-24/000042", 0xac1db7229685b76c, 12, 2, 108},
}

// ShardOf calculates the shard of an object, as every client has to.
//
// params:
//   - key: The partition key, with or without its one optional leading slash. It need not be valid.
//   - shards: The shard count of the server.
//
// return:
//   - int: The shard id.
func ShardOf(key string, shards int) int {
	return int(xxhash.Sum64String(strings.TrimPrefix(key, "/")) % uint64(shards))
}

// KeyOn returns a key of the test that belongs to a shard.
//
// params:
//   - shard: The shard id, which must exist.
//   - name: The start of the key. Different names give different keys.
//
// return:
//   - string: The key, always the same for the same arguments.
func (db *DB) KeyOn(shard int, name string) string {
	for number := 0; ; number++ {
		if key := fmt.Sprintf("%s-%d", name, number); ShardOf(db.Key(key), db.Shards) == shard {
			return key
		}
	}
}

// keyShard returns the shard of a request: that of its first partitionKey header. A request without that header goes where
// it would go with it, so that nothing else is wrong with it.
func (db *DB) keyShard(msg *nats.Msg, key string) int {
	if values := msg.Header["partitionKey"]; len(values) > 0 {
		key = values[0]
	}
	return ShardOf(key, db.Shards)
}

// OnShard sends the request to this shard, whether or not the key belongs there.
//
// params:
//   - shard: The shard id. It need not exist.
//
// return:
//   - Option: The change to apply to the request.
func OnShard(shard int) Option {
	return func(db *DB, msg *nats.Msg) { msg.Subject = db.ShardSubject(shard) }
}

// OnWrongShard sends the request to the shard after the one that the key belongs to.
//
// return:
//   - Option: The change to apply to the request.
func OnWrongShard() Option {
	return func(db *DB, msg *nats.Msg) { msg.Subject = db.ShardSubject((db.keyShard(msg, "") + 1) % db.Shards) }
}
