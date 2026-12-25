package db

import "github.com/cespare/xxhash/v2"

// ShardOf returns the shard a partition key belongs to. This is the rule that clients
// and every server implementation share (see devdocs/api.md):
//
//	shard id = XXH64(partition key, seed 0) mod shard count
//
// The hash is taken over the bytes of the key as they were sent, and it is an
// unsigned 64-bit number. With signed arithmetic the result is wrong, or negative,
// for every key whose hash has the top bit set.
//
// params:
//   - partitionKey: The value of the partitionKey header
//   - shardCount: The number of shards, at least 1
//
// return:
//   - uint64: The shard id, from 0 to shardCount - 1
func ShardOf(partitionKey string, shardCount uint64) uint64 {
	return xxhash.Sum64String(partitionKey) % shardCount
}
