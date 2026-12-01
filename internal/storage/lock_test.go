//go:build unix && !solaris && !aix && !illumos

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestFileManager_ExclusiveLock verifies that a second open of the same file is
// rejected with ErrDatabaseLocked while the first handle is open, and that the
// lock is released once the first handle is closed.
func TestFileManager_ExclusiveLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked.ghala")

	first, err := OpenFileManager(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("first open failed: %v", err)
	}

	second, err := OpenFileManager(path, os.O_CREATE|os.O_RDWR)
	if err == nil {
		_ = second.Close()
		t.Fatal("second open succeeded; expected ErrDatabaseLocked")
	}
	if !errors.Is(err, ErrDatabaseLocked) {
		t.Fatalf("second open error = %v, want ErrDatabaseLocked", err)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("close first failed: %v", err)
	}

	third, err := OpenFileManager(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("reopen after close failed: %v", err)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("close third failed: %v", err)
	}
}
