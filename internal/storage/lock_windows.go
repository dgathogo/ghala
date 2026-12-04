//go:build windows

package storage

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

const (
	lockfileExclusiveLock   = 0x00000002
	lockfileFailImmediately = 0x00000001

	// errorLockViolation is Win32 ERROR_LOCK_VIOLATION, returned by LockFileEx
	// with LOCKFILE_FAIL_IMMEDIATELY when another process holds the lock.
	errorLockViolation = syscall.Errno(33)
)

// lockFile acquires an exclusive, non-blocking lock on the first byte of f. A
// second process that attempts to lock the same file receives ErrDatabaseLocked
// instead of blocking.
func lockFile(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, err := procLockFileEx.Call(
		f.Fd(),
		lockfileExclusiveLock|lockfileFailImmediately,
		0, 1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		if errors.Is(err, errorLockViolation) {
			return ErrDatabaseLocked
		}
		return err
	}
	return nil
}

// lockFileShared acquires a shared, non-blocking lock on the first byte of f.
func lockFileShared(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, err := procLockFileEx.Call(
		f.Fd(),
		lockfileFailImmediately,
		0, 1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	runtime.KeepAlive(f)
	if r1 == 0 {
		if errors.Is(err, errorLockViolation) {
			return ErrDatabaseLocked
		}
		return err
	}
	return nil
}

// unlockFile releases the lock held on f.
func unlockFile(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, err := procUnlockFileEx.Call(
		f.Fd(),
		0, 1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		return err
	}
	return nil
}
