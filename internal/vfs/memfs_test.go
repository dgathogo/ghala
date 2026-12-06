package vfs_test

import (
	"bytes"
	"errors"
	"io"
	"math"
	"testing"

	"ghala.dev/internal/vfs"
)

func TestMemFS_Contract(t *testing.T) {
	runWritableFSContractSuite(t, func(t *testing.T) (vfs.FS, string) {
		t.Helper()
		return vfs.NewMemFS(), ""
	})
}

func TestMemFS_VirtualPathNormalization(t *testing.T) {
	m := vfs.NewMemFS()
	if err := m.MkdirAll("/sub/dir"); err != nil {
		t.Fatalf("MkdirAll leading slash: %v", err)
	}
	f, err := m.Open("/sub/dir/data.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("Open leading slash: %v", err)
	}
	if _, err := f.WriteAt([]byte("mem"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	_ = f.Close()

	// Equivalent relative path opens the same file.
	r, err := m.Open("sub/dir/data.db", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("Open relative: %v", err)
	}
	buf := make([]byte, 3)
	if n, err := r.ReadAt(buf, 0); err != nil || n != 3 || !bytes.Equal(buf, []byte("mem")) {
		t.Fatalf("ReadAt: n=%d err=%v buf=%q", n, err, buf)
	}
	_ = r.Close()

	if _, err := m.Open("/", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("Open root '/': got %v, want ErrIsDir", err)
	}
	if _, err := m.Open("../escape", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("Open escape: got %v, want ErrInvalidOptions", err)
	}

	// Regression: extreme int64 offset must return ErrInvalidOffset instead of panicking.
	w, err := m.Open("overflow.db", vfs.OpenOptions{Create: true})
	if err != nil {
		t.Fatalf("Open overflow: %v", err)
	}
	if _, err := w.WriteAt([]byte("12345678"), math.MaxInt64-1); !errors.Is(err, vfs.ErrInvalidOffset) {
		t.Fatalf("WriteAt near MaxInt64: got %v, want ErrInvalidOffset", err)
	}
	if n, err := w.ReadAt(make([]byte, 8), math.MaxInt64-1); !errors.Is(err, io.EOF) || n != 0 {
		t.Fatalf("ReadAt near MaxInt64: got n=%d err=%v, want 0, io.EOF", n, err)
	}
	_ = w.Close()

	// Ancestor regular-file checks on Stat/Remove/SyncDir/Rename.
	if _, err := m.Stat("overflow.db/child"); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("Stat under file: %v", err)
	}
	if err := m.Remove("overflow.db/child"); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("Remove under file: %v", err)
	}
	if err := m.SyncDir("overflow.db/child"); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("SyncDir under file: %v", err)
	}
	if err := m.Rename("overflow.db/child", "dest.db"); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("Rename src under file: %v", err)
	}
}
