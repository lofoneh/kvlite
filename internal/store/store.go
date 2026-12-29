// internal/store/store.go
package store

import (
	"sync"
	"time"
)

// Store implements a thread-safe in-memory key-value store with TTL support
type Store struct {
	mu   sync.RWMutex
	data map[string]*Entry
}

// New creates a new Store instance
func New() *Store {
	return &Store{
		data: make(map[string]*Entry),
	}
}

// Set stores a key-value pair without TTL
func (s *Store) Set(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = NewEntry(value)
}

// SetWithExpiry stores a key-value pair that expires at expiresAt
// (Unix nanoseconds, 0 means no expiration)
func (s *Store) SetWithExpiry(key, value string, expiresAt int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = &Entry{Value: value, ExpiresAt: expiresAt}
}

// SetExpiry changes when a key expires (Unix nanoseconds, 0 means never), even
// if it has expired already. It does nothing if the key isn't there.
func (s *Store) SetExpiry(key string, expiresAt int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.data[key]; ok {
		s.data[key] = &Entry{Value: entry.Value, ExpiresAt: expiresAt}
	}
}

// Get retrieves a value by key (with lazy expiration)
// Returns the value and true if found and not expired, empty string and false otherwise
func (s *Store) Get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.data[key]
	if !ok {
		return "", false
	}

	// Lazy expiration: delete if expired
	if entry.IsExpired() {
		delete(s.data, key)
		return "", false
	}

	return entry.Value, true
}

// GetEntry retrieves the full entry (including TTL info)
func (s *Store) GetEntry(key string) (*Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, ok := s.data[key]
	if !ok {
		return nil, false
	}

	if entry.IsExpired() {
		return nil, false
	}

	return entry, true
}

// Delete removes a key-value pair
// Returns true if the key existed, false otherwise
func (s *Store) Delete(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, existed := s.data[key]
	delete(s.data, key)
	return existed
}

// TTL returns the remaining time to live for a key
// Returns 0 if no TTL or key doesn't exist
func (s *Store) TTL(key string) time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, ok := s.data[key]
	if !ok || entry.IsExpired() {
		return 0
	}

	return entry.TTL()
}

// Len returns the number of non-expired keys in the store
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	count := 0
	for _, entry := range s.data {
		if !entry.IsExpired() {
			count++
		}
	}
	return count
}

// Clear removes all keys from the store
func (s *Store) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = make(map[string]*Entry)
}

// Range iterates over all non-expired key-value pairs
// The function f should return true to continue iteration, false to stop
func (s *Store) Range(f func(key, value string) bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for key, entry := range s.data {
		if entry.IsExpired() {
			continue
		}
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

	entries := make([]KeyEntry, 0, len(s.data))
	for key, entry := range s.data {
		if !entry.IsExpired() {
			entries = append(entries, KeyEntry{key, entry})
		}
	}
	return entries
}

// DeleteExpired removes all expired keys
// Returns the number of keys deleted
func (s *Store) DeleteExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	deleted := 0
	for key, entry := range s.data {
		if entry.IsExpired() {
			delete(s.data, key)
			deleted++
		}
	}
	return deleted
}

// Keys returns all non-expired keys matching the pattern
// Pattern supports glob-style matching: * matches any sequence, ? matches single char
func (s *Store) Keys(pattern string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var keys []string
	for key, entry := range s.data {
		if entry.IsExpired() {
			continue
		}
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

// Scan returns keys matching pattern with pagination
// cursor: start position (0 to start)
// count: max keys to return (0 = default 10)
// Returns: next cursor, keys, hasMore
func (s *Store) Scan(cursor int, pattern string, count int) (int, []string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if count <= 0 {
		count = 10 // Default page size
	}

	// Collect all matching keys
	var allKeys []string
	for key, entry := range s.data {
		if entry.IsExpired() {
			continue
		}
		if matchPattern(pattern, key) {
			allKeys = append(allKeys, key)
		}
	}

	// Paginate
	start := cursor
	if start < 0 || start >= len(allKeys) {
		return 0, []string{}, false
	}

	// Compare against what's left rather than start+count, which can overflow
	if remaining := len(allKeys) - start; count > remaining {
		count = remaining
	}
	end := start + count
	hasMore := end < len(allKeys)

	keys := allKeys[start:end]
	nextCursor := 0
	if hasMore {
		nextCursor = end
	}

	return nextCursor, keys, hasMore
}
