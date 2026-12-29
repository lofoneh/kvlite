// internal/store/memory.go
package store

import (
	"math/rand/v2"
	"time"
)

const (
	// entryOverhead is the memory of an entry besides its key and value: the
	// Entry itself, and on average its slot in a map that is partly empty
	entryOverhead = 80

	// expiryOverhead is what an entry with a TTL needs in an expiryHeap, which
	// also has some free space
	expiryOverhead = 32

	// evictionSample is how many entries are compared to find one that hasn't
	// been used for long. Keeping all of them in order would cost more memory and
	// make every read slower, and the result is hardly better.
	evictionSample = 10
)

// size estimates how much memory an entry uses
func (s *Store) size(key string, entry *Entry) int64 {
	size := entryOverhead + s.ExtraPerKey + allocated(len(key)) + allocated(len(entry.Value))
	if entry.ExpiresAt != 0 {
		size += expiryOverhead
	}
	return size
}

// allocated estimates how much memory Go reserves for n bytes. It has blocks of
// certain sizes, which are up to an eighth larger than needed.
func allocated(n int) int64 {
	return int64(n+n/16+15) &^ 15
}

// Memory estimates how much memory all entries use
func (s *Store) Memory() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.memory
}

// MakeRoom prepares for storing entries, so that all entries together use no
// more than limit bytes afterwards. If evict is set, it removes others that
// haven't been used for long, and returns them. ok is false if there isn't
// enough room. Then nothing is removed.
func (s *Store) MakeRoom(entries []KeyEntry, limit int64, evict bool) (evicted []KeyEntry, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	most := s.memory
	for _, e := range entries {
		most += s.size(e.Key, e.Entry)
	}
	if most <= limit {
		return nil, true
	}

	var total, before int64 // memory of these keys after and before the change
	sizes := make(map[string]int64, len(entries))
	for _, e := range entries {
		previous, seen := sizes[e.Key] // a key can be given twice
		if old, ok := s.bucket(e.Key).entries[e.Key]; ok && !seen {
			before += s.size(e.Key, old)
		}
		sizes[e.Key] = s.size(e.Key, e.Entry)
		total += sizes[e.Key] - previous
	}

	excess := s.memory - before + total - limit
	if excess <= 0 || total <= before {
		return nil, true
	}
	if !evict || total > limit {
		return nil, false
	}
	return s.evict(excess, sizes), true
}

// Evict removes entries that haven't been used for long, at least n bytes in
// total, and returns them.
func (s *Store) Evict(n int64) []KeyEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evict(n, nil)
}

func (s *Store) evict(n int64, keep map[string]int64) []KeyEntry {
	var evicted []KeyEntry
	for n > 0 {
		key, entry := s.leastUsed(keep)
		if entry == nil {
			break
		}
		s.remove(s.bucket(key), key, entry)
		evicted = append(evicted, KeyEntry{key, entry})
		n -= s.size(key, entry)
	}
	return evicted
}

// leastUsed picks some entries at random, and returns the one whose last use is
// longest ago. Expired ones come first. It returns nil if there are no entries
// besides those to keep.
func (s *Store) leastUsed(keep map[string]int64) (oldestKey string, oldest *Entry) {
	// Hashing already puts keys into random buckets, so neighbours are as good
	// as a random choice
	first, seen, now := rand.IntN(numBuckets), 0, time.Now().UnixNano()
	for i := range numBuckets {
		b := &s.buckets[(first+i)%numBuckets]
		if e, expired := b.expiring.first(now); expired {
			if _, ok := keep[e.Key]; !ok {
				return e.Key, e.Entry
			}
		}
		for key, entry := range b.entries {
			// Comparing how long ago it was still works after the clock overflows
			if oldest == nil || s.clock-entry.lastUsed > s.clock-oldest.lastUsed {
				if _, ok := keep[key]; ok {
					continue
				}
				oldestKey, oldest = key, entry
			}
			if seen++; seen == evictionSample {
				return oldestKey, oldest
			}
		}
	}
	return oldestKey, oldest
}
