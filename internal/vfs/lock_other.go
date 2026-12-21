//go:build !(unix && !solaris && !aix && !illumos) && !windows

package vfs

import (
	"fmt"
	"os"
)

func lockFileOS(_ *os.File, mode LockMode) error {
	if mode == LockNone {
		return nil
	}
	return fmt.Errorf("%w: OS advisory file locking is unsupported on this platform", ErrNotSupported)
}

func unlockFileOS(*os.File) error {
	return fmt.Errorf("%w: OS advisory file locking is unsupported on this platform", ErrNotSupported)
}
