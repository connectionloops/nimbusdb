package cache

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
)

// costOf is what an entry with this key and a value of this size counts.
func costOf(key Key, size int) int64 {
	return int64(len(key.Bucket) + len(key.Name) + size + entryOverhead)
}

// key returns a key in bucket "b" with a name of one character, so that all entries
// of a test cost the same.
func key(name string) Key {
	return Key{Bucket: "b", Name: name}
}

// newCache returns a cache of strings with room for exactly this many entries with
// one-character names and values of 100 bytes. The budget is lowered after New, so
// that a handful of entries fill the cache although one entry may only take an
// eighth of a budget.
func newCache(entries int) *Cache[string] {
	c := New(int64(largestShare*entries)*costOf(key("x"), 100), func(value string) int { return len(value) })
	c.budget /= largestShare
	return c
}

// value returns a value of 100 bytes that starts with the given text.
func value(text string) string {
	return text + strings.Repeat(".", 100-len(text))
}

// names returns the names of all entries from the oldest to the newest.
func names(c *Cache[string]) string {
	var list []string
	for e := c.oldest; e != nil; e = e.newer {
		list = append(list, e.key.Name)
	}
	return strings.Join(list, "")
}

func TestGetSetDelete(t *testing.T) {
	c := newCache(4)
	if got, ok := c.Get(key("a")); ok || got != "" {
		t.Fatalf("Get on an empty cache = %q, %t", got, ok)
	}
	if !c.Set(key("a"), value("first")) {
		t.Fatal("Set did not store a value that fits")
	}
	if got, ok := c.Get(key("a")); !ok || got != value("first") {
		t.Fatalf("Get after Set = %q, %t", got, ok)
	}

	c.Set(key("a"), value("second"))
	if got, _ := c.Get(key("a")); got != value("second") {
		t.Errorf("Get after a second Set = %q, want the new value", got)
	}

	c.Delete(key("a"))
	c.Delete(key("a")) // deleting what is not there is fine
	if _, ok := c.Get(key("a")); ok {
		t.Error("Get found a deleted value")
	}
	want := Stats{Hits: 2, Misses: 2}
	if got := c.Stats(); got != want {
		t.Errorf("Stats = %+v, want %+v", got, want)
	}
}

// The bucket is part of the key: the same name in two buckets is two values.
func TestKeysWithTheSameNameInTwoBucketsAreDifferent(t *testing.T) {
	c := newCache(4)
	c.Set(Key{Bucket: "one", Name: "n"}, "in one")
	c.Set(Key{Bucket: "two", Name: "n"}, "in two")

	if got, _ := c.Get(Key{Bucket: "one", Name: "n"}); got != "in one" {
		t.Errorf("value in bucket one = %q", got)
	}
	if got, _ := c.Get(Key{Bucket: "two", Name: "n"}); got != "in two" {
		t.Errorf("value in bucket two = %q", got)
	}
}

func TestBytesFollowTheEntries(t *testing.T) {
	c := New(1<<20, func(value string) int { return len(value) })
	first, second := Key{Bucket: "bucket", Name: "first"}, Key{Bucket: "bucket", Name: "second"}

	c.Set(first, "12345")
	c.Set(second, "1234567890")
	if got, want := c.Stats().Bytes, costOf(first, 5)+costOf(second, 10); got != want {
		t.Errorf("Bytes after two Sets = %d, want %d", got, want)
	}
	c.Set(first, "123456789012345678901234567890")
	if got, want := c.Stats().Bytes, costOf(first, 30)+costOf(second, 10); got != want {
		t.Errorf("Bytes after a larger value = %d, want %d", got, want)
	}
	c.Delete(first)
	if got := c.Stats(); got.Bytes != costOf(second, 10) || got.Entries != 1 {
		t.Errorf("Stats after Delete = %+v, want the bytes of the second entry only", got)
	}
}

// Without reads the oldest entry goes first.
func TestEviction_OldestGoesFirst(t *testing.T) {
	c := newCache(3)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		c.Set(key(name), value(name))
	}
	if got := names(c); got != "cde" {
		t.Errorf("entries = %q, want cde", got)
	}
	if got := c.Stats(); got.Evictions != 2 || got.Entries != 3 || got.Bytes != 3*costOf(key("x"), 100) {
		t.Errorf("Stats = %+v, want 2 evictions and 3 entries", got)
	}
}

// An entry that was read gets a second chance: the hand clears its flag and goes on.
// This is the example of the SIEVE paper in small.
func TestEviction_ReadEntriesGetASecondChance(t *testing.T) {
	c := newCache(3)
	for _, name := range []string{"a", "b", "c"} {
		c.Set(key(name), value(name))
	}
	c.Get(key("a"))
	c.Get(key("b"))

	// The hand passes a and b, clears their flags and removes c. It then stands behind
	// the newest entry, so the next eviction starts at the oldest again.
	c.Set(key("d"), value("d"))
	if got := names(c); got != "abd" {
		t.Fatalf("entries after the first eviction = %q, want abd", got)
	}
	// a has lost its flag and goes; b is read again and stays once more.
	c.Get(key("b"))
	c.Set(key("e"), value("e"))
	if got := names(c); got != "bde" {
		t.Fatalf("entries after the second eviction = %q, want bde", got)
	}
	// The hand stands at b: b loses its flag, d goes.
	c.Set(key("f"), value("f"))
	if got := names(c); got != "bef" {
		t.Fatalf("entries after the third eviction = %q, want bef", got)
	}
}

// Deleting the entry under the hand must not leave the hand on a removed entry.
func TestEviction_AfterDeletingTheEntryUnderTheHand(t *testing.T) {
	c := newCache(3)
	for _, name := range []string{"a", "b", "c"} {
		c.Set(key(name), value(name))
	}
	c.Get(key("a"))
	c.Set(key("d"), value("d")) // a keeps its place, b goes, the hand is at c
	if got := names(c); got != "acd" {
		t.Fatalf("entries = %q, want acd", got)
	}

	c.Delete(key("c")) // the hand moves on to d
	c.Set(key("e"), value("e"))
	c.Set(key("f"), value("f")) // one too many: d goes, not a
	if got := names(c); got != "aef" {
		t.Errorf("entries = %q, want aef", got)
	}
}

// A large value makes room by evicting several entries.
func TestEviction_UntilTheBudgetHolds(t *testing.T) {
	c := New(10*costOf(key("x"), 100), func(value string) int { return len(value) })
	for i := range 10 {
		c.Set(key(fmt.Sprint(i)), value("v"))
	}
	// As large as one entry may be: an eighth of the budget
	large := strings.Repeat("L", int(c.largest-costOf(key("L"), 0)))
	if !c.Set(key("L"), large) {
		t.Fatal("a value of exactly an eighth of the budget was not stored")
	}
	if got := c.Stats(); got.Bytes > c.budget || got.Evictions != 2 {
		t.Errorf("Stats = %+v, want 2 evictions and at most %d bytes", got, c.budget)
	}
	// Making an entry larger evicts too
	for i := range 10 {
		c.Set(key(fmt.Sprint(i)), value("v"))
	}
	if got := c.Stats(); got.Bytes > c.budget {
		t.Errorf("Bytes = %d after replacing values, budget is %d", got.Bytes, c.budget)
	}
}

// A value over an eighth of the budget is not stored, and it must not leave the old
// value of its key behind: a reader would get something that was replaced.
func TestSet_TooLargeRemovesTheOldValue(t *testing.T) {
	c := newCache(16)
	c.Set(key("a"), value("old"))

	tooLarge := strings.Repeat("L", int(c.largest-costOf(key("a"), 0))+1)
	if c.Set(key("a"), tooLarge) {
		t.Fatal("a value over an eighth of the budget was stored")
	}
	if got, ok := c.Get(key("a")); ok {
		t.Errorf("Get = %q after a Set that could not store, want nothing", got)
	}
	if c.Set(key("new"), tooLarge) {
		t.Error("a value over an eighth of the budget was stored under a new key")
	}
	if got := c.Stats(); got.Entries != 0 || got.Bytes != 0 {
		t.Errorf("Stats = %+v, want an empty cache", got)
	}
}

// With a budget of zero the cache is off.
func TestBudgetOfZeroStoresNothing(t *testing.T) {
	c := New(0, func(value string) int { return len(value) })
	if c.Set(key("a"), "") {
		t.Error("a cache without a budget stored a value")
	}
	if _, ok := c.Get(key("a")); ok {
		t.Error("a cache without a budget returned a value")
	}
}

// Under the race detector this shows that all methods can be called concurrently,
// and the budget must hold whatever the order was.
func TestConcurrentUse(t *testing.T) {
	c := newCache(50)
	var group sync.WaitGroup
	for worker := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			random := rand.New(rand.NewPCG(uint64(worker), 1))
			for range 5000 {
				name := key(fmt.Sprint(random.IntN(200)))
				switch random.IntN(4) {
				case 0:
					c.Set(name, value(name.Name))
				case 1:
					c.Delete(name)
				default:
					if got, ok := c.Get(name); ok && got != value(name.Name) {
						t.Errorf("Get(%q) = %q", name.Name, got)
					}
				}
			}
		}()
	}
	group.Wait()

	// The list, the map and the counters must still describe the same entries
	listed, cost := 0, int64(0)
	for e := c.oldest; e != nil; e = e.newer {
		listed++
		cost += e.cost
	}
	stats := c.Stats()
	if stats.Bytes > c.budget || stats.Bytes != cost || stats.Entries != listed || len(c.entries) != listed {
		t.Errorf("Stats = %+v, the list has %d entries of %d bytes, the map %d, the budget is %d",
			stats, listed, cost, len(c.entries), c.budget)
	}
}

// When every entry was read, the hand goes round once, clears all flags and removes
// the entry it started with.
func TestEviction_AllEntriesWereRead(t *testing.T) {
	c := newCache(3)
	for _, name := range []string{"a", "b", "c"} {
		c.Set(key(name), value(name))
		c.Get(key(name))
	}
	c.Set(key("d"), value("d"))
	if got := names(c); got != "bcd" {
		t.Errorf("entries = %q, want bcd", got)
	}
}
