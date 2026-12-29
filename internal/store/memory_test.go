// internal/store/memory_test.go
package store

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"time"
)

// counted adds up the memory of all entries from scratch
func counted(s *Store) int64 {
	total := int64(0)
	for i := range s.buckets {
		for key, entry := range s.buckets[i].entries {
			total += s.size(key, entry.Value)
		}
	}
	return total
}

func TestMemory_StaysExact(t *testing.T) {
	s := New()
	s.ExtraPerKey = 7
	key := func() string { return fmt.Sprint("key", rand.IntN(500)) }
	value := func() string { return strings.Repeat("v", rand.IntN(300)) }
	past := time.Now().Add(-time.Hour).UnixNano()
	ops := []func(){
		func() { s.Set(key(), value()) },
		func() { s.Set(key(), value()) },
		func() { s.SetWithExpiry(key(), value(), past) },
		func() { s.SetMany([]KeyEntry{{key(), NewEntry(value())}, {key(), NewEntry(value())}}) },
		func() { s.SetExpiry(key(), past) },
		func() { s.Get(key()) }, // removes expired entries
		func() { s.Delete(key()) },
		func() { k := key(); s.DeleteMany([]string{k, key(), k}) },
		func() { s.Evict(500) },
		func() { s.MakeRoom([]KeyEntry{{key(), NewEntry(value())}}, 20_000, true) },
	}
	for i := range 50_000 {
		op := rand.IntN(len(ops))
		ops[op]()
		if i%1000 == 0 {
			s.DeleteExpired()
		}
		if i%100 == 0 && s.Memory() != counted(s) {
			t.Fatalf("after %d operations (last: %d): Memory() = %d, but the entries use %d", i, op, s.Memory(), counted(s))
		}
	}
	s.Clear()
	if s.Memory() != 0 {
		t.Errorf("Memory() = %d after Clear", s.Memory())
	}
}

func heap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

func TestMemory_MatchesTheHeap(t *testing.T) {
	for _, size := range []int{1, 20, 100, 1000, 4100, 40_000} {
		keys := min(100_000, 50_000_000/size)
		before := heap()
		s := New()
		for i := range keys {
			s.Set(fmt.Sprintf("some:key:%d", i), strings.Repeat("v", size))
		}
		used := heap() - before
		ratio := float64(used) / float64(s.Memory())
		t.Logf("%d keys with %d bytes: %d bytes of heap each, %.2f of the estimate", keys, size, used/int64(keys), ratio)
		if ratio < 0.75 || ratio > 1.25 {
			t.Errorf("%d byte values: the heap grew by %d, but Memory() = %d", size, used, s.Memory())
		}
		runtime.KeepAlive(s)
	}
}

func TestMemory_IsFreedByDeleting(t *testing.T) {
	s := New()
	before := heap()
	for i := range 200_000 {
		s.Set(fmt.Sprint(i), "v")
	}
	full := heap() - before
	for i := range 199_000 {
		s.Delete(fmt.Sprint(i))
	}
	if left := heap() - before; left > full/5 {
		t.Errorf("0.5%% of the keys are left, but %d of %d bytes", left, full)
	}
	if n := s.Len(); n != 1000 {
		t.Errorf("%d keys left, want 1000", n)
	}
	if value, ok := s.Get("199500"); !ok || value != "v" {
		t.Error("a key that was not deleted is gone")
	}
}

func TestEvict_KeepsWhatIsUsed(t *testing.T) {
	const keys, used = 20_000, 2000
	s := New()
	for i := range keys {
		s.Set(fmt.Sprint(i), "v")
	}
	// Reading, reading together with others, and writing all count as a use
	for i := range used {
		switch key := fmt.Sprint(i * 7); i % 3 {
		case 0:
			s.Get(key)
		case 1:
			s.GetMany([]string{key})
		case 2:
			s.Set(key, "w")
		}
	}
	// Just looking doesn't
	for i := range keys {
		s.GetEntry(fmt.Sprint(i))
		s.TTL(fmt.Sprint(i))
	}
	limit := s.Memory() / 2
	evicted := s.Evict(s.Memory() - limit)
	if s.Memory() > limit || s.Memory() < limit-200 {
		t.Errorf("Memory() = %d, want just below %d", s.Memory(), limit)
	}
	if s.Len()+len(evicted) != keys {
		t.Errorf("%d keys left and %d evicted, want %d in total", s.Len(), len(evicted), keys)
	}
	lost := 0
	for i := range used {
		if _, ok := s.GetEntry(fmt.Sprint(i * 7)); !ok {
			lost++
		}
	}
	// At random it would be half of them
	if lost > used/50 {
		t.Errorf("%d of the %d keys used last were evicted", lost, used)
	}
}

func TestEvict_ExpiredFirst(t *testing.T) {
	s := New()
	s.SetWithExpiry("expired", "v", 1)
	s.Set("a", "v")
	s.Set("b", "v")
	s.Get("a")
	s.SetExpiry("expired", 1) // used last
	for _, want := range []string{"expired", "b", "a"} {
		if evicted := s.Evict(1); len(evicted) != 1 || evicted[0].Key != want {
			t.Fatalf("evicted %v, want %s", evicted, want)
		}
	}
	if evicted := s.Evict(1); evicted != nil {
		t.Errorf("evicted %v from an empty store", evicted)
	}
}

func TestMakeRoom(t *testing.T) {
	big := strings.Repeat("v", 1000)
	fill := func() (*Store, int64) {
		s := New()
		for _, key := range []string{"a", "b", "c", "d"} {
			s.Set(key, big)
		}
		return s, s.Memory()
	}
	entry := func(key, value string) KeyEntry { return KeyEntry{key, NewEntry(value)} }

	for name, tt := range map[string]struct {
		entries []KeyEntry
		ok      bool // with eviction
		evicted int
		okFull  bool // without
	}{
		"same size":          {[]KeyEntry{entry("a", big)}, true, 0, true},
		"smaller":            {[]KeyEntry{entry("a", "")}, true, 0, true},
		"new key":            {[]KeyEntry{entry("e", big)}, true, 1, false},
		"two new keys":       {[]KeyEntry{entry("e", big), entry("f", big)}, true, 2, false},
		"twice the same key": {[]KeyEntry{entry("e", big), entry("e", big)}, true, 1, false},
		"replaced twice":     {[]KeyEntry{entry("a", big), entry("a", big)}, true, 0, true},
		"last value counts":  {[]KeyEntry{entry("a", big+big), entry("a", "")}, true, 0, true},
		"one smaller":        {[]KeyEntry{entry("a", ""), entry("e", "")}, true, 0, true},
		"everything else":    {[]KeyEntry{entry("a", strings.Repeat("v", 3900))}, true, 3, false},
		"too large":          {[]KeyEntry{entry("a", strings.Repeat("v", 5000))}, false, 0, false},
		"no entries":         {nil, true, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, limit := fill()
			if _, ok := s.MakeRoom(tt.entries, limit, false); ok != tt.okFull {
				t.Errorf("without eviction: ok = %v, want %v", ok, tt.okFull)
			}
			if s.Memory() != limit {
				t.Error("entries were removed without eviction")
			}
			evicted, ok := s.MakeRoom(tt.entries, limit, true)
			if ok != tt.ok || len(evicted) != tt.evicted {
				t.Errorf("ok = %v with %d evicted, want %v with %d", ok, len(evicted), tt.ok, tt.evicted)
			}
			for _, e := range evicted {
				for _, stored := range tt.entries {
					if e.Key == stored.Key {
						t.Errorf("%s was evicted to make room for itself", e.Key)
					}
				}
			}
			if ok {
				s.SetMany(tt.entries)
			}
			if s.Memory() > limit {
				t.Errorf("Memory() = %d, more than the limit of %d", s.Memory(), limit)
			}
		})
	}
}
