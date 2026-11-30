package zenith

import (
	"errors"
	"path/filepath"
	"testing"
)

type userAccount struct {
	ID    int64  `zenithdb:"id"`
	Email string `zenithdb:"email"`
}

func TestZenith_RootOpenAndScan(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "root_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec("create table accounts { id = int primary_key, email = text }")
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	_, err = db.Exec(`insert accounts [ { id = 1, email = "user@example.com" } ]`)
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// Constraint violation test
	_, err = db.Exec(`insert accounts [ { id = 1, email = "dup@example.com" } ]`)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation, got: %v", err)
	}

	// ScanStruct test
	rows, err := db.Query("from accounts | select { id, email }")
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		t.Fatal("expected row")
	}

	var u userAccount
	if err := ScanStruct(rows, &u); err != nil {
		t.Fatalf("ScanStruct failed: %v", err)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows error: %v", err)
	}
	if u.ID != 1 || u.Email != "user@example.com" {
		t.Fatalf("unexpected scanned struct: %+v", u)
	}
}

func TestZenith_SentinelErrors(t *testing.T) {
	if ErrConstraintViolation == nil {
		t.Error("expected non-nil ErrConstraintViolation")
	}
	if ErrRowTooLarge == nil {
		t.Error("expected non-nil ErrRowTooLarge")
	}
	if ErrTableNotFound == nil {
		t.Error("expected non-nil ErrTableNotFound")
	}
	if ErrColumnNotFound == nil {
		t.Error("expected non-nil ErrColumnNotFound")
	}
	if ErrTypeMismatch == nil {
		t.Error("expected non-nil ErrTypeMismatch")
	}
	if ErrTxClosed == nil {
		t.Error("expected non-nil ErrTxClosed")
	}
	if ErrDatabaseClosed == nil {
		t.Error("expected non-nil ErrDatabaseClosed")
	}
	if ErrDatabaseLocked == nil {
		t.Error("expected non-nil ErrDatabaseLocked")
	}
}

func TestZenith_VerifyFile(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "verify_file.zdb")
	db, err := Open(dbPath + "?buffer_pool_frames=64&max_buffer_pool_frames=128")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := db.Exec(`create table items { id = int primary_key, label = text }`); err != nil {
		_ = db.Close()
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert items [ { id = 1, label = "alpha" } ]`); err != nil {
		_ = db.Close()
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rep, err := VerifyFile(dbPath)
	if err != nil {
		t.Fatalf("VerifyFile: %v", err)
	}
	if rep.TablesChecked != 1 || rep.UnaccountedPages != 0 {
		t.Fatalf("unexpected IntegrityReport: %+v", rep)
	}
}
