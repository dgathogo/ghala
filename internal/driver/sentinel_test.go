package driver

// Contract: engine sentinels keep their identity through database/sql, so
// application code classifies errors with errors.Is against the re-exported
// sentinels instead of matching message text.

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/engine"
)

func TestDriver_AdminSentinelIdentity(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sentinels.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int, name = text }`); err != nil {
		t.Fatalf("create table error: %v", err)
	}

	// commit/rollback without an open transaction.
	if _, err := db.Exec("commit"); !errors.Is(err, engine.ErrNoTransaction) {
		t.Fatalf("commit without transaction = %v, want ErrNoTransaction", err)
	}
	if _, err := db.Exec("rollback"); !errors.Is(err, engine.ErrNoTransaction) {
		t.Fatalf("rollback without transaction = %v, want ErrNoTransaction", err)
	}

	// A mutation targeting an unknown column.
	_, err = db.Exec(`from users | filter id == 1 | update { nope = 1 }`)
	if !errors.Is(err, engine.ErrColumnNotFound) {
		t.Fatalf("update unknown column = %v, want ErrColumnNotFound", err)
	}
}
