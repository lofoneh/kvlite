//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package fsutil

import (
	"errors"
	"io"
)

func lockFile(path string) (io.Closer, error) {
	return unlocked(path, errors.ErrUnsupported), nil
}
