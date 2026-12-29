// internal/wal/wal_test.go
package wal

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lofoneh/kvlite/internal/record"
)

func set(key, value string) record.Op {
	return record.Op{Kind: record.Set, Key: key, Value: value}
}

// open opens the log and returns the keys of the operations it replayed
func open(dir string, firstSeq uint64) (*WAL, []string, error) {
	var keys []string
	w, err := Open(Options{Dir: dir, FirstSeq: firstSeq}, func(op record.Op) error {
		keys = append(keys, op.Key)
		return nil
	})
	return w, keys, err
}

func mustOpen(t *testing.T, dir string, firstSeq uint64) (*WAL, []string) {
	t.Helper()
	w, keys, err := open(dir, firstSeq)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return w, keys
}

func mustAppend(t *testing.T, w *WAL, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if err := w.Append(set(k, "v")); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
}

func mustRotate(t *testing.T, w *WAL) uint64 {
	t.Helper()
	seq, err := w.Rotate()
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	return seq
}

func expectKeys(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("replayed %q, want %q", got, want)
	}
}

func appendRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
}

func TestWAL_WriteAndReplay(t *testing.T) {
	dir := t.TempDir()
	w, keys := mustOpen(t, dir, 1)
	expectKeys(t, keys)

	want := []record.Op{
		{Kind: record.Set, Key: "a", Value: "\xff\n\\n", ExpiresAt: 99},
		{Kind: record.Expire, Key: "a", ExpiresAt: 100},
		{Kind: record.Delete, Key: "a"},
		{Kind: record.Clear},
		{Kind: record.Set, Key: "big", Value: strings.Repeat("x", 5<<20)},
	}
	for _, op := range want[:2] {
		if err := w.Append(op); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Append(want[2:]...); err != nil { // one record, three operations
		t.Fatal(err)
	}
	if w.Records() != 3 {
		t.Errorf("Records = %d, want 3", w.Records())
	}
	size := w.Size()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	var got []record.Op
	w, err := Open(Options{Dir: dir, FirstSeq: 1}, func(op record.Op) error {
		got = append(got, op)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("replayed %d operations that differ from the %d written", len(got), len(want))
	}
	if w.Records() != 3 || w.Size() != size {
		t.Errorf("after reopening: %d records, %d bytes; want 3, %d", w.Records(), w.Size(), size)
	}
}

func TestWAL_RotateAndRemove(t *testing.T) {
	dir := t.TempDir()
	w, _ := mustOpen(t, dir, 1)
	mustAppend(t, w, "a", "b")
	if seq := mustRotate(t, w); seq != 2 {
		t.Errorf("Rotate = %d, want 2", seq)
	}
	mustAppend(t, w, "c")
	if w.Records() != 3 {
		t.Errorf("Records = %d, want 3 across both segments", w.Records())
	}
	w.Close()

	// Both segments are needed until a snapshot replaces the first
	w, keys := mustOpen(t, dir, 1)
	expectKeys(t, keys, "a", "b", "c")
	if err := w.RemoveBefore(2); err != nil {
		t.Fatal(err)
	}
	if w.Records() != 1 {
		t.Errorf("Records = %d, want 1", w.Records())
	}
	mustAppend(t, w, "d")
	w.Close()

	w, keys = mustOpen(t, dir, 2)
	expectKeys(t, keys, "c", "d")
	w.Close()
}

func TestWAL_OpenRemovesSegmentsCoveredBySnapshot(t *testing.T) {
	dir := t.TempDir()
	w, _ := mustOpen(t, dir, 1)
	mustAppend(t, w, "old")
	mustRotate(t, w)
	mustAppend(t, w, "new")
	w.Close()

	w, keys := mustOpen(t, dir, 2)
	defer w.Close()
	expectKeys(t, keys, "new")
	if _, err := os.Stat(segmentPath(dir, 1)); err == nil {
		t.Error("segment 1 was not removed")
	}
}

func TestWAL_MissingSegmentIsAnError(t *testing.T) {
	setup := func(t *testing.T) string {
		dir := t.TempDir()
		w, _ := mustOpen(t, dir, 1)
		mustRotate(t, w)
		mustRotate(t, w)
		w.Close()
		return dir
	}
	for _, missing := range []uint64{1, 2} {
		dir := setup(t)
		os.Remove(segmentPath(dir, missing))
		if _, _, err := open(dir, 1); err == nil {
			t.Errorf("opened a log without segment %d", missing)
		}
	}
	if _, _, err := open(t.TempDir(), 5); err == nil {
		t.Error("opened an empty directory although a snapshot expects segment 5")
	}
}

func TestWAL_TornFinalRecord(t *testing.T) {
	dir := t.TempDir()
	w, _ := mustOpen(t, dir, 1)
	mustAppend(t, w, "a", "b")
	size := w.Size()
	w.Close()

	frame, err := record.AppendFrame(nil, set("torn", "value"))
	if err != nil {
		t.Fatal(err)
	}
	appendRaw(t, segmentPath(dir, 1), frame[:len(frame)-3])

	w, keys := mustOpen(t, dir, 1)
	expectKeys(t, keys, "a", "b")
	if w.Size() != size {
		t.Errorf("Size = %d, want %d", w.Size(), size)
	}
	mustAppend(t, w, "c")
	w.Close()

	w, keys = mustOpen(t, dir, 1)
	defer w.Close()
	expectKeys(t, keys, "a", "b", "c")
}

func TestWAL_CrashWhileCreatingSegment(t *testing.T) {
	for name, contents := range map[string][]byte{
		"empty file":     {},
		"partial header": []byte(magic[:5]),
		"zeros":          make([]byte, 4096),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			w, _ := mustOpen(t, dir, 1)
			mustAppend(t, w, "a")
			w.Close()
			if err := os.WriteFile(segmentPath(dir, 2), contents, 0644); err != nil {
				t.Fatal(err)
			}

			w, keys := mustOpen(t, dir, 1)
			expectKeys(t, keys, "a")
			mustAppend(t, w, "b")
			w.Close()

			w, keys = mustOpen(t, dir, 1)
			defer w.Close()
			expectKeys(t, keys, "a", "b")
		})
	}
}

func TestWAL_DamageIsReportedAndLeftAlone(t *testing.T) {
	tests := map[string]func(t *testing.T, dir string){
		"changed byte": func(t *testing.T, dir string) {
			data, _ := os.ReadFile(segmentPath(dir, 1))
			data[headerSize+14] ^= 1
			_ = os.WriteFile(segmentPath(dir, 1), data, 0644)
		},
		"incomplete segment that isn't the last": func(t *testing.T, dir string) {
			info, _ := os.Stat(segmentPath(dir, 1))
			_ = os.Truncate(segmentPath(dir, 1), info.Size()-1)
		},
		"renamed segment": func(t *testing.T, dir string) {
			data, _ := os.ReadFile(segmentPath(dir, 1))
			_ = os.WriteFile(segmentPath(dir, 2), data, 0644)
		},
		"newer format": func(t *testing.T, dir string) {
			data, _ := os.ReadFile(segmentPath(dir, 2))
			data[7]++
			_ = os.WriteFile(segmentPath(dir, 2), data, 0644)
		},
	}
	for name, damage := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			w, _ := mustOpen(t, dir, 1)
			mustAppend(t, w, "a", "b")
			mustRotate(t, w)
			mustAppend(t, w, "c")
			w.Close()

			damage(t, dir)
			before1, _ := os.ReadFile(segmentPath(dir, 1))
			before2, _ := os.ReadFile(segmentPath(dir, 2))
			if _, _, err := open(dir, 1); err == nil {
				t.Fatal("damage was not reported")
			}
			after1, _ := os.ReadFile(segmentPath(dir, 1))
			after2, _ := os.ReadFile(segmentPath(dir, 2))
			if !reflect.DeepEqual([][]byte{before1, before2}, [][]byte{after1, after2}) {
				t.Error("Open changed a damaged log")
			}
		})
	}
}

func TestWAL_TooLargeRecordDoesNotBreakTheLog(t *testing.T) {
	w, _ := mustOpen(t, t.TempDir(), 1)
	defer w.Close()
	big := set("k", strings.Repeat("x", 1<<20))
	err := w.Append(slices.Repeat([]record.Op{big}, record.MaxPayload>>20)...)
	if !errors.Is(err, record.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	mustAppend(t, w, "still works")
}

// If a failed write can't be undone, later records would end up behind a
// damaged one and be lost, so the log has to stop.
func TestWAL_StopsAfterUnrecoverableError(t *testing.T) {
	dir := t.TempDir()
	w, _ := mustOpen(t, dir, 1)
	mustAppend(t, w, "a")
	w.file.Close() // makes every write, truncate and flush fail

	if err := w.Append(set("b", "v")); err == nil {
		t.Fatal("Append reported success")
	}
	if w.Err() == nil {
		t.Error("Err = nil after an unrecoverable error")
	}
	if err := w.Append(set("c", "v")); err == nil {
		t.Error("the log accepted another write")
	}
	if _, err := w.Rotate(); err == nil {
		t.Error("the log started a new segment")
	}
	if w.Records() != 1 {
		t.Errorf("Records = %d, want 1", w.Records())
	}
	w.Close()

	w, keys := mustOpen(t, dir, 1)
	defer w.Close()
	expectKeys(t, keys, "a")
}

func TestWAL_RefusesWritesAfterClose(t *testing.T) {
	w, _ := mustOpen(t, t.TempDir(), 1)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(set("k", "v")); err == nil {
		t.Error("Append succeeded on a closed WAL")
	}
}

func TestWAL_ConcurrentUse(t *testing.T) {
	dir := t.TempDir()
	w, _ := mustOpen(t, dir, 1)

	const writers, each = 4, 200
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			for j := range each {
				if err := w.Append(set(fmt.Sprintf("%d-%d", i, j), "v")); err != nil {
					t.Errorf("Append: %v", err)
				}
			}
		})
	}
	wg.Go(func() {
		for range 5 {
			if err := w.Sync(); err != nil {
				t.Errorf("Sync: %v", err)
			}
			if _, err := w.Rotate(); err != nil {
				t.Errorf("Rotate: %v", err)
			}
		}
	})
	wg.Wait()
	w.Close()

	w, keys := mustOpen(t, dir, 1)
	defer w.Close()
	if len(keys) != writers*each {
		t.Errorf("replayed %d records, want %d", len(keys), writers*each)
	}
}

func benchmarkAppend(b *testing.B, syncMode bool) {
	w, err := Open(Options{Dir: b.TempDir(), FirstSeq: 1, SyncMode: syncMode}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := w.Append(set("key", "value")); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWAL_Write(b *testing.B)     { benchmarkAppend(b, false) }
func BenchmarkWAL_WriteSync(b *testing.B) { benchmarkAppend(b, true) }
