package stmt

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestPKIndexSingleInt64BatchAndSingleRowTreeProbe(t *testing.T) {
	provider := primaryKeyTable(t, [][]any{
		{int64(1), "A"},
		{int64(2), "B"},
	})
	tbl := provider.tables["t"]
	var nextID uint32 = 8500
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "pk_t", Columns: []string{"id"}}
	scanned, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for _, r := range scanned {
		k, ok, kerr := table.IndexKeyForRow(tbl, nil, meta, r.Values)
		if kerr != nil || !ok {
			t.Fatalf("IndexKeyForRow: ok=%v err=%v", ok, kerr)
		}
		if err := tree.Insert(k, r.RowID); err != nil {
			t.Fatalf("tree.Insert: %v", err)
		}
	}
	tbl.RegisterIndex(meta, tree)

	// batchSize=1 hits live PK B+Tree probe directly without scanning table.
	cv := countingView{View: tbl, rows: new(int)}
	pkSingle, err := newPKIndex(cv, 1)
	if err != nil {
		t.Fatalf("newPKIndex(1): %v", err)
	}
	if c, err := pkSingle.find([]any{int64(2), "B"}); err != nil || c == nil {
		t.Fatalf("expected conflict on id=2, got c=%#v err=%v", c, err)
	}
	if c, err := pkSingle.find([]any{int64(99), "Z"}); err != nil || c != nil {
		t.Fatalf("expected no conflict on id=99, got c=%#v err=%v", c, err)
	}
	if *cv.rows != 0 {
		t.Fatalf("single-row tree probe scanned %d rows, want 0", *cv.rows)
	}

	// batchSize>1 populates committedInt and batchInt maps.
	pkBatch, err := newPKIndex(tbl, 4)
	if err != nil {
		t.Fatalf("newPKIndex(4): %v", err)
	}
	if c, err := pkBatch.find([]any{int64(1), "A"}); err != nil || c == nil || c.batchIdx != -1 {
		t.Fatalf("expected committed conflict on id=1, got %#v err=%v", c, err)
	}
	row3 := []any{int64(3), "C"}
	if c, err := pkBatch.find(row3); err != nil || c != nil {
		t.Fatalf("unexpected conflict on id=3: %#v err=%v", c, err)
	}
	pkBatch.record(row3, 0)
	if c, err := pkBatch.find([]any{int64(3), "C2"}); err != nil || c == nil || c.batchIdx != 0 {
		t.Fatalf("expected batch conflict at idx 0 on id=3, got %#v err=%v", c, err)
	}
}
