package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/exec"
)

// seedIntTable creates a one-column table t and inserts n rows (id = 0..n-1),
// enough to span several heap pages.
func seedIntTable(t *testing.T, db *Database, n int) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table t { id = int }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	var sb strings.Builder
	sb.WriteString("insert t [ ")
	for i := range n {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("{ id = ")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString(" }")
	}
	sb.WriteString(" ]")
	if _, err := db.Exec(ctx, sb.String()); err != nil {
		t.Fatalf("insert: %v", err)
	}
}

// drainRowsValues drains a driver.Rows, returning each row's first value.
func drainRowsValues(t *testing.T, r *Rows) []int64 {
	t.Helper()
	var dest [1]driver.Value
	var got []int64
	for {
		err := r.Next(dest[:])
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		got = append(got, dest[0].(int64))
	}
}

// TestRows_BatchScanDrain pins that the driver drains a bare scan in batches
// without dropping or duplicating rows across pages: a table with more rows than
// one heap page returns every row in insertion order, and the batch path is
// selected for a plan whose root batches natively.
func TestRows_BatchScanDrain(t *testing.T) {
	const n = 2000
	ctx := context.Background()
	db, err := GetOrCreateWithOptions(":memory:", Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	seedIntTable(t, db, n)

	plan, err := db.Query(ctx, `from t`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	r := NewRowsWithContext(ctx, plan)
	if r.batcher == nil {
		t.Fatal("a bare scan did not select the batch drain")
	}

	got := drainRowsValues(t, r)
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(got) != n {
		t.Fatalf("rows = %d, want %d", len(got), n)
	}
	for i, v := range got {
		if v != int64(i) {
			t.Fatalf("row %d = %d, want %d", i, v, i)
		}
	}
}

// TestGatedPlan_NextBatchAdaptsPerRowPlan pins that the gated wrapper forwards
// NextBatch for a plan whose root does not batch natively: the adapter keeps the
// plan correct, one row per batch, so a batch consumer never sees a wrong result.
func TestGatedPlan_NextBatchAdaptsPerRowPlan(t *testing.T) {
	const n = 500
	ctx := context.Background()
	db, err := GetOrCreateWithOptions(":memory:", Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	seedIntTable(t, db, n)

	plan, err := db.Query(ctx, `from t | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	bo := exec.AsBatch(plan)

	var got []int64
	for {
		b, err := bo.NextBatch(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("NextBatch: %v", err)
		}
		for _, row := range b.Rows {
			got = append(got, row[0].(int64))
		}
	}
	if len(got) != n {
		t.Fatalf("rows = %d, want %d", len(got), n)
	}
	for i, v := range got {
		if v != int64(i) {
			t.Fatalf("row %d = %d, want %d", i, v, i)
		}
	}
}

// TestRows_PerRowDrainForNonBatchPlan pins that a plan whose root does not batch
// natively drains one row at a time, so the driver never pays the adapter's
// per-row overhead on the read path.
func TestRows_PerRowDrainForNonBatchPlan(t *testing.T) {
	const n = 2000
	ctx := context.Background()
	db, err := GetOrCreateWithOptions(":memory:", Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	seedIntTable(t, db, n)

	// A projection on top of the scan: the root is a per-row operator.
	plan, err := db.Query(ctx, `from t | select { id }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	r := NewRowsWithContext(ctx, plan)
	if r.batcher != nil {
		t.Fatal("a per-row plan selected the batch drain")
	}

	got := drainRowsValues(t, r)
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(got) != n {
		t.Fatalf("rows = %d, want %d", len(got), n)
	}
	for i, v := range got {
		if v != int64(i) {
			t.Fatalf("row %d = %d, want %d", i, v, i)
		}
	}
}
