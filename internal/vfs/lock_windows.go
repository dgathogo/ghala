//go:build windows

package vfs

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
	errorLockViolation      = syscall.Errno(33)

	// High sentinel offset so advisory locking never collides with page I/O.
	winLockOffsetLow  = 0x00000000
	winLockOffsetHigh = 0x7FFFFFFF
)

func lockFileOS(f *os.File, mode LockMode) error {
	flags := uint32(lockfileFailImmediately)
	if mode == LockExclusive {
		flags |= lockfileExclusiveLock
	}
	ol := syscall.Overlapped{
		Offset:     winLockOffsetLow,
		OffsetHigh: winLockOffsetHigh,
	}
	r1, _, err := procLockFileEx.Call(
		f.Fd(),
		uintptr(flags),
		0, 1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	runtime.KeepAlive(f)
	if r1 == 0 {
		if errors.Is(err, errorLockViolation) {
			return ErrLocked
		}
		return err
	}
	return nil
}

func unlockFileOS(f *os.File) error {
	ol := syscall.Overlapped{
		Offset:     winLockOffsetLow,
		OffsetHigh: winLockOffsetHigh,
	}
	r1, _, err := procUnlockFileEx.Call(
		f.Fd(),
		0, 1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	runtime.KeepAlive(f)
	if r1 == 0 {
		return err
	}
	return nil
}
