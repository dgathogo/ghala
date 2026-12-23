//go:build windows

package vfs

import (
	"errors"
	"syscall"
)

// ERROR_DIRECTORY (267): returned by Windows when a path has a trailing
// separator on a non-directory file (e.g., "a.db/").
const winErrDirectory syscall.Errno = 267

func isOSNotDirError(err error) bool {
	return errors.Is(err, winErrDirectory)
}
