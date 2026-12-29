// internal/store/expiry_bench_test.go
package store

import (
	"math/rand/v2"
	"strconv"
	"testing"
	"time"
)

// millionKeys returns a store with keys that expire in an hour or two
func millionKeys(b *testing.B) (*Store, []string) {
	b.Helper()
	s, keys := New(), make([]string, 1_000_000)
	for i := range keys {
		keys[i] = "key:" + strconv.Itoa(i)
		s.SetWithExpiry(keys[i], "value", inAnHourOrTwo())
	}
	b.ReportAllocs()
	return s, keys
}

func inAnHourOrTwo() int64 {
	return time.Now().Add(time.Hour + time.Duration(rand.Int64N(int64(time.Hour)))).UnixNano()
}

// The check that runs every second, and usually finds little
func BenchmarkStore_DeleteExpiredFindsNothing(b *testing.B) {
	s, _ := millionKeys(b)
	for b.Loop() {
		s.DeleteExpired()
	}
}

func BenchmarkStore_LenOfMillion(b *testing.B) {
	s, _ := millionKeys(b)
	for b.Loop() {
		s.Len()
	}
}

func BenchmarkStore_ReplaceWithExpiry(b *testing.B) {
	s, keys := millionKeys(b)
	for b.Loop() {
		s.SetWithExpiry(keys[rand.IntN(len(keys))], "value", inAnHourOrTwo())
	}
}

func BenchmarkStore_AddAndDeleteWithExpiry(b *testing.B) {
	s, _ := millionKeys(b)
	for b.Loop() {
		s.SetWithExpiry("new", "value", inAnHourOrTwo())
		s.Delete("new")
	}
}

// How long others have to wait while many keys expire at the same time
func BenchmarkStore_GetWhileManyExpire(b *testing.B) {
	var slowest time.Duration
	for b.Loop() {
		b.StopTimer()
		s := New()
		s.Set("other", "value")
		expiresAt := time.Now().UnixNano()
		for i := range 500_000 {
			s.SetWithExpiry("key:"+strconv.Itoa(i), "value", expiresAt)
		}
		done := make(chan struct{})
		b.StartTimer()
		go func() {
			defer close(done)
			s.DeleteExpired()
		}()
		for running := true; running; {
			start := time.Now()
			s.Get("other")
			slowest = max(slowest, time.Since(start))
			select {
			case <-done:
				running = false
			default:
			}
		}
	}
	b.ReportMetric(float64(slowest.Microseconds())/1000, "ms-slowest-get")
}
