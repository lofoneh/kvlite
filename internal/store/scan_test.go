// internal/store/scan_test.go
package store

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestStore_ScanHandlesOutOfRangeArguments(t *testing.T) {
	s := New()
	for i := 0; i < 5; i++ {
		s.Set(fmt.Sprintf("k%d", i), "v")
	}

	tests := []struct {
		name          string
		cursor, count int
		wantKeys      int
	}{
		{"negative cursor", -1, 10, 0},
		{"smallest cursor", math.MinInt, 10, 0},
		{"cursor past the end", 99, 10, 0},
		{"cursor plus count overflows", 1, math.MaxInt, 4},
		{"negative count uses default", 0, -1, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			next, keys, more := s.Scan(tt.cursor, "*", tt.count)
			if len(keys) != tt.wantKeys || next != 0 || more {
				t.Errorf("Scan(%d, %d) = next %d, %d keys, more %v; want 0, %d, false",
					tt.cursor, tt.count, next, len(keys), more, tt.wantKeys)
			}
		})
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
