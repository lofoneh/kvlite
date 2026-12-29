// Package legacy reads the data files of kvlite 0.5 and 0.6: a text WAL and a
// JSON snapshot. It only exists to import them into the current format.
package legacy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"github.com/lofoneh/kvlite/internal/fsutil"
	"github.com/lofoneh/kvlite/internal/record"
)

const (
	walName      = "kvlite.wal"
	snapshotName = "kvlite.snapshot"

	snapshotVersion = 2
	importedSuffix  = ".imported"
)

// Exists reports whether dir holds legacy data. Old versions always created a
// WAL, so an empty file doesn't count.
func Exists(dir string) (bool, error) {
	for _, name := range []string{snapshotName, walName} {
		info, err := os.Stat(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if info.Size() > 0 {
			return true, nil
		}
	}
	return false, nil
}

// Load passes every operation needed to rebuild the legacy data to apply,
// in order. It doesn't change the files.
func Load(dir string, apply func(record.Op) error) error {
	if err := loadSnapshot(filepath.Join(dir, snapshotName), apply); err != nil {
		return fmt.Errorf("failed to import snapshot: %w", err)
	}
	if err := loadWAL(filepath.Join(dir, walName), apply); err != nil {
		return fmt.Errorf("failed to import WAL: %w", err)
	}
	return nil
}

// Archive renames the legacy files so they are kept as a backup but not
// imported again.
func Archive(dir string) error {
	for _, name := range []string{snapshotName, walName} {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		target, err := unusedName(path + importedSuffix)
		if err != nil {
			return err
		}
		if err := os.Rename(path, target); err != nil {
			return fmt.Errorf("failed to archive imported file: %w", err)
		}
		log.Printf("Kept %s as a backup: %s", name, target)
	}
	return fsutil.SyncDir(dir)
}

// unusedName returns path, or path with a number added if it's taken, so an
// earlier backup is never overwritten.
func unusedName(path string) (string, error) {
	for i, candidate := 2, path; ; i++ {
		_, err := os.Lstat(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
		candidate = fmt.Sprintf("%s.%d", path, i)
	}
}

func loadSnapshot(path string, apply func(record.Op) error) error {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()

	var snapshot struct {
		Version  int `json:"version"`
		KeyCount int `json:"key_count"`
		Data     map[string]struct {
			Value     string `json:"value"`
			ExpiresAt int64  `json:"expires_at"`
		} `json:"data"`
	}
	if err := json.NewDecoder(file).Decode(&snapshot); err != nil {
		return err
	}
	if snapshot.Version != snapshotVersion {
		return fmt.Errorf("unsupported version %d (expected %d)", snapshot.Version, snapshotVersion)
	}
	if len(snapshot.Data) != snapshot.KeyCount {
		return fmt.Errorf("found %d keys, expected %d", len(snapshot.Data), snapshot.KeyCount)
	}
	for key, entry := range snapshot.Data {
		op := record.Op{Kind: record.Set, Key: key, Value: entry.Value, ExpiresAt: entry.ExpiresAt}
		if err := apply(op); err != nil {
			return err
		}
	}
	return nil
}
