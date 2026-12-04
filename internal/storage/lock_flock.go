//go:build unix && !solaris && !aix && !illumos

package storage

import (
	"errors"
	"os"
	"runtime"
	"syscall"
)

// lockFile acquires an exclusive, non-blocking advisory lock on f. A second
// process (or a second open file description in this process) that attempts to
// lock the same file receives ErrDatabaseLocked instead of blocking.
func lockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	runtime.KeepAlive(f)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrDatabaseLocked
	}
	return err
}

// lockFileShared acquires a shared, non-blocking advisory lock on f so multiple
// read-only openers can proceed concurrently while rejecting any active
// exclusive writer with ErrDatabaseLocked.
func lockFileShared(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	runtime.KeepAlive(f)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrDatabaseLocked
	}
	return err
}

// unlockFile releases the advisory lock held on f.
func unlockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	runtime.KeepAlive(f)
	return err
}
