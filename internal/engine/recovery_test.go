// internal/engine/recovery_test.go
package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/record"
)

func openEngine(t *testing.T, dir string) *Engine {
	t.Helper()
	e, err := New(Options{WALPath: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e
}

// restart closes e and opens a new engine on the same directory.
func restart(t *testing.T, e *Engine, dir string) *Engine {
	t.Helper()
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return openEngine(t, dir)
}

func TestEngine_RestartsWithAwkwardValues(t *testing.T) {
	values := map[string]string{
		"json":    `{"text":"line1\nline2"}`,
		"winpath": `C:\new\folder`,
		"large":   strings.Repeat("v", 200*1024),
	}
	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			e := openEngine(t, dir)
			if err := e.Set("k", value); err != nil {
				t.Fatalf("Set: %v", err)
			}
			e = restart(t, e, dir)
			defer e.Close()
			if got, ok := e.Get("k"); !ok || got != value {
				t.Errorf("value changed across restart (found %v, %d bytes, want %d)", ok, len(got), len(value))
			}
		})
	}
}

func TestEngine_RestartsAfterTornWrite(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	_ = e.Set("safe", "yes")
	e.Close()

	frame, err := record.AppendFrame(nil, record.Op{Kind: record.Set, Key: "half", Value: "written"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "kvlite-0000000001.wal"), os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(frame[:len(frame)/2])
	f.Close()

	e = openEngine(t, dir)
	defer e.Close()
	if got, _ := e.Get("safe"); got != "yes" {
		t.Errorf("safe = %q, want yes", got)
	}
}

func TestEngine_ExpiredOverwriteDoesNotResurrectOldValue(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("old value in snapshot=%v", compact), func(t *testing.T) {
			dir := t.TempDir()
			e := openEngine(t, dir)
			_ = e.Set("k", "old")
			if compact {
				if err := e.Compact(); err != nil {
					t.Fatalf("Compact: %v", err)
				}
			}
			_ = e.SetWithTTL("k", "new", time.Millisecond)
			time.Sleep(10 * time.Millisecond)

			e = restart(t, e, dir)
			defer e.Close()
			if got, ok := e.Get("k"); ok {
				t.Errorf("expired key came back as %q", got)
			}
		})
	}
}

func TestEngine_ExpireSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	_ = e.Set("k", "v")
	if ok, err := e.Expire("k", time.Hour); !ok || err != nil {
		t.Fatalf("Expire = %v, %v", ok, err)
	}

	e = restart(t, e, dir)
	defer e.Close()
	if got := e.TTL("k"); got <= 0 || got > time.Hour {
		t.Errorf("TTL after restart = %v, want in (0, 1h]", got)
	}
	if got, _ := e.Get("k"); got != "v" {
		t.Errorf("value = %q, want v", got)
	}
}

func TestEngine_PersistSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	_ = e.SetWithTTL("k", "v", 50*time.Millisecond)
	if ok, err := e.Persist("k"); !ok || err != nil {
		t.Fatalf("Persist = %v, %v", ok, err)
	}
	if ok, err := e.Persist("k"); ok || err != nil {
		t.Errorf("Persist without a TTL = %v, %v; want false", ok, err)
	}
	time.Sleep(80 * time.Millisecond)

	e = restart(t, e, dir)
	defer e.Close()
	if got, ok := e.Get("k"); !ok || got != "v" {
		t.Errorf("persisted key lost on restart (found %v, value %q)", ok, got)
	}
}

func TestEngine_IncrAndAppendKeepTTL(t *testing.T) {
	dir := t.TempDir()
	e := openEngine(t, dir)
	_, _ = e.IncrBy("n", 1)
	_, _ = e.Expire("n", time.Hour)
	_ = e.SetWithTTL("s", "a", time.Hour)

	if _, err := e.IncrBy("n", 1); err != nil {
		t.Fatalf("IncrBy: %v", err)
	}
	if _, err := e.Append("s", "b"); err != nil {
		t.Fatalf("Append: %v", err)
	}

	check := func(when string) {
		for _, k := range []string{"n", "s"} {
			if got := e.TTL(k); got <= 0 || got > time.Hour {
				t.Errorf("%s: TTL(%s) = %v, want in (0, 1h]", when, k, got)
			}
		}
	}
	check("before restart")
	e = restart(t, e, dir)
	defer e.Close()
	check("after restart")
}

func trackedKeys(e *Engine) int {
	return e.analytics.GetGlobalStats()["total_keys"].(int)
}

func TestEngine_AnalyticsMemoryIsBoundedByLiveKeys(t *testing.T) {
	e, err := New(Options{WALPath: t.TempDir(), EnableAnalytics: true, TTLCheckInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	for i := range 500 {
		e.Get(fmt.Sprintf("missing:%d", i))
	}
	if n := trackedKeys(e); n != 0 {
		t.Errorf("tracking %d keys that never existed", n)
	}
	if n := e.analytics.GetGlobalStats()["total_reads"].(int64); n != 500 {
		t.Errorf("total_reads = %d, want misses to still count (500)", n)
	}

	_ = e.Set("deleted", "v")
	_, _ = e.Delete("deleted")
	if n := trackedKeys(e); n != 0 {
		t.Errorf("tracking %d keys after delete, want 0", n)
	}

	_ = e.Set("live", "v")
	for i := range 100 {
		_ = e.SetWithTTL(fmt.Sprintf("window:%d", i), "v", time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if err := e.Compact(); err != nil {
		t.Fatal(err)
	}
	if n := trackedKeys(e); n != 1 {
		t.Errorf("tracking %d keys after expiry and compaction, want 1", n)
	}

	_ = e.Clear()
	if n := trackedKeys(e); n != 0 {
		t.Errorf("tracking %d keys after clear, want 0", n)
	}
}
