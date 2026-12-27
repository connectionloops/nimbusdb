package db

import (
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
)

// uncacheableBits is the number of bits in the set of uncacheable keys: 1 MiB of memory.
const uncacheableBits = 8 << 20

// uncacheableKeys remembers the keys whose point object must never be cached again by
// this process. A key gets in when a write to it ended without a definite answer from
// the object store: such a write may still arrive there at any later time and change
// the object behind the back of the cache.
//
// It is a bitmap of fixed size indexed by a hash of bucket and key, so it never grows
// and nothing ever leaves it. Two keys can share a bit; the only cost is that the
// other key is not cached either. With one million marked keys about every ninth
// other key is affected, which is far more marks than a healthy storage ever causes.
//
// Workers of different keys can touch the same word, so the bits are set atomically.
type uncacheableKeys struct {
	// words holds the bits, 64 in each element.
	words []atomic.Uint64
}

// newUncacheableKeys returns an empty set.
func newUncacheableKeys() *uncacheableKeys {
	return &uncacheableKeys{words: make([]atomic.Uint64, uncacheableBits/64)}
}

// mark adds a key to the set. It cannot be taken out again.
//
// params:
//   - bucketName: The bucket of the key
//   - key: The normalised partition key
//
// return:
//   - bool: True if the bit of the key was not set before
func (u *uncacheableKeys) mark(bucketName, key string) bool {
	word, mask := bitOf(bucketName, key)
	return u.words[word].Or(mask)&mask == 0
}

// has reports whether a key is in the set, or shares its bit with a key that is.
func (u *uncacheableKeys) has(bucketName, key string) bool {
	word, mask := bitOf(bucketName, key)
	return u.words[word].Load()&mask != 0
}

// bitOf returns where the bit of a key is: the index of its word and the bit in it.
// The hash is XXH64 over bucket, a zero byte and key. The zero byte cannot occur in
// either name, so ("ab","c") and ("a","bc") get different bits.
func bitOf(bucketName, key string) (word int, mask uint64) {
	var hash xxhash.Digest
	hash.Reset()
	_, _ = hash.WriteString(bucketName)
	_, _ = hash.Write([]byte{0})
	_, _ = hash.WriteString(key)
	bit := hash.Sum64() % uncacheableBits
	return int(bit / 64), 1 << (bit % 64)
}
