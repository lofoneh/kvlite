// internal/store/scan_test.go
package store

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// scanAll runs a complete iteration and calls between after every page
func scanAll(t *testing.T, s *Store, pattern string, count int, between func()) map[string]int {
	t.Helper()
	found := map[string]int{}
	for cursor, pages := 0, 0; ; pages++ {
		next, keys := s.Scan(cursor, pattern, count)
		for _, k := range keys {
			found[k]++
		}
		if next == 0 {
			return found
		}
		if next <= cursor || pages > numBuckets {
			t.Fatalf("cursor went from %d to %d after %d pages", cursor, next, pages)
		}
		cursor = next
		between()
	}
}

func TestStore_ScanFindsEveryKeyOnce(t *testing.T) {
	for _, keys := range []int{0, 1, 100, 5000} {
		for _, count := range []int{1, 10, 1000, math.MaxInt} {
			s := New()
			for i := range keys {
				s.Set(fmt.Sprintf("key%d", i), "v")
				s.Set(fmt.Sprintf("other%d", i), "v")
			}
			found := scanAll(t, s, "key*", count, func() {})
			if len(found) != keys {
				t.Errorf("%d keys, count %d: found %d", keys, count, len(found))
			}
			for k, n := range found {
				if n != 1 {
					t.Errorf("%d keys, count %d: %s was returned %d times", keys, count, k, n)
				}
			}
		}
	}
}

func TestStore_ScanFindsUnchangedKeysWhileOthersChange(t *testing.T) {
	s := New()
	for i := range 1000 {
		s.Set(fmt.Sprintf("stable%d", i), "v")
		s.Set(fmt.Sprintf("removed%d", i), "v")
	}
	step := 0
	found := scanAll(t, s, "stable*", 10, func() {
		for range 20 {
			s.Delete(fmt.Sprintf("removed%d", step))
			s.Set(fmt.Sprintf("added%d", step), "v")
			s.Set(fmt.Sprintf("stable%d", step%1000), "changed")
			step++
		}
	})
	if len(found) != 1000 {
		t.Errorf("found %d of 1000 keys that existed the whole time", len(found))
	}
}

func TestStore_ScanPageSize(t *testing.T) {
	s := New()
	for i := range 10_000 { // about 10 keys in each bucket
		s.Set(fmt.Sprintf("key%d", i), "v")
	}
	if _, keys := s.Scan(0, "*", 50); len(keys) < 50 || len(keys) > 100 {
		t.Errorf("count 50 returned %d keys", len(keys))
	}
	if next, keys := s.Scan(0, "nothing*", 50); next == 0 || len(keys) != 0 {
		t.Errorf("no matches: next %d with %d keys; want to continue later", next, len(keys))
	}
}

func TestStore_ScanHandlesOutOfRangeArguments(t *testing.T) {
	s := New()
	s.Set("k", "v")
	s.SetWithExpiry("expired", "v", 1)
	for _, cursor := range []int{-1, math.MinInt, numBuckets, math.MaxInt} {
		if next, keys := s.Scan(cursor, "*", 10); next != 0 || len(keys) != 0 {
			t.Errorf("cursor %d: next %d with %d keys, want 0, 0", cursor, next, len(keys))
		}
	}
	if found := scanAll(t, s, "*", -1, func() {}); len(found) != 1 || found["k"] != 1 {
		t.Errorf("negative count: found %v, want only k", found)
	}
}
func TestMatchPattern(t *testing.T) {
	tests := []struct {
		pattern, str string
		want         bool
	}{
		{"*", "", true},
		{"", "", true},
		{"", "a", false},
		{"a", "", false},
		{"?", "", false},
		{"?", "a", true},
		{"??", "a", false},
		{"user:*", "user:1", true},
		{"user:*", "config:1", false},
		{"*:1", "user:1", true},
		{"u*r:?", "user:1", true},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXbYY", false},
		{"*ab", "aab", true},
		{"**a**", "bab", true},
		{"a*", "a", true},
		{"a**", "a", true},
	}
	for _, tt := range tests {
		if got := matchPattern(tt.pattern, tt.str); got != tt.want {
			t.Errorf("matchPattern(%q, %q) = %v, want %v", tt.pattern, tt.str, got, tt.want)
		}
	}
}

func TestMatchPattern_ManyStarsIsNotExponential(t *testing.T) {
	pattern := strings.Repeat("a*", 14) + "b"
	str := strings.Repeat("a", 60)

	done := make(chan bool, 1)
	go func() { done <- matchPattern(pattern, str) }()
	select {
	case got := <-done:
		if got {
			t.Error("pattern should not match")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("matching took over 2s; one KEYS command could stall the server")
	}
}
