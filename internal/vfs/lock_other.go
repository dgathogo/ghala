//go:build !(unix && !solaris && !aix && !illumos) && !windows

package vfs

import "os"

func lockFileOS(*os.File, LockMode) error { return nil }

func unlockFileOS(*os.File) error { return nil }
