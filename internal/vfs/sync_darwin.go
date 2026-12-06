//go:build darwin

package vfs

import (
	"errors"
	"os"
	"syscall"
)

func syncOSCache(f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var sysErr error
	if err := rc.Control(func(fd uintptr) {
		for {
			sysErr = syscall.Fsync(int(fd))
			if !errors.Is(sysErr, syscall.EINTR) {
				break
			}
		}
	}); err != nil {
		return err
	}
	return sysErr
}

func syncFullMedia(f *os.File) error {
	return f.Sync()
}
