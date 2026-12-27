// Package cache holds values in memory within a budget of bytes.
//
// It is one small type instead of a library because NimbusDb needs two things most
// libraries do not promise: a change is visible to the next call at once, and nothing
// is ever dropped or delayed behind the caller's back. A cache that may still return a
// value after it was deleted would let a read miss a write.
package cache

import "sync"

// entryOverhead is what an entry costs besides its key and its value: the map slot,
// the entry itself with its pointers, and the headers of the strings and of the
// value. It is an estimate; being exact to the byte is not worth the code.
const entryOverhead = 150

// largestShare limits one entry to this fraction of the budget, so that a few huge
// values cannot push everything else out.
const largestShare = 8

// Key names a cached value: the bucket and the normalised partition key. The bucket
// is part of it because the same partition key in two buckets is two different objects.
type Key struct {
	// Bucket is the name of the bucket.
	Bucket string
	// Name is the normalised partition key.
	Name string
}

// Stats are the counters of a Cache since it was created, and its current size.
type Stats struct {
	// Hits counts the calls of Get that found a value.
	Hits uint64
	// Misses counts the calls of Get that found none.
	Misses uint64
	// Evictions counts the entries that were removed to make room.
	Evictions uint64
	// Bytes is what the entries cost at the moment, at most the budget.
	Bytes int64
	// Entries is the number of entries at the moment.
	Entries int
}

// entry is one cached value and its place in the eviction order.
type entry[V any] struct {
	key   Key
	value V
	// cost is what the entry counts towards the budget.
	cost int64
	// visited is set by Get and cleared when the hand passes the entry.
	visited bool
	// newer and older link the entries in the order in which they were added.
	newer, older *entry[V]
}

// Cache holds values of one type within a budget of bytes. All methods may be called
// from several goroutines; one mutex guards everything, which is cheap because no
// method does more than a map lookup and a few pointer changes while it holds it.
//
// Eviction follows SIEVE (Zhang and others, NSDI 2024): entries stay in the order in
// which they were added, a hand walks from the oldest towards the newest, gives every
// entry that was read since its last visit a second chance, and removes the first one
// that was not. Reading only sets a flag, so a hit moves nothing.
type Cache[V any] struct {
	// budget is the most the entries may cost together.
	budget int64
	// largest is the most one entry may cost.
	largest int64
	// sizeOf returns the size of a value in bytes.
	sizeOf func(V) int

	// mu guards the fields below.
	mu sync.Mutex
	// entries finds an entry by its key.
	entries map[Key]*entry[V]
	// newest and oldest are the ends of the list of entries.
	newest, oldest *entry[V]
	// hand is the entry the next eviction looks at first, nil for "start at the oldest".
	hand *entry[V]
	// stats holds the counters and the current size.
	stats Stats
}

// New creates a cache.
//
// params:
//   - budget: The most the entries may cost together, in bytes. With 0 nothing is
//     ever cached, which is how a cache is switched off.
//   - sizeOf: Returns the size of a value in bytes
//
// return:
//   - *Cache[V]: The empty cache
func New[V any](budget int64, sizeOf func(V) int) *Cache[V] {
	return &Cache[V]{budget: budget, largest: budget / largestShare, sizeOf: sizeOf, entries: make(map[Key]*entry[V])}
}

// Get returns the value of a key.
//
// params:
//   - key: The key
//
// return:
//   - V: The value, or the zero value if there is none
//   - bool: Whether there is a value
func (c *Cache[V]) Get(key Key) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	found, ok := c.entries[key]
	if !ok {
		c.stats.Misses++
		var none V
		return none, false
	}
	c.stats.Hits++
	found.visited = true
	return found.value, true
}

// Set stores the value of a key and replaces the one it had. Other entries are
// evicted until there is room for it. A value that would take more than an eighth of the
// budget is not stored; the key then has no value at all, never its old one.
//
// params:
//   - key: The key
//   - value: The value. The cache keeps it as it is, so the caller must not change it later.
//
// return:
//   - bool: Whether the value was stored
func (c *Cache[V]) Set(key Key, value V) bool {
	cost := int64(len(key.Bucket)) + int64(len(key.Name)) + int64(c.sizeOf(value)) + entryOverhead

	c.mu.Lock()
	defer c.mu.Unlock()

	// A value that is replaced counts as new: it goes to the newest end of the list.
	c.remove(c.entries[key])
	if cost > c.largest {
		return false
	}
	// Room is made before the entry is added, so that it cannot be evicted for itself.
	// There is always an entry to evict here: the new one fits into the budget alone.
	for c.stats.Bytes+cost > c.budget {
		c.evict()
	}
	c.add(&entry[V]{key: key, value: value, cost: cost})
	return true
}

// Delete removes the value of a key, if it has one.
//
// params:
//   - key: The key
func (c *Cache[V]) Delete(key Key) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(c.entries[key])
}

// Stats returns the counters and the current size.
//
// return:
//   - Stats: A copy of the counters
func (c *Cache[V]) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

// add puts a new entry at the newest end of the list. The caller holds the mutex.
func (c *Cache[V]) add(added *entry[V]) {
	added.older = c.newest
	if c.newest != nil {
		c.newest.newer = added
	}
	c.newest = added
	if c.oldest == nil {
		c.oldest = added
	}
	c.entries[added.key] = added
	c.stats.Bytes += added.cost
	c.stats.Entries++
}

// remove takes an entry out of the list and the map. Nil is allowed and does nothing.
// The caller holds the mutex.
func (c *Cache[V]) remove(removed *entry[V]) {
	if removed == nil {
		return
	}
	// The hand must not keep pointing at an entry that is gone
	if c.hand == removed {
		c.hand = removed.newer
	}
	if removed.newer != nil {
		removed.newer.older = removed.older
	} else {
		c.newest = removed.older
	}
	if removed.older != nil {
		removed.older.newer = removed.newer
	} else {
		c.oldest = removed.newer
	}
	delete(c.entries, removed.key)
	c.stats.Bytes -= removed.cost
	c.stats.Entries--
}

// evict removes one entry: the first one from the hand towards the newest that was
// not read since the hand last passed it. Entries that were read lose their flag and
// stay. Behind the newest entry the hand starts again at the oldest.
// The caller holds the mutex and has made sure that there is an entry.
func (c *Cache[V]) evict() {
	candidate := c.hand
	if candidate == nil {
		candidate = c.oldest
	}
	for candidate.visited {
		candidate.visited = false
		candidate = candidate.newer
		if candidate == nil {
			candidate = c.oldest
		}
	}
	c.hand = candidate.newer
	c.remove(candidate)
	c.stats.Evictions++
}
