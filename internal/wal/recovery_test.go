// internal/wal/recovery_test.go
package wal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openWAL(t *testing.T, dir string) *WAL {
	t.Helper()
	w, err := New(Options{Path: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return w
}

func replayAll(t *testing.T, w *WAL) []*Record {
	t.Helper()
	var got []*Record
	if err := w.Replay(func(r *Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	return got
}

func appendRaw(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteString(data); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestRecord_BackslashSequencesRoundTrip(t *testing.T) {
	values := []string{
		`{"text":"line1\nline2"}`,
		`C:\new\table`,
		`\`,
		`\\`,
		`\n`,
		`\\n`,
		`\|`,
		`trailing\`,
		"real\nnewline and literal \\n",
		"carriage\rreturn",
	}
	for _, v := range values {
		decoded, err := Decode(NewRecord(OpSet, v, v).Encode())
		if err != nil {
			t.Errorf("Decode(%q): %v", v, err)
			continue
		}
		if decoded.Key != v || decoded.Value != v {
			t.Errorf("round trip of %q: got key %q, value %q", v, decoded.Key, decoded.Value)
		}
	}
}

func TestWAL_ReplaysRecordLargerThanScannerDefault(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("x", 4*1024*1024) // the server's command-size limit

	w := openWAL(t, dir)
	defer w.Close()
	if err := w.Write(NewRecord(OpSet, "big", big)); err != nil {
		t.Fatalf("Write: %v", err)
	}

	got := replayAll(t, w)
	if len(got) != 1 || got[0].Value != big {
		t.Fatalf("large record did not survive replay (got %d records)", len(got))
	}

	all, err := ReadAll(w.Path())
	if err != nil || len(all) != 1 {
		t.Fatalf("ReadAll: %d records, err %v", len(all), err)
	}
}

func TestWAL_TornFinalRecordIsDroppedAndAppendsStillWork(t *testing.T) {
	dir := t.TempDir()

	w := openWAL(t, dir)
	_ = w.Write(NewRecord(OpSet, "a", "1"))
	_ = w.Write(NewRecord(OpSet, "b", "2"))
	w.Close()

	// Simulate a crash partway through appending a third record.
	torn := NewRecord(OpSet, "c", "3").Encode()
	appendRaw(t, filepath.Join(dir, "kvlite.wal"), torn[:len(torn)/2])

	w = openWAL(t, dir)
	if got := replayAll(t, w); len(got) != 2 {
		t.Fatalf("got %d records, want the 2 intact ones", len(got))
	}

	// The torn bytes must be gone, or this record would be glued onto them.
	if err := w.Write(NewRecord(OpSet, "d", "4")); err != nil {
		t.Fatalf("Write after repair: %v", err)
	}
	w.Close()

	w = openWAL(t, dir)
	defer w.Close()
	got := replayAll(t, w)
	if len(got) != 3 || got[2].Key != "d" {
		t.Fatalf("got %d records after repair and append, want 3 ending in d", len(got))
	}
}

func TestWAL_CorruptionBeforeTheEndIsStillAnError(t *testing.T) {
	dir := t.TempDir()

	w := openWAL(t, dir)
	defer w.Close()
	_ = w.Write(NewRecord(OpSet, "a", "1"))
	appendRaw(t, w.Path(), "garbage\n")
	_ = w.Write(NewRecord(OpSet, "b", "2"))

	if err := w.Replay(func(*Record) error { return nil }); err == nil {
		t.Fatal("expected mid-file corruption to be reported, not skipped")
	}
}
