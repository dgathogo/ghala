//go:build !(unix && !solaris && !aix && !illumos) && !windows

package storage

import "os"

// lockFile is a no-op on platforms without an advisory-lock implementation.
// Concurrent multi-process access is not guarded on these platforms.
func lockFile(*os.File) error { return nil }

// lockFileShared is a no-op on platforms without an advisory-lock implementation.
func lockFileShared(*os.File) error { return nil }

// unlockFile is a no-op on platforms without an advisory-lock implementation.
func unlockFile(*os.File) error { return nil }
