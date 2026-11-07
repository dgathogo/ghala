package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Contract: a database file written by an incompatible build (older physical
// layout) is refused at open with the storage version sentinel — never
// partially recovered, never failing later on a stale row image. The refusal
// happens before the WAL is opened, leaves the file untouched, and does not
// poison the instance registry: a healthy database still opens afterwards.

func writeVersionedFile(t *testing.T, path string, version uint16) {
	t.Helper()
	h := storage.NewDefaultHeader0()
	h.Version = version
	buf := make([]byte, page.PageSize)
	if err := h.Encode(buf); err != nil {
		t.Fatalf("encode header: %v", err)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
}

func TestOpen_RefusesForeignFileVersion(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "old.zdb")
	writeVersionedFile(t, dbPath, 2) // previous release's layout

	db, err := Open(dbPath)
	if db != nil {
		_ = db.Close()
		t.Fatal("open succeeded on a foreign-version file")
	}
	if !errors.Is(err, storage.ErrInvalidVersion) {
		t.Fatalf("open err = %v, want storage.ErrInvalidVersion", err)
	}
	// Loud: the operator must be able to tell which build wrote the file.
	msg := err.Error()
	if !strings.Contains(msg, "2") || !strings.Contains(msg, strconv.Itoa(int(storage.FileVersion))) {
		t.Errorf("error message %q does not name both versions", msg)
	}

	// The refusal happens before recovery touches anything: no WAL file is
	// created and the base file is left exactly as written.
	if _, statErr := os.Stat(dbPath + ".wal"); !os.IsNotExist(statErr) {
		t.Errorf("refused open created or touched a WAL file: %v", statErr)
	}
	raw, readErr := os.ReadFile(dbPath)
	if readErr != nil {
		t.Fatalf("read back file: %v", readErr)
	}
	if len(raw) != page.PageSize {
		t.Errorf("refused open modified the file: %d bytes, want %d", len(raw), page.PageSize)
	}

	// The failed open must not poison the instance registry: a second
	// attempt fails identically, and a healthy database still opens.
	db2, err2 := Open(dbPath)
	if db2 != nil {
		_ = db2.Close()
	}
	if !errors.Is(err2, storage.ErrInvalidVersion) {
		t.Errorf("second open err = %v, want storage.ErrInvalidVersion", err2)
	}

	healthyPath := filepath.Join(tmpDir, "healthy.zdb")
	hdb, err3 := Open(healthyPath)
	if err3 != nil {
		t.Fatalf("open healthy database after refusal: %v", err3)
	}
	if err := hdb.Close(); err != nil {
		t.Fatalf("close healthy database: %v", err)
	}
}

func TestOpen_AcceptsCurrentFileVersion(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "current.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen: the version gate must accept the file this build wrote.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close 2: %v", err)
	}
}
