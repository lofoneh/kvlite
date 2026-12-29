// internal/store/store.go
package store

import (
	"hash/maphash"
	"iter"
	"maps"
	"sync"
	"time"
)

// numBuckets must be a power of two
const numBuckets = 1024

// Store implements a thread-safe in-memory key-value store with TTL support.
//
// Keys are spread over a fixed number of buckets by their hash. A key always
// stays in the same bucket, which is what lets Scan continue where it left off
// although the store changes between calls.
type Store struct {
	// ExtraPerKey is memory that is needed elsewhere for each key, and counted
	// in Memory. Set it before using the store.
	ExtraPerKey int64

	mu      sync.RWMutex
	seed    maphash.Seed
	buckets [numBuckets]bucket
	memory  int64  // of all entries, including expired ones
	clock   uint32 // counts uses of entries, to know which were used last
}

type bucket struct {
	entries  map[string]*Entry // nil until first used
	peak     int               // most entries since the map was created
	expiring expiryHeap        // the entries that have a TTL
}

// New creates a new Store instance
func New() *Store {
	return &Store{seed: maphash.MakeSeed()}
}

func (s *Store) bucket(key string) *bucket {
	return &s.buckets[maphash.String(s.seed, key)%numBuckets]
}

// put adds or replaces an entry. The caller must hold the write lock.
func (s *Store) put(key string, entry *Entry) {
	b := s.bucket(key)
	old, replaced := b.entries[key]
	if replaced {
		s.memory -= s.size(key, old)
	} else if b.entries == nil {
		b.entries = make(map[string]*Entry)
	}
	b.entries[key] = entry
	b.peak = max(b.peak, len(b.entries))
	s.memory += s.size(key, entry)
	s.use(entry)

	switch had, has := replaced && old.ExpiresAt != 0, entry.ExpiresAt != 0; {
	case had && has:
		b.expiring.settle(int(old.position), KeyEntry{key, entry})
	case had:
		b.expiring.remove(int(old.position))
	case has:
		b.expiring.add(KeyEntry{key, entry})
	}
}

// remove deletes an entry. The caller must hold the write lock.
func (s *Store) remove(b *bucket, key string, entry *Entry) {
	delete(b.entries, key)
	s.memory -= s.size(key, entry)
	if entry.ExpiresAt != 0 {
		b.expiring.remove(int(entry.position))
	}

	// Maps keep their memory when entries are deleted, so replace one that is
	// much too large
	if b.peak >= 64 && len(b.entries) < b.peak/2 {
		smaller := make(map[string]*Entry, len(b.entries))
		maps.Copy(smaller, b.entries)
		b.entries, b.peak = smaller, len(smaller)
	}
}

// use notes that an entry was used just now. The caller must hold the write lock.
func (s *Store) use(entry *Entry) {
	s.clock++
	entry.lastUsed = s.clock
}

// live iterates over all non-expired entries. The caller must hold the lock.
func (s *Store) live() iter.Seq2[string, *Entry] {
	return func(yield func(string, *Entry) bool) {
		now := time.Now().UnixNano()
		for i := range s.buckets {
			for key, entry := range s.buckets[i].entries {
				if !entry.expiredAt(now) && !yield(key, entry) {
					return
				}
			}
		}
	}
}

// Set stores a key-value pair without TTL
func (s *Store) Set(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(key, NewEntry(value))
}

// SetWithExpiry stores a key-value pair that expires at expiresAt
// (Unix nanoseconds, 0 means no expiration)
func (s *Store) SetWithExpiry(key, value string, expiresAt int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(key, &Entry{Value: value, ExpiresAt: expiresAt})
}

// SetMany stores several entries. Others see either all of them or none.
func (s *Store) SetMany(entries []KeyEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		s.put(e.Key, e.Entry)
	}
}

// GetMany returns the entries of several keys at the same moment. They are nil
// for keys that do not exist.
func (s *Store) GetMany(keys []string) []*Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make([]*Entry, len(keys))
	for i, key := range keys {
		if entry, ok := s.bucket(key).entries[key]; ok && !entry.IsExpired() {
			s.use(entry)
			entries[i] = entry
		}
	}
	return entries
}

// SetExpiry changes when a key expires (Unix nanoseconds, 0 means never), even
// if it has expired already. It does nothing if the key isn't there.
func (s *Store) SetExpiry(key string, expiresAt int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.bucket(key).entries[key]; ok {
		s.put(key, &Entry{Value: entry.Value, ExpiresAt: expiresAt})
	}
}

// Get retrieves a value by key (with lazy expiration)
// Returns the value and true if found and not expired, empty string and false otherwise
func (s *Store) Get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b := s.bucket(key)
	entry, ok := b.entries[key]
	if !ok {
		return "", false
	}

	// Lazy expiration: delete if expired
	if entry.IsExpired() {
		s.remove(b, key, entry)
		return "", false
	}

	s.use(entry)
	return entry.Value, true
}

// GetEntry retrieves the full entry (including TTL info). Unlike Get, this
// doesn't count as using it.
func (s *Store) GetEntry(key string) (*Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, ok := s.bucket(key).entries[key]
	if !ok || entry.IsExpired() {
		return nil, false
	}
	return entry, true
}

// Delete removes a key-value pair
// Returns true if the key existed, false otherwise
func (s *Store) Delete(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delete(key)
}

func (s *Store) delete(key string) bool {
	b := s.bucket(key)
	entry, ok := b.entries[key]
	if ok {
		s.remove(b, key, entry)
	}
	return ok
}

// DeleteMany removes several keys. Others see either all of them or none.
func (s *Store) DeleteMany(keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		s.delete(key)
	}
}

// TTL returns the remaining time to live for a key
// Returns 0 if no TTL or key doesn't exist
func (s *Store) TTL(key string) time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, ok := s.bucket(key).entries[key]
	if !ok || entry.IsExpired() {
		return 0
	}

	return entry.TTL()
}

// Len returns the number of non-expired keys in the store
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now, count := time.Now().UnixNano(), 0
	for i := range s.buckets {
		count += len(s.buckets[i].entries) - s.buckets[i].expiring.expired(now, 0)
	}
	return count
}

// Clear removes all keys from the store
func (s *Store) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.buckets[:])
	s.memory = 0
}

// Range iterates over all non-expired key-value pairs
// The function f should return true to continue iteration, false to stop
func (s *Store) Range(f func(key, value string) bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for key, entry := range s.live() {
		if !f(key, entry.Value) {
			break
		}
	}
}

// KeyEntry is a key with its entry
type KeyEntry struct {
	Key   string
	Entry *Entry
}

// Entries returns all non-expired keys and entries at this moment. Only
// pointers are copied, so it's quick, and since entries are never modified the
// result stays valid without holding any lock.
func (s *Store) Entries() []KeyEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	size := 0
	for i := range s.buckets {
		size += len(s.buckets[i].entries)
	}
	entries := make([]KeyEntry, 0, size)
	for key, entry := range s.live() {
		entries = append(entries, KeyEntry{key, entry})
	}
	return entries
}

// Keys returns all non-expired keys matching the pattern
// Pattern supports glob-style matching: * matches any sequence, ? matches single char
func (s *Store) Keys(pattern string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var keys []string
	for key := range s.live() {
		if matchPattern(pattern, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// matchPattern performs glob-style pattern matching
// Supports: * (matches any sequence), ? (matches single char)
func matchPattern(pattern, str string) bool {
	// Fast path: match all
	if pattern == "*" {
		return true
	}

	// Fast path: exact match
	if pattern == str {
		return true
	}

	return globMatch(pattern, str)
}

// globMatch matches str against pattern in O(len(pattern) * len(str)) time.
//
// On a mismatch it only ever goes back to the most recent star and lets that
// star take one more character. Earlier stars never need revisiting, because
// they already matched the shortest prefix they could. Trying every star (as a
// recursive matcher does) is exponential, and this runs under the store lock.
func globMatch(pattern, str string) bool {
	p, s := 0, 0
	star, starStr := -1, 0 // last star seen, and where its match ends in str

	for s < len(str) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, starStr = p, s
			p++
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == str[s]):
			p++
			s++
		case star >= 0:
			starStr++
			p, s = star+1, starStr
		default:
			return false
		}
	}

	// Only stars can match the empty remainder
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// Scan returns some of the keys matching pattern, and the cursor for the next
// call. Start with cursor 0, and continue until the returned cursor is 0.
//
// Every key that exists from the first call to the last is returned exactly
// once, even if others are added or removed in between. Each call looks at
// count keys, or a few more, because it always finishes a bucket. It can
// return fewer, even none, if they don't match the pattern.
func (s *Store) Scan(cursor int, pattern string, count int) (int, []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var keys []string
	if cursor < 0 {
		return 0, keys
	}
	for seen := 0; cursor < numBuckets; cursor++ {
		if seen >= max(count, 1) {
			return cursor, keys
		}
		for key, entry := range s.buckets[cursor].entries {
			seen++
			if !entry.IsExpired() && matchPattern(pattern, key) {
				keys = append(keys, key)
			}
		}
	}
	return 0, keys
}
