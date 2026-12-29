// internal/store/expiry.go
package store

import (
	"time"
)

// expiryHeap holds the entries of a bucket that have a TTL, ordered so that
// expired ones are found without looking at the others: entry i expires no later
// than entries 2i+1 and 2i+2. Entries know their position, so that they can be
// taken out when their key is deleted or replaced.
type expiryHeap []expiring

type expiring struct {
	at int64 // same as entry.ExpiresAt, but faster to get
	KeyEntry
}

func (h *expiryHeap) add(e KeyEntry) {
	*h = append(*h, expiring{})
	h.settle(len(*h)-1, e)
}

func (h *expiryHeap) remove(i int) {
	last := len(*h) - 1
	moved := (*h)[last]
	(*h)[last] = expiring{} // so that it can be freed
	*h = (*h)[:last]
	if i < last {
		h.settle(i, moved.KeyEntry)
	}
	if cap(*h) >= 64 && last < cap(*h)/4 {
		*h = append(make(expiryHeap, 0, 2*last), *h...)
	}
}

// settle puts e where it belongs, given that position i is free
func (h expiryHeap) settle(i int, e KeyEntry) {
	at := e.Entry.ExpiresAt
	place := func(e expiring) {
		h[i] = e
		e.Entry.position = uint32(i)
	}
	for i > 0 {
		parent := (i - 1) / 2
		if h[parent].at <= at {
			break
		}
		place(h[parent])
		i = parent
	}
	for {
		child := 2*i + 1
		if child+1 < len(h) && h[child+1].at < h[child].at {
			child++
		}
		if child >= len(h) || at <= h[child].at {
			break
		}
		place(h[child])
		i = child
	}
	place(expiring{at, e})
}

// first returns the entry that expires first, if that has happened already
func (h expiryHeap) first(now int64) (e KeyEntry, expired bool) {
	if len(h) == 0 || now <= h[0].at {
		return KeyEntry{}, false
	}
	return h[0].KeyEntry, true
}

// expired counts the entries that have expired. Call it with i = 0.
func (h expiryHeap) expired(now int64, i int) int {
	if i >= len(h) || now <= h[i].at {
		return 0
	}
	return 1 + h.expired(now, 2*i+1) + h.expired(now, 2*i+2)
}

// DeleteExpired removes the keys that have expired by now, and returns how many
// there were. If there are many, others can use the store in between.
func (s *Store) DeleteExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	now, deleted := time.Now().UnixNano(), 0
	for i := range s.buckets {
		b := &s.buckets[i]
		for {
			e, expired := b.expiring.first(now)
			if !expired {
				break
			}
			s.remove(b, e.Key, e.Entry)
			if deleted++; deleted%100 == 0 {
				s.mu.Unlock()
				s.mu.Lock()
			}
		}
	}
	return deleted
}
