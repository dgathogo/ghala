package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

// Contract: if WAL replay fails at open (e.g. storage write errors mid-replay),
// Open must refuse to start the database instead of continuing from a
// partially recovered main file.

func TestOpen_FailsLoudWhenWALReplayFails(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "replayfail.zdb")

	// Build a database with committed DDL so the WAL file has frames to replay.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if _, err := db.Exec(context.Background(), `create table t1 [ id: int64 primary_key ]`); err != nil {
		t.Fatalf("create table failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// Route the open-time replay through storage whose writes all fail.
	orig := replayCatalog
	replayCatalog = func(data []byte, io storage.IO) (int, error) {
		fio := iotest.NewFaultIO()
		fio.FailAllWrites = true
		return catalog.ReplayCatalogWAL(data, fio)
	}
	defer func() { replayCatalog = orig }()

	_, err = Open(dbPath)
	if err == nil {
		t.Fatal("expected Open to fail loud on replay error, got nil")
	}
	if !errors.Is(err, iotest.ErrInjected) {
		t.Fatalf("expected injected replay error to propagate, got %v", err)
	}
}
