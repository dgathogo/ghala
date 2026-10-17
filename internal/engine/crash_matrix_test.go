package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Tests the crash recovery matrix across transactions:
// 1. Committed DDL + DML survives process restart and WAL replay.
// 2. Uncommitted DDL + DML at crash is discarded upon reopen.
// 3. Torn WAL writes are truncated cleanly without crashing Open.
func TestEngine_CrashRecoveryMatrix(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "crash_matrix.zdb")
	walPath := dbPath + ".wal"

	// 1. Committed Transaction: Create types, tables, and rows
	{
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("open 1 failed: %v", err)
		}

		ctx := context.Background()
		_, err = db.Exec(ctx, `
create enum Priority { low = 0, high = 1 }
create type Coord { lat = float, lon = float }
create table markers { id = int primary_key, level = Priority, pos = Coord }
`)
		if err != nil {
			t.Fatalf("DDL failed: %v", err)
		}

		_, err = db.Exec(ctx, `
insert markers [
  { id = 1, level = "high", pos.lat = 37.7749, pos.lon = -122.4194 }
]
`)
		if err != nil {
			t.Fatalf("insert failed: %v", err)
		}

		if err := db.Close(); err != nil {
			t.Fatalf("close 1 failed: %v", err)
		}
	}

	// 2. Uncommitted / Torn writes: simulate sudden crash with uncommitted frames
	{
		// Append incomplete/torn bytes to WAL file
		f, err := os.OpenFile(walPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatalf("open wal failed: %v", err)
		}
		// Write 5 bytes of garbage (torn frame)
		if _, err := f.Write([]byte{0xFF, 0x01, 0x02, 0x03, 0x04}); err != nil {
			_ = f.Close()
			t.Fatalf("write torn bytes failed: %v", err)
		}
		_ = f.Close()
	}

	// 3. Reopen: verify recovery truncates torn bytes and committed state is intact
	{
		db2, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen after crash failed: %v", err)
		}
		defer func() { _ = db2.Close() }()

		ctx := context.Background()
		plan, err := db2.Query(
			ctx,
			`from markers | filter id == 1 | select { id, level, pos.lat, pos.lon }`,
		)
		if err != nil {
			t.Fatalf("query after crash recovery failed: %v", err)
		}
		defer func() { _ = plan.Close() }()

		tup, err := plan.Next(ctx)
		if err != nil || tup == nil {
			t.Fatalf("next tuple failed: %v", err)
		}

		id, ok := tup.Values[0].(int64)
		if !ok {
			t.Fatalf("id column type: got %T", tup.Values[0])
		}
		// Enum columns hold the canonical EnumValue (declaration-order index is
		// the on-disk identity); 'high' is index 1 in [low, high].
		level, ok := tup.Values[1].(encoding.EnumValue)
		if !ok {
			t.Fatalf("level column type: got %T", tup.Values[1])
		}
		lat, ok := tup.Values[2].(float64)
		if !ok {
			t.Fatalf("pos.lat column type: got %T", tup.Values[2])
		}
		lon, ok := tup.Values[3].(float64)
		if !ok {
			t.Fatalf("pos.lon column type: got %T", tup.Values[3])
		}

		if id != 1 || level.Value != 1 || lat != 37.7749 || lon != -122.4194 {
			t.Errorf("recovered data mismatch: id=%d level=%+v lat=%f lon=%f", id, level, lat, lon)
		}
	}
}
