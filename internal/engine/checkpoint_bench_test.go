package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkEngine_CheckpointLargeTable measures a forced checkpoint after a
// single-row insert on a populated table. The insert dirties a handful of
// pages; the checkpoint should write only those, not the whole table. A
// checkpoint that rewrites every live page makes its cost scale with the
// database size, so a small write that lands near a checkpoint pays for the
// entire file.
func BenchmarkEngine_CheckpointLargeTable(b *testing.B) {
	dbPath := filepath.Join(b.TempDir(), "checkpoint_large.db")
	db, err := Open(dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = db.Close()
		RemoveForTest(dbPath)
	}()
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, name = text not_null }`); err != nil {
		b.Fatal(err)
	}

	// Populate enough rows that the table spans many pages.
	const rows = 20_000
	name := strings.Repeat("x", 200)
	for start := 0; start < rows; start += 1000 {
		var sb strings.Builder
		sb.WriteString("insert t [ ")
		for i := start; i < start+1000; i++ {
			if i > start {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{ id: %d, name: "%s" }`, i, name)
		}
		sb.WriteString(" ]")
		if _, err := db.Exec(ctx, sb.String()); err != nil {
			b.Fatal(err)
		}
	}
	// Flush the population so the measured checkpoints see only the insert's
	// dirty pages.
	if err := db.forcedCheckpoint(); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		b.StopTimer()
		if _, err := db.Exec(ctx, fmt.Sprintf(`insert t [ { id = %d, name: "y" } ]`, rows+i)); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()

		if err := db.forcedCheckpoint(); err != nil {
			b.Fatal(err)
		}
	}
}
