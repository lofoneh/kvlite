// internal/engine/atomic_test.go
package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestSetMany_ReadersSeeAllOrNothing(t *testing.T) {
	e := openEngine(t, t.TempDir())
	defer e.Close()

	var keys []string
	for i := range 50 {
		keys = append(keys, fmt.Sprintf("k%d", i))
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for round := 0; ; round++ {
			select {
			case <-stop:
				return
			default:
			}
			if round%5 == 4 {
				if n, err := e.DeleteMany(keys); err != nil || n != len(keys) {
					t.Errorf("DeleteMany = %d, %v; want %d", n, err, len(keys))
				}
				continue
			}
			var pairs []string
			for _, k := range keys {
				pairs = append(pairs, k, fmt.Sprint(round))
			}
			if err := e.SetMany(pairs); err != nil {
				t.Errorf("SetMany: %v", err)
			}
		}
	})
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); {
		entries := e.GetMany(keys)
		for _, entry := range entries {
			if (entry == nil) != (entries[0] == nil) || entry != nil && entry.Value != entries[0].Value {
				t.Fatalf("saw a change halfway: %v and %v", entries[0], entry)
			}
		}
	}
	close(stop)
	wg.Wait()
}

// Cuts the log off at every byte of the last record
func TestManyKeys_CrashKeepsAllOrNothing(t *testing.T) {
	for name, change := range map[string]func(*Engine) error{
		"SetMany":    func(e *Engine) error { return e.SetMany([]string{"a", "new", "b", "new", "c", "new"}) },
		"DeleteMany": func(e *Engine) error { _, err := e.DeleteMany([]string{"a", "b", "c"}); return err },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "kvlite-0000000001.wal")
			e := openEngine(t, dir)
			if err := e.SetMany([]string{"a", "old", "b", "old", "c", "old"}); err != nil {
				t.Fatal(err)
			}
			before, _ := e.WALSize()
			if err := change(e); err != nil {
				t.Fatal(err)
			}
			e.Close()
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}

			for size := int(before); size <= len(data); size++ {
				crashed := t.TempDir()
				if err := os.WriteFile(filepath.Join(crashed, filepath.Base(log)), data[:size], 0600); err != nil {
					t.Fatal(err)
				}
				e := openEngine(t, crashed)
				for i, entry := range e.GetMany([]string{"a", "b", "c"}) {
					isOld := entry != nil && entry.Value == "old"
					if isOld != (size < len(data)) {
						t.Errorf("log cut to %d of %d bytes: key %d is %v", size, len(data), i, entry)
					}
				}
				e.Close()
			}
		})
	}
}

func TestDeleteMany_CountsEachKeyOnce(t *testing.T) {
	e := openEngine(t, t.TempDir())
	defer e.Close()
	_ = e.SetMany([]string{"a", "1", "b", "2"})
	if n, err := e.DeleteMany([]string{"a", "missing", "a", "b"}); n != 2 || err != nil {
		t.Errorf("DeleteMany = %d, %v; want 2", n, err)
	}
	size, _ := e.WALSize()
	if n, err := e.DeleteMany([]string{"a", "b"}); n != 0 || err != nil {
		t.Errorf("second DeleteMany = %d, %v; want 0", n, err)
	}
	if after, _ := e.WALSize(); after != size {
		t.Error("deleting missing keys wrote to the log")
	}
}

func TestSetIf_OnlyOneWins(t *testing.T) {
	e := openEngine(t, t.TempDir())
	defer e.Close()
	for round := range 200 {
		var winners []int
		var mu sync.Mutex
		var wg sync.WaitGroup
		for id := range 4 {
			wg.Go(func() {
				_, stored, err := e.SetIf("lock", fmt.Sprint(id), SetOptions{If: IfMissing})
				if err != nil {
					t.Error(err)
				}
				if stored {
					mu.Lock()
					winners = append(winners, id)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if value, _ := e.Get("lock"); len(winners) != 1 || value != fmt.Sprint(winners[0]) {
			t.Fatalf("round %d: winners %v, value %s", round, winners, value)
		}
		if deleted, err := e.DeleteIf("lock", IfValue(fmt.Sprint(winners[0]))); deleted == nil || err != nil {
			t.Fatalf("round %d: DeleteIf = %v, %v", round, deleted, err)
		}
	}
}

func TestConditionalChanges_SurviveRestart(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	inAnHour := time.Now().Add(time.Hour).UnixNano()
	set := func(key, value string, opts SetOptions) {
		t.Helper()
		if _, _, err := e.SetIf(key, value, opts); err != nil {
			t.Fatal(err)
		}
	}
	set("kept", "1", SetOptions{ExpiresAt: inAnHour})
	set("kept", "2", SetOptions{KeepTTL: true})
	set("kept", "3", SetOptions{If: IfMissing})
	set("past", "1", SetOptions{ExpiresAt: 1})
	set("expired", "1", SetOptions{})
	if ok, err := e.ExpireAt("expired", 1); !ok || err != nil {
		t.Errorf("ExpireAt = %v, %v; want true", ok, err)
	}
	set("deleted", "1", SetOptions{})
	if entry, err := e.DeleteIf("deleted", nil); entry == nil || err != nil {
		t.Errorf("DeleteIf = %v, %v", entry, err)
	}
	e.Close()

	e = openEngine(t, dir)
	defer e.Close()
	if keys := e.Keys("*"); !slices.Equal(keys, []string{"kept"}) {
		t.Errorf("keys after a restart: %q, want only kept", keys)
	}
	if value, _ := e.Get("kept"); value != "2" {
		t.Errorf("kept = %q, want 2", value)
	}
	if at, _ := e.ExpiresAt("kept"); at != inAnHour {
		t.Errorf("kept expires at %d, want %d", at, inAnHour)
	}
}

func TestFailedLogChangesNothing(t *testing.T) {
	e := openEngine(t, t.TempDir())
	_ = e.SetMany([]string{"a", "1", "b", "1"})
	e.Close() // like a disk that stopped working

	if err := e.SetMany([]string{"a", "2", "c", "2"}); err == nil {
		t.Error("SetMany succeeded")
	}
	if _, stored, err := e.SetIf("a", "2", SetOptions{}); err == nil || stored {
		t.Error("SetIf succeeded")
	}
	if _, err := e.DeleteMany([]string{"a", "b"}); err == nil {
		t.Error("DeleteMany succeeded")
	}
	if entry, err := e.DeleteIf("a", nil); err == nil || entry != nil {
		t.Error("DeleteIf succeeded")
	}
	if _, err := e.ExpireAt("a", 1); err == nil {
		t.Error("ExpireAt succeeded")
	}
	for i, entry := range e.GetMany([]string{"a", "b", "c"}) {
		if exists := entry != nil && entry.Value == "1"; exists != (i < 2) {
			t.Errorf("key %d is %v after failed changes", i, entry)
		}
	}
}

func TestDataFiles_ArePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no permission bits")
	}
	dir := filepath.Join(t.TempDir(), "data")
	e := openEngine(t, dir)
	defer e.Close()
	_ = e.Set("a", "1")
	if err := e.Compact(); err != nil {
		t.Fatal(err)
	}
	_ = e.Set("b", "1")

	found := 0
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		found++
		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v, so other users can access it", path, info.Mode())
		}
		return nil
	})
	if err != nil || found < 4 { // the directory, the lock, a snapshot and a segment
		t.Errorf("found %d files (%v)", found, err)
	}
}
