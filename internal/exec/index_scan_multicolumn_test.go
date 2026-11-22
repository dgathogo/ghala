package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for leading-column prefix probes through a multi-column index:
//
// - A predicate on the leading column resolves through the composite index by
//   encoding a leading-component prefix range.
// - Equality and every range operator return exactly the rows a full scan
//   would, including duplicate leading values and NULL-excluded rows.

type plPos struct{ playlist, position int64 }

func buildMultiColumnIndexedTable(t *testing.T) *table.Table {
	t.Helper()
	tbl := newSeededTable(t,
		[]string{"playlist_id", "position"},
		[]table.ColumnMeta{
			{Name: "playlist_id", TypeID: encoding.TypeInt},
			{Name: "position", TypeID: encoding.TypeInt},
		},
		[][]any{
			{int64(1), int64(0)},
			{int64(1), int64(1)},
			{int64(2), int64(0)},
			{int64(3), int64(5)},
			{nil, int64(0)}, // NULL leading column: indexed, matched by no non-NULL probe
		},
	)

	var nextID uint32 = 900
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "idx_pl_pos", Columns: []string{"playlist_id", "position"}}
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	for _, row := range rows {
		key, _, kerr := table.IndexKeyForRow(tbl, nil, meta, row.Values)
		if kerr != nil {
			t.Fatalf("encode failed: %v", kerr)
		}
		if key == nil {
			continue
		}
		if err := tree.Insert(key, row.RowID); err != nil {
			t.Fatalf("Insert failed: %v", err)
		}
	}
	tbl.RegisterIndex(meta, tree)
	return tbl
}

// multiColumnProbe runs a leading-column predicate through the operator and
// returns the matched (playlist_id, position) pairs. It fails if the operator
// did not take the multi-column prefix path.
func multiColumnProbe(t *testing.T, tbl *table.Table, op token.Type, target any) map[plPos]bool {
	t.Helper()
	scan := NewIndexScanOperator(
		"playlist_items", "idx_pl_pos",
		&prql.ColumnRef{Index: 0, Name: "playlist_id", Type: prql.TypeInt},
		op, target, tbl,
	)
	if err := scan.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = scan.Close() }()
	if !scan.compositePrefix {
		t.Fatal("operator did not recognize the multi-column leading-column probe")
	}
	got := map[plPos]bool{}
	for {
		tup, err := scan.Next(context.Background())
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		got[plPos{tup.Values[0].(int64), tup.Values[1].(int64)}] = true
	}
	return got
}

func TestIndexScan_MultiColumnPrefixProbe(t *testing.T) {
	tbl := buildMultiColumnIndexedTable(t)

	cases := []struct {
		name string
		op   token.Type
		tgt  int64
		want []plPos
	}{
		{"eq", token.TokenEq, 1, []plPos{{1, 0}, {1, 1}}},
		{"gt", token.TokenGt, 1, []plPos{{2, 0}, {3, 5}}},
		{"gte", token.TokenGte, 1, []plPos{{1, 0}, {1, 1}, {2, 0}, {3, 5}}},
		{"lt", token.TokenLt, 2, []plPos{{1, 0}, {1, 1}}},
		{"lte", token.TokenLte, 2, []plPos{{1, 0}, {1, 1}, {2, 0}}},
		{"eq absent", token.TokenEq, 9, nil},
		{"gt max", token.TokenGt, 3, nil},
		{"lte zero", token.TokenLte, 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := multiColumnProbe(t, tbl, tc.op, tc.tgt)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for _, p := range tc.want {
				if !got[p] {
					t.Fatalf("missing %v in %v", p, got)
				}
			}
		})
	}
}

// A predicate on a non-leading column of a multi-column index is not served by
// the index: the operator falls back to the scan and still returns the right
// rows.
func TestIndexScan_MultiColumnNonLeadingFallsBack(t *testing.T) {
	tbl := buildMultiColumnIndexedTable(t)

	scan := NewIndexScanOperator(
		"playlist_items", "idx_pl_pos",
		&prql.ColumnRef{Index: 1, Name: "position", Type: prql.TypeInt},
		token.TokenEq, int64(0), tbl,
	)
	if err := scan.Init(context.Background()); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer func() { _ = scan.Close() }()
	if scan.compositePrefix {
		t.Fatal("non-leading column must not be treated as a prefix probe")
	}
	// The scan evaluates the predicate directly, so position == 0 matches
	// (1,0), (2,0), and the NULL-leading (nil, 0) row.
	count := 0
	for {
		tup, err := scan.Next(context.Background())
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		count++
	}
	if count != 3 {
		t.Fatalf("got %d rows, want three rows with position 0", count)
	}
}
