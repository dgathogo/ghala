package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

	// Trailing "/." and ".." through a regular file must still detect non-directory ancestors.
	for _, p := range []string{regFile + "/.", regFile + "/..", regFile + "/", regFile + "/../missing"} {
		if !hasNonDirAncestor(p) {
			t.Fatalf("hasNonDirAncestor(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/", "."} {
		if hasNonDirAncestor(p) {
			t.Fatalf("hasNonDirAncestor(%q) = true, want false", p)
		}
	}

	// Multiple consecutive leading ".." segments must not collapse into ".".
	nested := filepath.Join(dir, "d1", "d2")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	t.Chdir(nested)
	if !hasNonDirAncestor(filepath.Join("..", "..", "a.db", "child")) {
		t.Fatalf("hasNonDirAncestor(../../a.db/child) = false, want true")
	}
	if !hasNonDirAncestor(filepath.Join("..", "..", "a.db") + "/.") {
		t.Fatalf("hasNonDirAncestor(../../a.db/.) = false, want true")
	}
	// Non-existent intermediate directory before ".." must NOT collapse onto a.db.
	if hasNonDirAncestor("d2_missing/../../../a.db/child") {
		t.Fatalf("hasNonDirAncestor(d2_missing/../../../a.db/child) = true, want false")
	}
	for _, missingRel := range []string{
		"missing/../a.db",
		"missing/sub/../a.db",
		"missing/sub/../../a.db",
		"missing/sub/./../a.db",
	} {
		full := dir + "/" + missingRel
		if err := checkOSNonDirPath(full); !errors.Is(err, ErrNotExist) {
			t.Fatalf("checkOSNonDirPath(%q) = %v, want ErrNotExist", full, err)
		}
	}
	if err := checkOSNonDirPath(filepath.Join(dir, "missing", "sub") + "/"); err != nil {
		t.Fatalf("checkOSNonDirPath(missing/sub/) = %v, want nil", err)
	}
	// Existing intermediate directory before ".." MUST traverse cleanly to a.db.
	if err := os.MkdirAll(filepath.Join(nested, "d3"), 0o700); err != nil {
		t.Fatalf("MkdirAll d3: %v", err)
	}
	if !hasNonDirAncestor("d3/../../../a.db/child") {
		t.Fatalf("hasNonDirAncestor(d3/../../../a.db/child) = false, want true")
	}

	// Symlinked directory preceding ".." must be resolved by the OS, not popped lexically.
	// Windows resolves ".." lexically before following symlinks, so skip there.
	if runtime.GOOS != "windows" {
		realSub := filepath.Join(dir, "real", "sub")
		if err := os.MkdirAll(realSub, 0o700); err != nil {
			t.Fatalf("MkdirAll real/sub: %v", err)
		}
		notDir := filepath.Join(dir, "notdir")
		if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
			t.Fatalf("WriteFile notdir: %v", err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(realSub, link); err == nil {
			symPath := link + "/../notdir/missing"
			if hasNonDirAncestor(symPath) {
				t.Fatalf("hasNonDirAncestor(%q) = true, want false (symlink parent resolved to real/)", symPath)
			}
		}
	}
}

func TestMapOSErrorSentinels(t *testing.T) {
	if err := mapOSError(nil); err != nil {
		t.Fatalf("mapOSError(nil) = %v, want nil", err)
	}
	wantENOTDIR := ErrNotDir
	if runtime.GOOS == "windows" {
		// On Windows, syscall.ENOTDIR == ERROR_PATH_NOT_FOUND, which matches os.ErrNotExist;
		// mapOSPathError disambiguates ErrNotDir by inspecting ancestors.
		wantENOTDIR = ErrNotExist
	}
	cases := []struct {
		in   error
		want error
	}{
		{os.ErrNotExist, ErrNotExist},
		{os.ErrExist, ErrExist},
		{os.ErrClosed, ErrClosed},
		{syscall.EISDIR, ErrIsDir},
		{syscall.ENOTDIR, wantENOTDIR},
		{syscall.ENOSPC, ErrNoSpace},
		{syscall.EROFS, ErrReadOnly},
	}
	for _, tc := range cases {
		got := mapOSError(tc.in)
		if !errors.Is(got, tc.want) || !errors.Is(got, tc.in) {
			t.Fatalf("mapOSError(%v) = %v, want errors.Is(%v) and errors.Is(%v)", tc.in, got, tc.want, tc.in)
		}
	}
}
