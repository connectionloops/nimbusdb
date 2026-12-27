package db

import "github.com/cespare/xxhash/v2"

// ShardOf returns the shard of an object. This is the rule that clients and every
// server implementation share (see devdocs/api.md):
//
//	shard id = XXH64(key, seed 0) mod shard count
//
// The hash is taken over the bytes of the normalised key, that is the partitionKey
// header without its one optional leading slash, so that both spellings of a key are
// on the same shard. The bucket is not part of it. The hash is an unsigned 64-bit
// number: with signed arithmetic the result is wrong, or negative, for every key
// whose hash has the top bit set.
//
// params:
//   - key: The normalised partition key
//   - shardCount: The number of shards, at least 1
//
// return:
//   - uint64: The shard id, from 0 to shardCount - 1
func ShardOf(key string, shardCount uint64) uint64 {
	return xxhash.Sum64String(key) % shardCount
}
