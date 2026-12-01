package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// Contract: `backup to "<path>"` writes a consistent snapshot of committed
// state that opens as a normal database. It refuses an in-memory source, a
// destination equal to the source, and a call inside an open transaction.

func TestBackup_E2E(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "source.ghala")
	backupPath := filepath.Join(dir, "snapshot.ghala")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table items { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert items [ { id: 1, name: "alpha" }, { id: 2, name: "beta" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	if _, err := db.Exec(ctx, `backup to $1`, backupPath); err != nil {
		t.Fatalf("backup: %v", err)
	}

	// The source keeps working after the snapshot.
	if _, err := db.Exec(ctx, `insert items [ { id: 3, name: "gamma" } ]`); err != nil {
		t.Fatalf("insert after backup: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close source: %v", err)
	}

	// The backup opens independently and holds exactly the snapshot state.
	backup, err := Open(backupPath)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer func() { _ = backup.Close() }()

	rows := queryNames(t, ctx, backup)
	if len(rows) != 2 || rows[0] != "alpha" || rows[1] != "beta" {
		t.Fatalf("backup rows = %v, want [alpha beta]", rows)
	}
}

func TestBackup_RejectsMemoryDatabase(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(context.Background(), `backup to "snapshot.ghala"`)
	if !errors.Is(err, ErrBackupUnsupported) {
		t.Fatalf("backup :memory: = %v, want ErrBackupUnsupported", err)
	}
}

func TestBackup_RejectsOpenTransaction(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "tx.ghala"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(ctx, `backup to $1`, filepath.Join(dir, "snapshot.ghala"))
	if !errors.Is(err, ErrTransactionActive) {
		t.Fatalf("backup in tx = %v, want ErrTransactionActive", err)
	}
}

func TestBackup_RejectsSourcePath(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "same.ghala")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(ctx, `backup to $1`, dbPath)
	if !errors.Is(err, ErrInvalidBackupPath) {
		t.Fatalf("backup to source = %v, want ErrInvalidBackupPath", err)
	}
}

func queryNames(t *testing.T, ctx context.Context, db *Database) []string {
	t.Helper()
	plan, err := db.Query(ctx, `from items | sort { id } | select { name }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var names []string
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		names = append(names, tup.Values[0].(string))
	}
	return names
}
