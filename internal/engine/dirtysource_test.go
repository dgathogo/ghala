package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestEngineDirtySource_ReportsOnlyChangedPages covers the checkpoint's dirty
// set: it must name the pages changed since the last checkpoint, not every live
// page. Reporting every live page made each checkpoint rewrite the whole
// database, so a small write that landed near a checkpoint paid for the entire
// file.
func TestEngineDirtySource_ReportsOnlyChangedPages(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dirtysource.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, name = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Populate enough rows that the table spans many pages.
	const rows = 4000
	name := strings.Repeat("x", 200)
	for start := 0; start < rows; start += 500 {
		var sb strings.Builder
		sb.WriteString("insert t [ ")
		for i := start; i < start+500; i++ {
			if i > start {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{ id: %d, name: "%s" }`, i, name)
		}
		sb.WriteString(" ]")
		if _, err := db.Exec(ctx, sb.String()); err != nil {
			t.Fatalf("insert at %d: %v", start, err)
		}
	}

	if err := db.forcedCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	src := &engineDirtySource{cat: db.cat, provider: db.provider, pool: db.pool}

	// After a checkpoint only the always-written catalog pages remain.
	const catalogPages = 5
	if got := src.DirtyPages(); len(got) > catalogPages {
		t.Fatalf("dirty pages after checkpoint = %d, want at most %d", len(got), catalogPages)
	}

	// One small insert must dirty a handful of pages, not the whole table.
	if _, err := db.Exec(ctx, `insert t [ { id = 999999, name: "y" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got := src.DirtyPages()
	if len(got) == 0 {
		t.Fatal("dirty pages after one insert = 0, want the insert's pages")
	}
	if len(got) > catalogPages+8 {
		t.Fatalf("dirty pages after one insert = %d, want a handful (table spans many pages)", len(got))
	}
}
