// internal/engine/memory_test.go
package engine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const testLimit = 1 << 20

func openWith(t *testing.T, opts Options) *Engine {
	t.Helper()
	e, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e
}

func checkLimit(t *testing.T, e *Engine) {
	t.Helper()
	if m := e.Memory(); m.Used > m.Limit {
		t.Fatalf("%d bytes used, more than the limit of %d", m.Used, m.Limit)
	}
}

func TestMemoryLimit_EvictedKeysStayAway(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%v", compact), func(t *testing.T) {
			dir := t.TempDir()
			opts := Options{WALPath: dir, EnableAnalytics: true, MaxMemory: testLimit}
			e := openWith(t, opts)
			value := strings.Repeat("v", 100)
			for i := range 20_000 {
				key := fmt.Sprint("key", i)
				var err error
				switch i % 5 {
				case 0:
					err = e.Set(key, value)
				case 1:
					err = e.SetWithTTL(key, value, time.Hour)
				case 2:
					err = e.SetMany([]string{key, value, key + "b", value})
				case 3:
					_, err = e.Append(key, value)
				case 4:
					_, err = e.IncrBy(key, 5)
				}
				if err != nil {
					t.Fatal(err)
				}
				checkLimit(t, e)
				if _, ok := e.Get(key); !ok {
					t.Fatalf("%s is gone right after it was written", key)
				}
				if compact && i == 15_000 {
					if err := e.Compact(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if m := e.Memory(); m.Evicted == 0 || m.Used < testLimit*9/10 {
				t.Errorf("%+v: want evictions, and most of the memory in use", m)
			}
			if n := len(e.GetHotKeys(100_000)); n > e.Len() {
				t.Errorf("statistics for %d keys, but only %d exist", n, e.Len())
			}

			want := contents(e)
			opts.MaxMemory = 0 // so that nothing is evicted when loading
			e = restartWith(t, e, opts)
			defer e.Close()
			expectSame(t, "after a restart", contents(e), want)
		})
	}
}

func restartWith(t *testing.T, e *Engine, opts Options) *Engine {
	t.Helper()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	return openWith(t, opts)
}

func TestMemoryLimit_LoweredBeforeRestart(t *testing.T) {
	dir := t.TempDir()
	e := openWith(t, Options{WALPath: dir})
	for i := range 5000 {
		if err := e.Set(fmt.Sprint(i), strings.Repeat("v", 1000)); err != nil {
			t.Fatal(err)
		}
	}
	all := contents(e)

	// Without eviction, nothing is lost, but there is no room for more
	e = restartWith(t, e, Options{WALPath: dir, MaxMemory: testLimit, NoEviction: true})
	expectSame(t, "without eviction", contents(e), all)
	if err := e.Set("new", "v"); !errors.Is(err, ErrOutOfMemory) {
		t.Errorf("Set = %v, want ErrOutOfMemory", err)
	}

	e = restartWith(t, e, Options{WALPath: dir, MaxMemory: testLimit})
	checkLimit(t, e)
	if m := e.Memory(); m.Used < testLimit*9/10 {
		t.Errorf("only %d of %d bytes are used", m.Used, m.Limit)
	}
	// The most recent writes are at the end of the log
	if _, ok := e.Get("4999"); !ok {
		t.Error("the key written last was evicted")
	}
	want := contents(e)
	e = restartWith(t, e, Options{WALPath: dir})
	defer e.Close()
	expectSame(t, "after removing the limit", contents(e), want)
}

func TestMemoryLimit_NoEviction(t *testing.T) {
	e := openWith(t, Options{WALPath: t.TempDir(), EnableAnalytics: true, MaxMemory: testLimit, NoEviction: true})
	defer e.Close()
	value := strings.Repeat("v", 1000)
	n := 0
	for ; ; n++ {
		if err := e.Set(fmt.Sprint(n), value); errors.Is(err, ErrOutOfMemory) {
			break
		} else if err != nil || n > 2000 {
			t.Fatalf("after %d keys: %v", n, err)
		}
	}
	checkLimit(t, e)
	before, size := contents(e), e.wal.Size()

	fails := map[string]func() error{
		"Set":     func() error { return e.Set("new", value) },
		"SetMany": func() error { return e.SetMany([]string{"new", "", "0", value + value + value}) },
		"SetIf":   func() error { _, _, err := e.SetIf("new", value, SetOptions{If: IfMissing}); return err },
		"Append":  func() error { _, err := e.Append("0", value+value); return err },
	}
	for name, write := range fails {
		if err := write(); !errors.Is(err, ErrOutOfMemory) {
			t.Errorf("%s = %v, want ErrOutOfMemory", name, err)
		}
	}
	for i := range 1000 {
		_ = e.Set(fmt.Sprint("refused", i), value)
	}
	expectSame(t, "after refused writes", contents(e), before)
	if e.wal.Size() != size {
		t.Error("refused writes were logged")
	}
	if tracked := len(e.GetHotKeys(100_000)); tracked > n {
		t.Errorf("refused writes left statistics: %d keys tracked, but %d exist", tracked, n)
	}

	// What needs no more memory still works, and deleting makes room
	if err := e.Set("0", "small"); err != nil {
		t.Errorf("storing a smaller value: %v", err)
	}
	if ok, err := e.Expire("1", time.Hour); !ok || err != nil {
		t.Errorf("Expire = %v, %v", ok, err)
	}
	if n, err := e.DeleteMany([]string{"2", "3"}); n != 2 || err != nil {
		t.Errorf("DeleteMany = %d, %v", n, err)
	}
	if err := e.Set("new", value); err != nil {
		t.Errorf("Set after deleting: %v", err)
	}
	if e.Memory().Evicted != 0 {
		t.Error("keys were evicted")
	}
}

func TestMemoryLimit_TooLargeEvictsNothing(t *testing.T) {
	e := openWith(t, Options{WALPath: t.TempDir(), MaxMemory: testLimit})
	defer e.Close()
	_ = e.SetMany([]string{"a", "1", "b", "2"})
	before := contents(e)
	if err := e.Set("a", strings.Repeat("v", testLimit)); !errors.Is(err, ErrOutOfMemory) {
		t.Errorf("Set = %v, want ErrOutOfMemory", err)
	}
	expectSame(t, "after a value that can't fit", contents(e), before)
}

func TestMemoryLimit_FailedLogEvictsNothing(t *testing.T) {
	e := openWith(t, Options{WALPath: t.TempDir(), MaxMemory: testLimit})
	for i := range 5000 {
		_ = e.Set(fmt.Sprint(i), strings.Repeat("v", 500))
	}
	before, stats := contents(e), e.Memory()
	e.Close() // like a disk that stopped working
	if err := e.Set("new", strings.Repeat("v", testLimit/2)); err == nil {
		t.Error("Set succeeded")
	}
	expectSame(t, "after a failed write", contents(e), before)
	if e.Memory() != stats {
		t.Errorf("Memory() = %+v, want %+v", e.Memory(), stats)
	}
}

func TestMemoryLimit_Concurrent(t *testing.T) {
	dir := t.TempDir()
	e := openWith(t, Options{WALPath: dir, EnableAnalytics: true, MaxMemory: testLimit, TTLCheckInterval: 5 * time.Millisecond})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	loop := func(f func()) {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					f()
				}
			}
		})
	}
	key := func() string { return fmt.Sprint(rand.IntN(5000)) }
	value := func() string { return strings.Repeat("v", rand.IntN(2000)) }
	check := func(err error) {
		if err != nil {
			t.Error(err)
		}
	}
	for range 3 {
		loop(func() { check(e.Set(key(), value())) })
		loop(func() { check(e.SetMany([]string{key(), value(), key(), value()})) })
		loop(func() { check(e.SetWithTTL(key(), value(), time.Millisecond)) })
		loop(func() { e.Get(key()); e.GetMany([]string{key(), key()}) })
	}
	loop(func() { _, err := e.Delete(key()); check(err) })
	loop(func() { check(e.Compact()) })
	for range 100 {
		time.Sleep(5 * time.Millisecond)
		checkLimit(t, e)
	}
	close(stop)
	wg.Wait()

	e.store.DeleteExpired()
	want := contents(e)
	e = restartWith(t, e, Options{WALPath: dir})
	defer e.Close()
	got := contents(e)
	for key, entry := range want { // some may have expired in between
		if entry.ExpiresAt != 0 {
			delete(want, key)
			delete(got, key)
		}
	}
	expectSame(t, "after a restart", got, want)
}

// Otherwise keys that are evicted while a snapshot is written need memory twice
func TestWriteSnapshot_ReleasesEntries(t *testing.T) {
	e := openWith(t, Options{WALPath: t.TempDir()})
	defer e.Close()
	for i := range 100 {
		if err := e.Set(fmt.Sprint(i), "v"); err != nil {
			t.Fatal(err)
		}
	}
	entries := e.store.Entries()
	if err := e.writeSnapshot(1, entries); err != nil {
		t.Fatal(err)
	}
	for i, entry := range entries {
		if entry.Entry != nil || entry.Key != "" {
			t.Fatalf("entry %d is still referenced", i)
		}
	}
	if e.Len() != 100 {
		t.Errorf("%d keys left in the store, want 100", e.Len())
	}
}

// Every write has to remove another key
func BenchmarkEngine_SetAtMemoryLimit(b *testing.B) {
	e, err := New(Options{WALPath: b.TempDir(), EnableAnalytics: true, MaxMemory: 64 << 20})
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	value := strings.Repeat("v", 100)
	next := 0
	write := func() {
		next++
		if err := e.Set("key:"+strconv.Itoa(next), value); err != nil {
			b.Fatal(err)
		}
	}
	for e.Memory().Evicted == 0 {
		write()
	}
	b.ReportAllocs()
	for b.Loop() {
		write()
	}
}
