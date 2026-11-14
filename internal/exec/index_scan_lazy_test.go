package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// countingView counts RowAt calls so a test can observe how many rows an
// operator decodes. It embeds the real view and overrides only RowAt.
type countingView struct {
	table.View
	rowAtCalls int
}

func (v *countingView) RowAt(id page.RowID) ([]any, error) {
	v.rowAtCalls++
	return v.View.RowAt(id)
}

func (v *countingView) RowAtProjected(id page.RowID, project []bool) ([]any, error) {
	v.rowAtCalls++
	return v.View.RowAtProjected(id, project)
}

// Contract: an index scan decodes only the columns its projection selects. The
// indexed column stays selected because the scan re-verifies the predicate
// against it; every other unselected column is nil.
func TestIndexScan_ProjectionDecodesOnlySelectedColumns(t *testing.T) {
	tbl := newTestTable(t,
		[]string{"n", "pad1", "pad2"},
		[]table.ColumnMeta{
			{Name: "n", TypeID: encoding.TypeInt},
			{Name: "pad1", TypeID: encoding.TypeVarchar},
			{Name: "pad2", TypeID: encoding.TypeVarchar},
		},
	)
	var nextID uint32 = 200
	tbl.RegisterIndex(
		table.IndexMeta{Name: "idx_n", Columns: []string{"n"}, IsUnique: false},
		index.NewTree(nextID, func() (uint32, error) {
			nextID++
			return nextID, nil
		}),
	)
	if _, _, _, err := tbl.InsertRows([][]any{{int64(7), "a", "b"}}, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	op := NewIndexScanOperator(
		"t", "idx_n",
		&prql.ColumnRef{Index: 0, Name: "n", Type: prql.TypeInt},
		token.TokenEq, int64(7), tbl,
	)
	op.Project = []bool{true, false, false}
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = op.Close() }()

	tup, err := op.Next(context.Background())
	if err != nil {
		t.Fatalf("Next failed: %v", err)
	}
	if got := tup.Values[0]; got != int64(7) {
		t.Fatalf("selected column = %v, want 7", got)
	}
	if tup.Values[1] != nil || tup.Values[2] != nil {
		t.Fatalf("unselected columns decoded: %v", tup.Values)
	}
}

// Contract: an index scan is lazy. Init resolves the candidate RowIDs through
// the tree but decodes no rows; Next decodes one row per call. A limit above
// the operator therefore stops the scan after the rows it consumes, instead of
// decoding every candidate and discarding the rest.
func TestIndexScan_DecodesOnlyConsumedRows(t *testing.T) {
	const rows = 500
	tbl := newTestTable(t,
		[]string{"n"},
		[]table.ColumnMeta{{Name: "n", TypeID: encoding.TypeInt}},
	)
	var nextID uint32 = 100
	tbl.RegisterIndex(
		table.IndexMeta{Name: "idx_n", Columns: []string{"n"}, IsUnique: false},
		index.NewTree(nextID, func() (uint32, error) {
			nextID++
			return nextID, nil
		}),
	)
	seed := make([][]any, rows)
	for i := range seed {
		seed[i] = []any{int64(1)} // every row matches the predicate
	}
	if _, _, _, err := tbl.InsertRows(seed, nil); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	view := &countingView{View: tbl}
	op := NewIndexScanOperator(
		"t", "idx_n",
		&prql.ColumnRef{Index: 0, Name: "n", Type: prql.TypeInt},
		token.TokenEq, int64(1), view,
	)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = op.Close() }()

	if view.rowAtCalls != 0 {
		t.Fatalf("Init decoded %d rows; an index scan must decode lazily", view.rowAtCalls)
	}

	const consume = 20
	for i := range consume {
		if _, err := op.Next(context.Background()); err != nil {
			t.Fatalf("Next %d failed: %v", i, err)
		}
	}
	if view.rowAtCalls != consume {
		t.Fatalf("after %d Next calls the scan decoded %d rows; want %d", consume, view.rowAtCalls, consume)
	}

	// Draining the rest decodes the remaining candidates exactly once.
	for {
		_, err := op.Next(context.Background())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("drain failed: %v", err)
		}
	}
	if view.rowAtCalls != rows {
		t.Fatalf("drained scan decoded %d rows; want %d", view.rowAtCalls, rows)
	}
}
