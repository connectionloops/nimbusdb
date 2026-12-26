package cache

import (
	"strconv"
	"testing"
)

// benchKeys returns this many different keys.
func benchKeys(count int) []Key {
	keys := make([]Key, count)
	for i := range keys {
		keys[i] = Key{Bucket: "bucket", Name: "visits/" + strconv.Itoa(i)}
	}
	return keys
}

// benchCache returns a cache of byte slices with room for about this many values of 1 KiB.
func benchCache(entries int) *Cache[[]byte] {
	return New(int64(entries)*(1024+entryOverhead+20), func(value []byte) int { return len(value) })
}

func BenchmarkGetHit(b *testing.B) {
	keys, value := benchKeys(1024), make([]byte, 1024)
	c := benchCache(2048)
	for _, key := range keys {
		c.Set(key, value)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		if _, ok := c.Get(keys[i%len(keys)]); !ok {
			b.Fatal("miss")
		}
	}
}

func BenchmarkGetMiss(b *testing.B) {
	keys, value := benchKeys(2048), make([]byte, 1024)
	c := benchCache(2048)
	for _, key := range keys[:1024] {
		c.Set(key, value)
	}
	missing := keys[1024:]
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		if _, ok := c.Get(missing[i%len(missing)]); ok {
			b.Fatal("hit")
		}
	}
}

// Every Set adds a key the cache does not have while it is full, so every Set evicts.
func BenchmarkSetWithEviction(b *testing.B) {
	keys, value := benchKeys(4096), make([]byte, 1024)
	c := benchCache(1024)
	for _, key := range keys {
		c.Set(key, value)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		c.Set(keys[i%len(keys)], value)
	}
}

// Nine reads for one write on all processors, as a worst case for the single mutex.
func BenchmarkParallel(b *testing.B) {
	keys, value := benchKeys(4096), make([]byte, 1024)
	c := benchCache(2048)
	for _, key := range keys {
		c.Set(key, value)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			key := keys[(i*7)%len(keys)]
			if i%10 == 0 {
				c.Set(key, value)
			} else {
				c.Get(key)
			}
		}
	})
}
