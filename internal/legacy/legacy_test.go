// internal/legacy/legacy_test.go
package legacy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lofoneh/kvlite/internal/record"
)

// line encodes a record the way kvlite 0.6 did
func line(name, key, value string) string {
	escape := strings.NewReplacer(`\`, `\\`, `|`, `\|`, "\n", `\n`).Replace
	return fmt.Sprintf("1|%s|%s|%s|0|%d\n", name, escape(key), escape(value),
		checksum("1", name, key, value, "0"))
}

func writeWAL(t *testing.T, contents string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, walName), []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func load(dir string) ([]record.Op, error) {
	var ops []record.Op
	err := Load(dir, func(op record.Op) error {
		ops = append(ops, op)
		return nil
	})
	return ops, err
}

func TestLoad_BackslashSequences(t *testing.T) {
	for _, v := range []string{`{"text":"line1\nline2"}`, `C:\new\table`, `\`, `\\`, `\n`, `\\n`, `\|`, `a|b`, "real\nnewline"} {
		ops, err := load(writeWAL(t, line("SET", v, v)))
		if err != nil {
			t.Errorf("%q: %v", v, err)
			continue
		}
		if len(ops) != 1 || ops[0].Key != v || ops[0].Value != v {
			t.Errorf("%q: got %+v", v, ops)
		}
	}
}

func TestLoad_LargeRecordAndTornTail(t *testing.T) {
	big := strings.Repeat("x", 4*1024*1024)
	next := line("SET", "torn", "value")
	ops, err := load(writeWAL(t, line("SET", "big", big)+"\n"+line("DELETE", "a", "")+next[:len(next)/2]))
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 || ops[0].Value != big || ops[1].Kind != record.Delete {
		t.Errorf("got %d ops, want the large SET and the DELETE", len(ops))
	}
}

func TestLoad_ReportsDamage(t *testing.T) {
	good := line("SET", "k", "v")
	for name, contents := range map[string]string{
		"garbage line":   good + "garbage\n" + good,
		"bad checksum":   strings.Replace(good, "|v|", "|w|", 1),
		"pre-0.5 format": "1|SET|k|v|0\n",
	} {
		if _, err := load(writeWAL(t, contents)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestExists_IgnoresEmptyWAL(t *testing.T) {
	if ok, err := Exists(writeWAL(t, "")); ok || err != nil {
		t.Errorf("empty WAL: Exists = %v, %v; want false", ok, err)
	}
	if ok, err := Exists(writeWAL(t, line("CLEAR", "", ""))); !ok || err != nil {
		t.Errorf("Exists = %v, %v; want true", ok, err)
	}
}

func TestArchive_KeepsEarlierBackups(t *testing.T) {
	dir := writeWAL(t, "first")
	if err := Archive(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, walName), []byte("second"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := Archive(dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"kvlite.wal.imported": "first", "kvlite.wal.imported.2": "second"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}
