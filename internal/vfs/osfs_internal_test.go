package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestMapOSPathAndOpenError(t *testing.T) {
	dir := t.TempDir()
	regFile := filepath.Join(dir, "a.db")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if err := mapOSPathError("", nil); err != nil {
		t.Fatalf("mapOSPathError(nil) = %v, want nil", err)
	}
	if err := mapOSOpenError("", nil); err != nil {
		t.Fatalf("mapOSOpenError(nil) = %v, want nil", err)
	}

	for _, p := range []string{
		filepath.Join(regFile, "child"),
		filepath.Join(regFile, "deep", "child"),
		regFile + string(filepath.Separator),
	} {
		got := mapOSPathError(p, os.ErrNotExist)
		if !errors.Is(got, ErrNotDir) || !errors.Is(got, os.ErrNotExist) {
			t.Fatalf("mapOSPathError(%q, ErrNotExist) = %v, want ErrNotDir + os.ErrNotExist", p, got)
		}
	}

	for _, p := range []string{
		filepath.Join(dir, "missing", "child"),
		filepath.Join(dir, "missing.db"),
	} {
		got := mapOSPathError(p, os.ErrNotExist)
		if !errors.Is(got, ErrNotExist) || errors.Is(got, ErrNotDir) {
			t.Fatalf("mapOSPathError(%q, ErrNotExist) = %v, want ErrNotExist (and not ErrNotDir)", p, got)
		}
	}

	dirErr := mapOSOpenError(dir, os.ErrPermission)
	if !errors.Is(dirErr, ErrIsDir) || !errors.Is(dirErr, os.ErrPermission) {
		t.Fatalf("mapOSOpenError(dir, ErrPermission) = %v, want ErrIsDir + os.ErrPermission", dirErr)
	}
	fileErr := mapOSOpenError(regFile, os.ErrPermission)
	if errors.Is(fileErr, ErrIsDir) || !errors.Is(fileErr, os.ErrPermission) {
		t.Fatalf("mapOSOpenError(file, ErrPermission) = %v, want os.ErrPermission (and not ErrIsDir)", fileErr)
	}

	// Simulate Windows ERROR_PATH_NOT_FOUND, where syscall.ENOTDIR matches os.ErrNotExist.
	winPathNotFound := errors.Join(os.ErrNotExist, syscall.ENOTDIR)
	missingParent := filepath.Join(dir, "nope", "child.db")
	if got := mapOSPathError(
		missingParent,
		winPathNotFound,
	); !errors.Is(got, ErrNotExist) ||
		errors.Is(got, ErrNotDir) {
		t.Fatalf("mapOSPathError(%q, winPathNotFound) = %v, want ErrNotExist (and not ErrNotDir)", missingParent, got)
	}
	fileAncestor := filepath.Join(regFile, "child")
	if got := mapOSPathError(fileAncestor, winPathNotFound); !errors.Is(got, ErrNotDir) {
		t.Fatalf("mapOSPathError(%q, winPathNotFound) = %v, want ErrNotDir", fileAncestor, got)
	}
	if got := mapOSPathError(regFile, winPathNotFound); !errors.Is(got, ErrNotDir) {
		t.Fatalf("mapOSPathError(%q, winPathNotFound) = %v, want ErrNotDir", regFile, got)
	}
}
