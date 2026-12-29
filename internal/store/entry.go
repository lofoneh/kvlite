// internal/store/entry.go
package store

import (
	"time"
)

// Entry represents a value with optional TTL. Entries are replaced, never
// modified in place, so the exported fields of a pointer returned by GetEntry
// are safe to read without holding the store lock.
type Entry struct {
	Value     string
	ExpiresAt int64 // Unix nanoseconds, 0 means no expiration

	// These need the store lock
	lastUsed uint32 // value of Store.clock
	position uint32 // in the expiryHeap of its bucket, if it has a TTL
}

// NewEntry creates a new entry without TTL
func NewEntry(value string) *Entry {
	return &Entry{
		Value:     value,
		ExpiresAt: 0,
	}
}

// IsExpired checks if the entry has expired
func (e *Entry) IsExpired() bool {
	return e.ExpiresAt != 0 && e.expiredAt(time.Now().UnixNano())
}

func (e *Entry) expiredAt(now int64) bool {
	return e.ExpiresAt != 0 && now > e.ExpiresAt
}

// TTL returns the remaining time to live
// Returns 0 if no TTL or already expired
func (e *Entry) TTL() time.Duration {
	if e.ExpiresAt == 0 {
		return 0
	}

	remaining := e.ExpiresAt - time.Now().UnixNano()
	if remaining <= 0 {
		return 0
	}

	return time.Duration(remaining)
}
