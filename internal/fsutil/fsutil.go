// Package fsutil has the filesystem operations that need care on some platforms.
package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const lockName = "kvlite.lock"

// errLocked is returned by lockFile when another process holds the lock
var errLocked = errors.New("locked")

// LockDir makes sure only one engine uses dir at a time. The lock is released
// by closing it, or by the operating system when the process ends for any
// reason, so a crash can't leave a stale one behind.
func LockDir(dir string) (io.Closer, error) {
	path := filepath.Join(dir, lockName)
	for attempt := 0; ; attempt++ {
		lock, err := lockFile(path)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, errLocked) {
			return nil, fmt.Errorf("failed to lock data directory: %w", err)
		}
		// A server that is being restarted may still be shutting down
		if attempt == 5 {
			return nil, fmt.Errorf("data directory %s is in use by another kvlite process", dir)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// SyncDir flushes a directory, which makes file creations, renames and
// removals in it survive a power failure. Windows has no equivalent.
func SyncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
