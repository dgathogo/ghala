package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// scanIntColumnsAllocs returns the allocations per run for scanning a one-row
// table with n int columns end to end through the driver Rows interface. Int
// columns decode without allocating, so any per-column allocation is the
// driver's, not the row decoder's.
func scanIntColumnsAllocs(t *testing.T, ctx context.Context, db *Database, n int) float64 {
	t.Helper()
	cols := make([]string, n)
	vals := make([]string, n)
	for i := range n {
		cols[i] = fmt.Sprintf("c%d = int not_null", i)
		vals[i] = fmt.Sprintf("c%d = %d", i, i)
	}
	table := fmt.Sprintf("t%d", n)
	if _, err := db.Exec(ctx, "create table "+table+" { "+strings.Join(cols, ", ")+" }"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, "insert "+table+" [ { "+strings.Join(vals, ", ")+" } ]"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	query := "from " + table
	return testing.AllocsPerRun(200, func() {
		plan, err := db.Query(ctx, query)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		rows := NewRowsWithContext(ctx, plan)
		dest := make([]driver.Value, len(rows.Columns()))
		for {
			if err := rows.Next(dest); err != nil {
				if !errors.Is(err, io.EOF) {
					t.Fatalf("next: %v", err)
				}
				return
			}
		}
	})
}

// Contract: Rows.Next must not allocate once per column per row for values it
// does not materialize. The uuid branch must not heap-allocate its local for
// every value it inspects, which would add an allocation for every column of
// every scanned row even when the table has no uuid column.
func TestRows_NoPerColumnAllocation(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "alloc.ghala"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	narrow := scanIntColumnsAllocs(t, ctx, db, 1)
	wide := scanIntColumnsAllocs(t, ctx, db, 16)
	if wide-narrow > 10 {
		t.Fatalf("scanning 16 int columns allocates %.1f more than 1 column (%.1f vs %.1f); "+
			"want <= 10: Rows.Next is allocating per column", wide-narrow, wide, narrow)
	}
}
