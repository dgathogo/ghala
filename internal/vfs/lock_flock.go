//go:build unix && !solaris && !aix && !illumos

package vfs

import (
	"errors"
	"os"
	"runtime"
	"syscall"
)

func lockFileOS(f *os.File, mode LockMode) error {
	how := syscall.LOCK_SH | syscall.LOCK_NB
	if mode == LockExclusive {
		how = syscall.LOCK_EX | syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		runtime.KeepAlive(f)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return ErrLocked
		}
		return err
	}
}

func unlockFileOS(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		runtime.KeepAlive(f)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}
