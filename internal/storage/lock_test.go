//go:build unix && !solaris && !aix && !illumos

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"ghala.dev/internal/page"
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

func TestFileManager_ReadOnlySharedLockAndGuards(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.ghala")
	if _, err := OpenFileManagerReadOnly(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenFileManagerReadOnly missing = %v, want os.ErrNotExist", err)
	}

	path := filepath.Join(dir, "shared.ghala")
	rw, err := OpenFileManager(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager rw: %v", err)
	}
	pg := make([]byte, page.PageSize)
	if err := rw.WritePage(0, pg); err != nil {
		_ = rw.Close()
		t.Fatalf("WritePage seed: %v", err)
	}

	// Read-only open fails with ErrDatabaseLocked while exclusive writer holds lock.
	if ro, rerr := OpenFileManagerReadOnly(path); !errors.Is(rerr, ErrDatabaseLocked) {
		if ro != nil {
			_ = ro.Close()
		}
		_ = rw.Close()
		t.Fatalf("OpenFileManagerReadOnly while RW open = %v, want ErrDatabaseLocked", rerr)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("close rw: %v", err)
	}

	// Two read-only openers succeed concurrently via shared LOCK_SH.
	ro1, err := OpenFileManagerReadOnly(path)
	if err != nil {
		t.Fatalf("OpenFileManagerReadOnly #1: %v", err)
	}
	ro2, err := OpenFileManagerReadOnly(path)
	if err != nil {
		_ = ro1.Close()
		t.Fatalf("OpenFileManagerReadOnly #2: %v", err)
	}

	// Mutating operations are rejected with ErrReadOnly.
	if err := ro1.WritePage(0, pg); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ro1.WritePage = %v, want ErrReadOnly", err)
	}
	if err := ro1.Truncate(1); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ro1.Truncate = %v, want ErrReadOnly", err)
	}
	if err := ro1.Sync(); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ro1.Sync = %v, want ErrReadOnly", err)
	}

	// RW open is rejected while shared lock is held.
	if rw2, werr := OpenFileManager(path, os.O_RDWR); !errors.Is(werr, ErrDatabaseLocked) {
		if rw2 != nil {
			_ = rw2.Close()
		}
		t.Fatalf("OpenFileManager while RO open = %v, want ErrDatabaseLocked", werr)
	}

	if err := ro1.Close(); err != nil {
		t.Fatalf("close ro1: %v", err)
	}
	if err := ro2.Close(); err != nil {
		t.Fatalf("close ro2: %v", err)
	}

	// Once all RO handles close, RW open succeeds again.
	rw3, err := OpenFileManager(path, os.O_RDWR)
	if err != nil {
		t.Fatalf("reopen RW after RO close: %v", err)
	}
	_ = rw3.Close()
}
