// internal/snapshot/snapshot_test.go
package snapshot

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lofoneh/kvlite/internal/record"
)

func set(key, value string, expiresAt int64) record.Op {
	return record.Op{Kind: record.Set, Key: key, Value: value, ExpiresAt: expiresAt}
}

func write(t *testing.T, dir string, seq uint64, ops ...record.Op) {
	t.Helper()
	info := Info{WALSeq: seq, Keys: len(ops), CreatedAt: time.Now()}
	if err := Write(dir, info, slices.Values(ops)); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

func loadAll(dir string) (*Info, []record.Op, error) {
	var ops []record.Op
	info, err := Load(dir, func(op record.Op) error {
		ops = append(ops, op)
		return nil
	})
	return info, ops, err
}

func TestSnapshot_RoundTrip(t *testing.T) {
	many := make([]record.Op, 20000)
	for i := range many {
		many[i] = set(fmt.Sprintf("key:%d", i), strings.Repeat("v", i%50), int64(i))
	}
	for name, ops := range map[string][]record.Op{
		"empty":       nil,
		"binary data": {set("\xff\x00k", "\xff\xfe\n\\n|", 0), set("", "", 7)},
		"many keys":   many,
		"large values": {set("small", "x", 0), set("big", strings.Repeat("b", 3*batchSize), 0),
			set("exact", strings.Repeat("e", batchSize), 0), set("last", "y", 0)},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, 42, ops...)
			info, got, err := loadAll(dir)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if info.WALSeq != 42 || info.Keys != len(ops) || time.Since(info.CreatedAt) > time.Minute {
				t.Errorf("info = %+v", info)
			}
			if !reflect.DeepEqual(got, ops) {
				t.Errorf("got %d ops that differ from the %d written", len(got), len(ops))
			}
		})
	}
}

func TestSnapshot_NoneExists(t *testing.T) {
	if info, _, err := loadAll(t.TempDir()); info != nil || err != nil {
		t.Errorf("Load = %v, %v; want nil, nil", info, err)
	}
}

func TestSnapshot_FailedWriteKeepsTheOldOne(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, 1, set("k", "old", 0))

	wrongCount := Info{WALSeq: 2, Keys: 5}
	if err := Write(dir, wrongCount, slices.Values([]record.Op{set("k", "new", 0)})); err == nil {
		t.Fatal("expected an error for a wrong key count")
	}
	info, got, err := loadAll(dir)
	if err != nil || info.WALSeq != 1 || got[0].Value != "old" {
		t.Errorf("after a failed write: %+v, %v, %v", info, got, err)
	}
	if files, _ := os.ReadDir(dir); len(files) != 1 {
		t.Errorf("%d files left behind, want only the snapshot", len(files))
	}
}

func TestSnapshot_LoadRemovesUnfinishedFile(t *testing.T) {
	dir := t.TempDir()
	temp := filepath.Join(dir, tempName)
	if err := os.WriteFile(temp, []byte("half"), 0644); err != nil {
		t.Fatal(err)
	}
	if info, _, err := loadAll(dir); info != nil || err != nil {
		t.Errorf("Load = %v, %v; want nil, nil", info, err)
	}
	if _, err := os.Stat(temp); err == nil {
		t.Error("unfinished snapshot was not removed")
	}
}

func TestSnapshot_AnyDamageIsAnError(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, 3, set("a", "1", 0), set("b", strings.Repeat("x", 2*batchSize), 0), set("c", "3", 0))
	path := filepath.Join(dir, fileName)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	check := func(name string, data []byte) {
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadAll(dir); err == nil {
			t.Errorf("%s: damage not detected", name)
		}
	}
	for _, cut := range []int{0, 10, headerSize, headerSize + 5, len(good) / 2, len(good) - 1} {
		check(fmt.Sprintf("cut to %d bytes", cut), good[:cut])
	}
	for _, i := range []int{0, 7, 8, 20, 33, headerSize, headerSize + 14, len(good) / 2, len(good) - 1} {
		damaged := bytes.Clone(good)
		damaged[i] ^= 0x10
		check(fmt.Sprintf("flipped byte %d", i), damaged)
	}
}

func BenchmarkSnapshot_Write(b *testing.B) {
	ops := make([]record.Op, 1000)
	for i := range ops {
		ops[i] = set(fmt.Sprintf("key:%d", i), "value", 0)
	}
	dir := b.TempDir()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Write(dir, Info{WALSeq: 1, Keys: len(ops)}, slices.Values(ops)); err != nil {
			b.Fatal(err)
		}
	}
}
