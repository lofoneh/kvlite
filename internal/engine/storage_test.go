// internal/engine/storage_test.go
package engine

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/store"
)

// crash returns a copy of the data directory as it is right now, which is what
// a killed process would leave behind.
func crash(t *testing.T, dir string) string {
	t.Helper()
	copied := t.TempDir()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Name() == "kvlite.lock" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copied, f.Name()), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return copied
}

// contents returns everything in the engine, including exact expirations
func contents(e *Engine) map[string]store.Entry {
	all := map[string]store.Entry{}
	for _, ke := range e.store.Entries() {
		all[ke.Key] = store.Entry{Value: ke.Entry.Value, ExpiresAt: ke.Entry.ExpiresAt}
	}
	return all
}

func expectSame(t *testing.T, when string, got, want map[string]store.Entry) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s: %q = %+v (found %v), want %+v", when, k, g, ok, w)
		}
	}
	for k, g := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: unexpected key %q = %+v", when, k, g)
		}
	}
	t.FailNow()
}

func fileNames(t *testing.T, dir string) string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	return strings.Join(names, " ")
}

// Runs random commands with compactions, crashes and restarts in between, and
// checks that recovery always gives back exactly what was in memory.
func TestEngine_RandomWorkloadSurvivesCrashes(t *testing.T) {
	for seed := int64(1); seed <= 8; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			dir := t.TempDir()
			e := openEngine(t, dir)
			defer func() { e.Close() }()

			key := func() string { return fmt.Sprintf("k%d", rng.Intn(12)) }
			value := func() string {
				b := make([]byte, rng.Intn(40))
				rng.Read(b)
				return string(b)
			}
			ttl := func() time.Duration { return time.Duration(1+rng.Intn(1000)) * time.Hour }

			for step := range 400 {
				var err error
				switch n := rng.Intn(100); {
				case n < 30:
					err = e.Set(key(), value())
				case n < 45:
					err = e.SetWithTTL(key(), value(), ttl())
				case n < 55:
					_, err = e.Expire(key(), ttl())
				case n < 62:
					_, err = e.Persist(key())
				case n < 72:
					_, err = e.Append(key(), value())
				case n < 82:
					_, _ = e.IncrBy(fmt.Sprintf("n%d", rng.Intn(3)), int64(rng.Intn(9)-4))
				case n < 92:
					_, err = e.Delete(key())
				case n < 93:
					err = e.Clear()
				case n < 96:
					err = e.Compact()
				case n < 98:
					copied := openEngine(t, crash(t, dir))
					expectSame(t, fmt.Sprintf("crash at step %d", step), contents(copied), contents(e))
					copied.Close()
				default:
					want := contents(e)
					e = restart(t, e, dir)
					expectSame(t, fmt.Sprintf("restart at step %d", step), contents(e), want)
				}
				if err != nil {
					t.Fatalf("step %d: %v", step, err)
				}
			}
		})
	}
}

func TestEngine_CrashAtEachStageOfCompaction(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	defer e.Close()
	_ = e.Set("deleted-later", "v")
	_ = e.Set("changed-later", "old")
	_ = e.SetWithTTL("ttl", "v", time.Hour)
	if err := e.Compact(); err != nil { // so there is an older snapshot too
		t.Fatal(err)
	}
	_ = e.Set("kept", "v")

	check := func(stage string) {
		t.Helper()
		copied := openEngine(t, crash(t, dir))
		defer copied.Close()
		expectSame(t, stage, contents(copied), contents(e))

		// The interrupted compaction must not get in the way of the next one
		if err := copied.Compact(); err != nil {
			t.Fatalf("%s: compacting after recovery: %v", stage, err)
		}
		again := openEngine(t, crash(t, copied.dir))
		defer again.Close()
		expectSame(t, stage+", then compacted", contents(again), contents(e))
	}

	seq, err := e.wal.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	entries := e.store.Entries()
	check("after starting a new segment")

	_, _ = e.Delete("deleted-later")
	_ = e.Set("changed-later", "new")
	_ = e.Set("added-later", "v")
	_, _ = e.Persist("ttl")
	check("after writes during the snapshot")

	temp := filepath.Join(dir, "kvlite.snap.tmp")
	if err := os.WriteFile(temp, []byte("half a snapshot"), 0644); err != nil {
		t.Fatal(err)
	}
	check("while writing the snapshot")

	if err := e.writeSnapshot(seq, entries); err != nil {
		t.Fatal(err)
	}
	check("after saving the snapshot")

	if err := e.wal.RemoveBefore(seq); err != nil {
		t.Fatal(err)
	}
	check("after removing old segments")
}

func TestEngine_WritesDuringCompactionAreKept(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	for i := range 2000 {
		_ = e.Set(fmt.Sprintf("base:%d", i), "v")
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				k := fmt.Sprintf("w%d:%d", w, i%50)
				var err error
				switch i % 5 {
				case 0, 1:
					err = e.Set(k, fmt.Sprint(i))
				case 2:
					_, err = e.Delete(k)
				case 3:
					err = e.SetWithTTL(k, fmt.Sprint(i), time.Hour)
				case 4:
					_, err = e.IncrBy(fmt.Sprintf("count%d", w), 1)
				}
				if err != nil {
					t.Errorf("write: %v", err)
					return
				}
			}
		})
	}
	for range 5 {
		if err := e.Compact(); err != nil {
			t.Errorf("Compact: %v", err)
		}
	}
	close(stop)
	wg.Wait()

	want := contents(e)
	e = restart(t, e, dir)
	defer e.Close()
	expectSame(t, "after restart", contents(e), want)
}

func TestEngine_BinaryValuesSurviveCompaction(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	key, value := "bin\xff", "\xff\xfe\x00\n\r|\\n"
	_ = e.Set(key, value)
	if err := e.Compact(); err != nil {
		t.Fatal(err)
	}
	e = restart(t, e, dir)
	defer e.Close()
	if got, _ := e.Get(key); got != value {
		t.Errorf("got %q, want %q", got, value)
	}
}

// On replay the original TTL has passed, but the key was alive when it was
// extended, so it has to be kept.
func TestEngine_ExtendedTTLSurvivesReplayAfterOriginalExpiry(t *testing.T) {
	const ttl = 3 * time.Second // compaction can take over a second on a busy disk
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%v", compact), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			e := openEngine(t, dir)
			_ = e.SetWithTTL("k", "v", ttl)
			if compact {
				if err := e.Compact(); err != nil {
					t.Fatal(err)
				}
			}
			if ok, err := e.Expire("k", time.Hour); !ok || err != nil {
				t.Fatalf("Expire = %v, %v", ok, err)
			}
			time.Sleep(ttl + 50*time.Millisecond)

			e = restart(t, e, dir)
			defer e.Close()
			if got, ok := e.Get("k"); !ok || got != "v" {
				t.Error("key was lost")
			}
		})
	}
}
func TestEngine_ExpireDoesNotRewriteTheValue(t *testing.T) {
	e := openEngine(t, t.TempDir())
	defer e.Close()
	_ = e.Set("big", strings.Repeat("x", 1<<20))
	before := e.wal.Size()
	for range 100 {
		if _, err := e.Expire("big", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if grown := e.wal.Size() - before; grown > 10_000 {
		t.Errorf("100 EXPIREs of a 1 MB value added %d bytes to the WAL", grown)
	}
}

func TestEngine_DirectoryCanOnlyBeOpenedOnce(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	if second, err := New(Options{WALPath: dir}); err == nil {
		second.Close()
		t.Error("two engines opened the same directory")
	}
	e = restart(t, e, dir) // the lock is released on close
	e.Close()
}

// legacyDir returns a directory with files written by the v0.6.0 release
func legacyDir(t *testing.T) string {
	t.Helper()
	return crash(t, filepath.Join("..", "legacy", "testdata", "v0.6.0"))
}

func checkImported(t *testing.T, e *Engine) {
	t.Helper()
	want := map[string]string{
		"plain":        "value",
		"spaces":       "hello big world",
		"json":         `{"text":"line1\nline2","path":"C:\\new"}`,
		"pipes":        `a|b\|c`,
		"unicode":      "héllo ✓",
		"replaced":     "new",
		"ttl-snapshot": "long",
		"ttl-wal":      "long",
		"expire-cmd":   "v",
		"counter":      "2",
		"binary":       "\xff\xfe\x00\x01",
		"windows":      `C:\new\table`,
	}
	got := contents(e)
	for k, v := range want {
		if got[k].Value != v {
			t.Errorf("%s = %q, want %q", k, got[k].Value, v)
		}
		hasTTL := got[k].ExpiresAt != 0
		if wantTTL := strings.HasPrefix(k, "ttl-") || k == "expire-cmd"; hasTTL != wantTTL {
			t.Errorf("%s has a TTL: %v, want %v", k, hasTTL, wantTTL)
		}
	}
	if len(got) != len(want) { // "deleted" and "expired" must be gone
		t.Errorf("got %d keys, want %d", len(got), len(want))
	}
}

func TestEngine_ImportsV060Data(t *testing.T) {
	dir := legacyDir(t)
	e := openEngine(t, dir)
	checkImported(t, e)
	_ = e.Set("after", "import")

	const files = "kvlite-0000000001.wal kvlite.lock kvlite.snap kvlite.snapshot.imported kvlite.wal.imported"
	if got := fileNames(t, dir); got != files {
		t.Errorf("files after import: %s\nwant: %s", got, files)
	}

	// Not imported again on the next start
	e = restart(t, e, dir)
	defer e.Close()
	if got, _ := e.Get("after"); got != "import" {
		t.Errorf("after = %q, want import", got)
	}
	_, _ = e.Delete("after")
	checkImported(t, e)
}

func TestEngine_FinishesInterruptedImport(t *testing.T) {
	complete := legacyDir(t)
	openEngine(t, complete).Close()

	// The snapshot was saved, but the old files were not renamed yet
	dir := legacyDir(t)
	snap, err := os.ReadFile(filepath.Join(complete, "kvlite.snap"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kvlite.snap"), snap, 0644); err != nil {
		t.Fatal(err)
	}
	e := openEngine(t, dir)
	defer e.Close()
	checkImported(t, e)
	if names := fileNames(t, dir); !strings.Contains(names, "kvlite.wal.imported") {
		t.Errorf("old files were not renamed: %s", names)
	}
}

func TestEngine_RefusesMixedOldAndNewData(t *testing.T) {
	// An old version was run on a directory that had been imported already
	dir := legacyDir(t)
	openEngine(t, dir).Close()
	if err := os.WriteFile(filepath.Join(dir, "kvlite.wal"), []byte("newer writes"), 0644); err != nil {
		t.Fatal(err)
	}
	if e, err := New(Options{WALPath: dir}); err == nil {
		e.Close()
		t.Fatal("started although writes from the old version would be ignored")
	} else if !strings.Contains(err.Error(), "kvlite 0.6 or older") {
		t.Errorf("unhelpful error: %v", err)
	}
}
