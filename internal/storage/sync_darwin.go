//go:build darwin

package storage

import (
	"os"
	"syscall"
)

// fsyncData flushes f to the operating system's write cache with a plain
// fsync(2). On macOS this stops short of physical media: the drive's volatile
// cache may still lose the data on power failure. os.File.Sync (SyncFile) is
// the stronger F_FULLFSYNC barrier.
func fsyncData(f *os.File) error {
	return syscall.Fsync(int(f.Fd()))
}
