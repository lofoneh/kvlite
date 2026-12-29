//go:build !windows

package fsutil

import (
	"io"
	"log"
)

// unlocked is used where the filesystem doesn't support locking
func unlocked(path string, reason error) io.Closer {
	log.Printf("Warning: can't lock %s (%v); make sure no other kvlite process uses this directory", path, reason)
	return io.NopCloser(nil)
}
