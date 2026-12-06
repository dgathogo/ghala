package vfs_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"ghala.dev/internal/vfs"
)

func TestOSFS_Contract(t *testing.T) {
	runWritableFSContractSuite(t, func(t *testing.T) (vfs.FS, string) {
		t.Helper()
		return vfs.NewOSFS(), filepath.ToSlash(t.TempDir())
	})
}

func TestOSFS_ErrorsWrapOSAndReadOnlyInfo(t *testing.T) {
	fs := vfs.NewOSFS()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")

	if _, err := fs.Open(missing, vfs.OpenOptions{ReadOnly: true}); !errors.Is(
		err,
		vfs.ErrNotExist,
	) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected wrapped ErrNotExist & os.ErrNotExist, got %v", err)
	}

	roPath := filepath.Join(dir, "perm_ro.db")
	f, err := fs.Open(roPath, vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_ = f.Close()
	if err := os.Chmod(roPath, 0o400); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roPath, 0o600) })

	fi, err := fs.Stat(roPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !fi.ReadOnly() {
		t.Fatalf("expected FileInfo.ReadOnly() == true for 0400 file")
	}
}
