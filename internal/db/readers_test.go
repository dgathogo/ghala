package db_test

import (
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
)

func openTrackedTestEngine(t *testing.T, track bool, nowFn func() time.Time) *db.Engine {
	t.Helper()
	e, err := db.Open(t.Context(), "readers.db", db.Options{
		FS:                    vfs.NewMemFS(),
		DisableAutoCheckpoint: true,
		TrackReaderStacks:     track,
		Now:                   nowFn,
	})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	return e
}

func TestActiveReaders_SnapshotVirtualTableAndIsolation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e := openTrackedTestEngine(t, true, func() time.Time { return now })

	if _, err := e.Exec(ctx, `create table items { id = int primary_key }`); err != nil {
		_ = e.Close()
		t.Fatalf("create table: %v", err)
	}
	if _, err := e.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		_ = e.Close()
		t.Fatalf("CheckpointRestart: %v", err)
	}
	if got := e.ActiveReaders(); len(got) != 0 {
		_ = e.Close()
		t.Fatalf("expected 0 active readers initially, got %+v", got)
	}

	// Open held ReadTx before a subsequent write commit.
	held, err := e.BeginRead(ctx)
	if err != nil {
		_ = e.Close()
		t.Fatalf("BeginRead: %v", err)
	}
	now = now.Add(40 * time.Millisecond)

	if _, err := e.Exec(ctx, `insert items [{ id = 1 }]`); err != nil {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("insert: %v", err)
	}

	// Query information_schema.active_readers from held ReadTx itself:
	// held must see itself with is_self=true, BlockingCheckpointStage1=true, BlockingWALReset=true, non-empty stack.
	rows, err := held.Query(ctx, `from information_schema.active_readers | sort { reader_id }`)
	if err != nil {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("held.Query active_readers: %v", err)
	}
	var count int
	for rows.Next() {
		row, rerr := rows.Row()
		if rerr != nil {
			_ = rows.Close()
			_ = held.Close()
			_ = e.Close()
			t.Fatalf("Row: %v", rerr)
		}
		count++
		if row[2].Int64() != 40 || !row[3].Bool() || !row[4].Bool() || !row[5].Bool() {
			_ = rows.Close()
			_ = held.Close()
			_ = e.Close()
			t.Fatalf("unexpected held active_readers row: %+v", row)
		}
		if !strings.Contains(row[6].Text(), "TestActiveReaders_SnapshotVirtualTableAndIsolation") {
			_ = rows.Close()
			_ = held.Close()
			_ = e.Close()
			t.Fatalf("expected caller stack in active_readers, got %q", row[6].Text())
		}
	}
	_ = rows.Close()
	if count != 1 {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("held query count = %d, want 1", count)
	}

	// Autocommit e.Query opens its own ephemeral ReadTx, so it sees BOTH held (is_self=false) and self (is_self=true).
	rows2, err := e.Query(ctx, `from information_schema.active_readers | sort { reader_id }`)
	if err != nil {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("e.Query active_readers: %v", err)
	}
	var sawHeld, sawSelf bool
	for rows2.Next() {
		row, rerr := rows2.Row()
		if rerr != nil {
			_ = rows2.Close()
			_ = held.Close()
			_ = e.Close()
			t.Fatalf("Row2: %v", rerr)
		}
		if row[5].Bool() {
			sawSelf = true
		} else {
			sawHeld = true
		}
	}
	_ = rows2.Close()
	if !sawHeld || !sawSelf {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("expected sawHeld=true && sawSelf=true, got held=%v self=%v", sawHeld, sawSelf)
	}

	// WriteTx querying information_schema.active_readers sees held with is_self=false.
	wtx, err := e.BeginWrite(ctx)
	if err != nil {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("BeginWrite: %v", err)
	}
	wrows, err := wtx.Query(ctx, `from information_schema.active_readers`)
	if err != nil {
		_ = wtx.Rollback()
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("wtx.Query: %v", err)
	}
	wCount := 0
	for wrows.Next() {
		row, rerr := wrows.Row()
		if rerr != nil {
			_ = wrows.Close()
			_ = wtx.Rollback()
			_ = held.Close()
			_ = e.Close()
			t.Fatalf("wrows Row: %v", rerr)
		}
		wCount++
		if row[5].Bool() {
			_ = wrows.Close()
			_ = wtx.Rollback()
			_ = held.Close()
			_ = e.Close()
			t.Fatalf("expected is_self=false inside WriteTx, got %+v", row)
		}
	}
	_ = wrows.Close()
	_ = wtx.Rollback()
	if wCount != 1 {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("WriteTx saw %d active readers, want 1", wCount)
	}

	// Verify Engine.ActiveReaders() snapshot while held is open, then nil after closing held and engine.
	snap := e.ActiveReaders()
	if len(snap) != 1 || !snap[0].BlockingCheckpointStage1 || !snap[0].BlockingWALReset {
		_ = held.Close()
		_ = e.Close()
		t.Fatalf("unexpected Engine.ActiveReaders: %+v", snap)
	}
	_ = held.Close()
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := e.ActiveReaders(); got != nil {
		t.Fatalf("expected nil after Close, got %+v", got)
	}
}
