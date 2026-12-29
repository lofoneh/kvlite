// internal/store/expiry_test.go
package store

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
)

// checkExpiring compares the expiry heaps with the entries they belong to
func checkExpiring(t *testing.T, s *Store) {
	t.Helper()
	for i := range s.buckets {
		b := &s.buckets[i]
		withTTL := 0
		for key, entry := range b.entries {
			if entry.ExpiresAt == 0 {
				continue
			}
			withTTL++
			if int(entry.position) >= len(b.expiring) || b.expiring[entry.position].Entry != entry || b.expiring[entry.position].Key != key {
				t.Fatalf("%s isn't at its position %d in the heap", key, entry.position)
			}
		}
		if withTTL != len(b.expiring) {
			t.Fatalf("%d entries have a TTL, but %d are in the heap", withTTL, len(b.expiring))
		}
		for _, e := range b.expiring[len(b.expiring):cap(b.expiring)] {
			if e != (expiring{}) {
				t.Fatalf("%s was removed from the heap, but is still referenced", e.Key)
			}
		}
		for j, e := range b.expiring {
			if e.at != e.Entry.ExpiresAt {
				t.Fatalf("%s expires at %d, but the heap says %d", e.Key, e.Entry.ExpiresAt, e.at)
			}
			if parent := (j - 1) / 2; b.expiring[parent].at > e.at {
				t.Fatalf("position %d expires before its parent", j)
			}
		}
	}
}

func TestExpiry_MatchesASimpleModel(t *testing.T) {
	s, model := New(), map[string]int64{} // key -> expiry
	now := time.Now().UnixNano()
	// Few keys in a few buckets, so that heaps have several levels
	var keys []string
	for i := 0; len(keys) < 300; i++ {
		if key := fmt.Sprint("key", i); s.bucket(key) == &s.buckets[0] || s.bucket(key) == &s.buckets[1] {
			keys = append(keys, key)
		}
	}
	randomExpiry := func() int64 {
		switch rand.IntN(6) {
		case 0:
			return 0
		case 1:
			return now - 1 - rand.Int64N(int64(time.Hour)) // expired
		case 2:
			return now + int64(time.Hour) // several with the same
		}
		return now + int64(time.Hour) + rand.Int64N(int64(time.Hour))
	}
	expired := func(at int64) bool { return at != 0 && at < now }

	for i := range 100_000 {
		key, at := keys[rand.IntN(len(keys))], randomExpiry()
		switch op := rand.IntN(100); {
		case op < 45:
			s.SetWithExpiry(key, "v", at)
			model[key] = at
		case op < 55:
			s.Set(key, "v")
			model[key] = 0
		case op < 65:
			s.SetExpiry(key, at)
			if _, ok := model[key]; ok {
				model[key] = at
			}
		case op < 85:
			s.Delete(key)
			delete(model, key)
		case op < 95:
			at, ok := model[key]
			if _, got := s.Get(key); got != (ok && !expired(at)) {
				t.Fatalf("Get(%s) = %v, but the model has %d, %v", key, got, at, ok)
			}
			if expired(at) {
				delete(model, key)
			}
		case op < 98:
			for _, e := range s.Evict(1) {
				delete(model, e.Key)
			}
		default:
			want := 0
			for key, at := range model {
				if expired(at) {
					want++
					delete(model, key)
				}
			}
			if live := s.Len(); live != len(model) {
				t.Fatalf("Len() = %d before removing expired keys, want %d", live, len(model))
			}
			if got := s.DeleteExpired(); got != want {
				t.Fatalf("DeleteExpired() = %d, want %d", got, want)
			}
			if live := s.Len(); live != len(model) {
				t.Fatalf("Len() = %d after removing expired keys, want %d", live, len(model))
			}
		}
		if i%100 == 0 {
			checkExpiring(t, s)
		}
	}
	if s.Memory() != counted(s) {
		t.Errorf("Memory() = %d, but the entries use %d", s.Memory(), counted(s))
	}
}

func TestDeleteExpired_WhileOthersUseTheStore(t *testing.T) {
	s := New()
	for i := range 50_000 {
		s.SetWithExpiry(fmt.Sprint("old", i), "v", 1)
	}
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := range 10_000 {
				key := fmt.Sprint("new", w, "-", i)
				s.SetWithExpiry(key, "v", time.Now().Add(time.Hour).UnixNano())
				if i%2 == 0 {
					s.Delete(key)
				}
				s.Get(fmt.Sprint("old", rand.IntN(50_000))) // removes it too
			}
		})
	}
	s.DeleteExpired()
	wg.Wait()
	if s.DeleteExpired() != 0 {
		t.Error("expired keys were left")
	}
	if n := s.Len(); n != 20_000 {
		t.Errorf("%d keys left, want 20000", n)
	}
	checkExpiring(t, s)
}

func TestExpiry_MemoryIsCountedAndFreed(t *testing.T) {
	const keys = 200_000
	before := heap()
	s := New()
	later := time.Now().Add(time.Hour).UnixNano()
	for i := range keys {
		expiresAt := int64(1)
		if i%100 == 0 {
			expiresAt = later
		}
		s.SetWithExpiry(fmt.Sprintf("some:key:%d", i), strings.Repeat("v", 20), expiresAt)
	}
	used := heap() - before
	ratio := float64(used) / float64(s.Memory())
	t.Logf("%d bytes of heap for each key, %.2f of the estimate", used/keys, ratio)
	if ratio < 0.85 || ratio > 1.15 {
		t.Errorf("the heap grew by %d, but Memory() = %d", used, s.Memory())
	}
	if n := s.DeleteExpired(); n != keys*99/100 {
		t.Errorf("DeleteExpired() = %d, want %d", n, keys*99/100)
	}
	if left := heap() - before; left > used/5 {
		t.Errorf("1%% of the keys are left, but %d of %d bytes", left, used)
	}
	checkExpiring(t, s)
}

func TestEvict_AfterTheClockOverflows(t *testing.T) {
	s := New()
	s.clock = math.MaxUint32 - 2
	for _, key := range []string{"a", "b", "c", "d", "e"} {
		s.Set(key, "v")
	}
	for _, want := range []string{"a", "b", "c", "d", "e"} {
		if evicted := s.Evict(1); len(evicted) != 1 || evicted[0].Key != want {
			t.Fatalf("evicted %v, want %s", evicted, want)
		}
	}
}

func TestMakeRoom_KeepsAnExpiredKeyThatIsWritten(t *testing.T) {
	s := New()
	s.SetWithExpiry("a", "v", 1)
	s.Set("b", "v")
	limit := s.Memory()
	evicted, ok := s.MakeRoom([]KeyEntry{{"a", NewEntry(strings.Repeat("v", 100))}}, limit, true)
	if !ok || len(evicted) != 1 || evicted[0].Key != "b" {
		t.Errorf("evicted %v, %v; want b", evicted, ok)
	}
}
