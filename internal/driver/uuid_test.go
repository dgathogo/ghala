package driver

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"testing"
)

// Contract: a `uuid` column binds a canonical 36-character string or a raw
// [16]byte, and scans back as its raw 16 bytes. A malformed string is rejected
// as a type mismatch.

func TestDriver_UUIDRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("ghala", filepath.Join(tmpDir, "uuid.ghala"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table t { id = uuid primary_key, name = text not_null }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	const id = "018f2b3c-4d5e-7f00-8000-000000000001"
	if _, err := db.Exec(`insert t [ { id = $1, name = $2 } ]`, id, "a"); err != nil {
		t.Fatalf("insert canonical string: %v", err)
	}

	raw := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	if _, err := db.Exec(`insert t [ { id = $1, name = $2 } ]`, raw, "b"); err != nil {
		t.Fatalf("insert raw [16]byte: %v", err)
	}

	wantCanonical := []byte{
		0x01, 0x8f, 0x2b, 0x3c, 0x4d, 0x5e, 0x7f, 0x00,
		0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01,
	}
	var got []byte
	if err := db.QueryRow(`from t | filter name == "a" | select { id }`).Scan(&got); err != nil {
		t.Fatalf("scan canonical: %v", err)
	}
	if !bytes.Equal(got, wantCanonical) {
		t.Errorf("scan canonical = %x, want %x", got, wantCanonical)
	}

	if err := db.QueryRow(`from t | filter name == "b" | select { id }`).Scan(&got); err != nil {
		t.Fatalf("scan raw: %v", err)
	}
	if !bytes.Equal(got, raw[:]) {
		t.Errorf("scan raw = %x, want %x", got, raw[:])
	}

	if _, err := db.Exec(`insert t [ { id = $1, name = $2 } ]`, "not-a-uuid", "c"); err == nil {
		t.Fatal("insert of a malformed UUID string succeeded, want a type mismatch")
	}
}

// Contract: two uuid columns in one row scan back independently. The driver
// materializes each uuid into a buffer slot keyed by column, so a second uuid
// column must not overwrite the first.
func TestDriver_UUIDTwoColumns(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("ghala", filepath.Join(tmpDir, "uuid2.ghala"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table t { a = uuid primary_key, b = uuid not_null }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	a := [16]byte{0xaa, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f}
	b := [16]byte{0xbb, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f}
	if _, err := db.Exec(`insert t [ { a = $1, b = $2 } ]`, a, b); err != nil {
		t.Fatalf("insert: %v", err)
	}

	var gotA, gotB []byte
	if err := db.QueryRow(`from t | select { a, b }`).Scan(&gotA, &gotB); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !bytes.Equal(gotA, a[:]) {
		t.Errorf("a = %x, want %x", gotA, a[:])
	}
	if !bytes.Equal(gotB, b[:]) {
		t.Errorf("b = %x, want %x", gotB, b[:])
	}
}
