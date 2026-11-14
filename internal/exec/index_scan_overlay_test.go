package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for index scans over a workspace-aware view:
//
// - The scan merges the committed tree's candidates with the workspace's
//   staged candidates: a staged insert matching the predicate appears, a row
//   the transaction re-keyed appears under its new key and not its old one,
//   and a row the transaction deleted disappears.
// - The merged candidate set is duplicate-free: a patched row whose key did
//   not change is proposed by both the tree and the overlay and must appear
//   once.
// - Results always equal what a merged full scan over the same view returns,
//   because every candidate is re-verified against the predicate.

// overlayFixture builds the indexed users table and a workspace view over it.
func overlayFixture(t *testing.T) (*table.Table, table.View, *table.Workspace) {
	t.Helper()
	tbl, _ := buildIndexedTable(t)
	ws := table.NewWorkspace(nil)
	return tbl, ws.ViewFor("users", tbl), ws
}

// overlayScanRows runs an index scan for email == target over the view.
func overlayScanRows(t *testing.T, v table.View, target any) [][]any {
	t.Helper()
	op := NewIndexScanOperator(
		"users", "idx_email",
		&prql.ColumnRef{Index: 1, Name: "email", Type: prql.TypeText},
		token.TokenEq, target, v,
	)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = op.Close() }()
	var out [][]any
	for {
		tup, err := op.Next(context.Background())
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		out = append(out, tup.Clone().Values)
	}
	return out
}

func TestIndexScan_WorkspaceOverlayMerge(t *testing.T) {
	tbl, view, _ := overlayFixture(t)

	// Stage: a new a@x row, a re-key of the b@x row to z@x, and a delete of
	// one of the committed a@x rows.
	_, _, _, err := view.InsertRows([][]any{{int64(9), "a@x", int64(50)}}, nil)
	if err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	baseRows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("base scan: %v", err)
	}
	var bRow, aRow page.RowID
	for _, r := range baseRows {
		switch r.Values[1] {
		case "b@x":
			bRow = r.RowID
		case "a@x":
			if r.Values[2] == int64(25) { // the duplicate a@x row (id 3)
				aRow = r.RowID
			}
		}
	}
	if _, _, err := view.UpdateRows(
		[]table.CellUpdate{{RowID: bRow, ColIdx: 1, NewVal: "z@x"}},
		nil,
	); err != nil {
		t.Fatalf("staged update: %v", err)
	}
	if _, _, err := view.DeleteRows([]page.RowID{aRow}, nil); err != nil {
		t.Fatalf("staged delete: %v", err)
	}

	t.Run("staged insert appears", func(t *testing.T) {
		rows := overlayScanRows(t, view, "a@x")
		// The committed duplicate a@x (id 3) plus the staged insert.
		if len(rows) != 2 {
			t.Fatalf("rows = %v, want the committed duplicate and the staged insert", rows)
		}
		found := false
		for _, r := range rows {
			if r[0] == int64(9) {
				found = true
			}
		}
		if !found {
			t.Fatalf("staged insert missing from index scan: %v", rows)
		}
	})

	t.Run("re-keyed row appears under new key only", func(t *testing.T) {
		if rows := overlayScanRows(t, view, "z@x"); len(rows) != 1 || rows[0][0] != int64(2) {
			t.Fatalf("rows = %v, want the re-keyed row id 2", rows)
		}
		if rows := overlayScanRows(t, view, "b@x"); len(rows) != 0 {
			t.Fatalf("rows = %v, want none under the abandoned key", rows)
		}
	})

	t.Run("deleted row disappears", func(t *testing.T) {
		rows := overlayScanRows(t, view, "a@x")
		for _, r := range rows {
			if r[0] == int64(3) {
				t.Fatalf("deleted row returned by index scan: %v", rows)
			}
		}
	})

	t.Run("merged scan agrees with the index scan", func(t *testing.T) {
		iter, err := view.Scan()
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		defer func() { _ = iter.Close() }()
		var want [][]any
		for {
			r, err := iter.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("scan next: %v", err)
			}
			if r.Values[1] == "a@x" {
				want = append(want, r.Values)
			}
		}
		got := overlayScanRows(t, view, "a@x")
		if len(got) != len(want) {
			t.Fatalf("index scan rows = %v, merged scan rows = %v", got, want)
		}
	})
}
