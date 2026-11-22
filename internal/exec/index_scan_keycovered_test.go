package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for the key-covered index scan (T2.4, the index-scan half of
// "applies to the index scan too"): when the scan's projection selects only
// columns of the probed index, a candidate's projected values are read from the
// index key, so no base row is decoded. The rows and values must equal what a
// base decode returns.

// keyCoveredScanTable builds t(a int, b int, c text) with a composite index
// idx_ab on (a, b) and a single-column index idx_a on (a). Row (1, NULL, "n")
// exercises a NULL trailing index component; c is not indexed.
func keyCoveredScanTable(t *testing.T) *table.Table {
	t.Helper()
	tbl := newSeededTable(t,
		[]string{"a", "b", "c"},
		[]table.ColumnMeta{
			{Name: "a", TypeID: encoding.TypeInt},
			{Name: "b", TypeID: encoding.TypeInt},
			{Name: "c", TypeID: encoding.TypeVarchar},
		},
		[][]any{
			{int64(1), int64(10), "x"},
			{int64(1), int64(20), "y"},
			{int64(2), int64(10), "z"},
			{int64(1), nil, "n"},
		},
	)
	registerCompositeIndex(t, tbl, []int{0, 1}, []string{"a", "b"}, "idx_ab")
	registerCompositeIndex(t, tbl, []int{0}, []string{"a"}, "idx_a")
	return tbl
}

// drainScan Inits the operator, drains it, and returns the rows. It does not
// Close, so a caller can read op.keyCovered and op.Counters() afterwards; the
// caller registers Close via t.Cleanup.
func drainScan(t *testing.T, scan *IndexScanOperator) [][]any {
	t.Helper()
	ctx := context.Background()
	if err := scan.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	var rows [][]any
	for {
		tup, err := scan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		rows = append(rows, tup.Clone().Values)
	}
	return rows
}

func assertRowSet(t *testing.T, got, want [][]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d rows %v, want %d %v", len(got), got, len(want), want)
	}
	counts := map[string]int{}
	for _, r := range got {
		counts[fmt.Sprintf("%v", r)]++
	}
	for _, r := range want {
		k := fmt.Sprintf("%v", r)
		counts[k]--
		if counts[k] < 0 {
			t.Fatalf("unexpected row %v in %v", r, got)
		}
	}
	for k, n := range counts {
		if n != 0 {
			t.Fatalf("row %q missing from %v", k, got)
		}
	}
}

func newKeyCoveredScan(
	tbl table.View,
	indexName string,
	ref *prql.ColumnRef,
	op token.Type,
	target any,
	project []bool,
) *IndexScanOperator {
	scan := NewIndexScanOperator("t", indexName, ref, op, target, tbl)
	scan.Project = project
	return scan
}

// Contract: a single-column index scan whose projection selects only the indexed
// column reads the value from the key and decodes no base row.
func TestIndexScan_KeyCoveredEqualityDecodesNoBaseRow(t *testing.T) {
	tbl := keyCoveredScanTable(t)
	scan := newKeyCoveredScan(
		tbl, "idx_a",
		&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
		token.TokenEq, int64(1),
		[]bool{true, false, false},
	)
	t.Cleanup(func() { _ = scan.Close() })

	rows := drainScan(t, scan)
	if !scan.keyCovered {
		t.Fatal("a projection selecting only the indexed column must be key-covered")
	}
	assertRowSet(t, rows, [][]any{{int64(1), nil, nil}, {int64(1), nil, nil}, {int64(1), nil, nil}})
	if c := scan.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0 for a key-covered scan", c.CandidatesDecoded)
	}
}

// Contract: a single-column range scan whose projection selects only the indexed
// column reads each value from its key and decodes no base row.
func TestIndexScan_KeyCoveredRangeDecodesNoBaseRow(t *testing.T) {
	tbl := keyCoveredScanTable(t)
	scan := newKeyCoveredScan(
		tbl, "idx_a",
		&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
		token.TokenGte, int64(1),
		[]bool{true, false, false},
	)
	t.Cleanup(func() { _ = scan.Close() })

	rows := drainScan(t, scan)
	if !scan.keyCovered {
		t.Fatal("a range scan selecting only the indexed column must be key-covered")
	}
	assertRowSet(t, rows, [][]any{
		{int64(1), nil, nil},
		{int64(1), nil, nil},
		{int64(2), nil, nil},
		{int64(1), nil, nil},
	})
	if c := scan.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0", c.CandidatesDecoded)
	}
}

// Contract: a composite leading-prefix scan whose projection selects the leading
// and trailing index columns reads the trailing column from the leaf key,
// including a NULL trailing component, and decodes no base row.
func TestIndexScan_KeyCoveredCompositePrefixDecodesNoBaseRow(t *testing.T) {
	tbl := keyCoveredScanTable(t)
	scan := newKeyCoveredScan(
		tbl, "idx_ab",
		&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
		token.TokenEq, int64(1),
		[]bool{true, true, false},
	)
	t.Cleanup(func() { _ = scan.Close() })

	rows := drainScan(t, scan)
	if !scan.keyCovered {
		t.Fatal("a projection selecting only index columns must be key-covered")
	}
	assertRowSet(t, rows, [][]any{
		{int64(1), int64(10), nil},
		{int64(1), int64(20), nil},
		{int64(1), nil, nil},
	})
	if c := scan.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0", c.CandidatesDecoded)
	}
}

// Contract: a composite leading-prefix scan whose projection selects only the
// leading index column reads it from the key and decodes no base row.
func TestIndexScan_KeyCoveredCompositePrefixOnlyDecodesNoBaseRow(t *testing.T) {
	tbl := keyCoveredScanTable(t)
	scan := newKeyCoveredScan(
		tbl, "idx_ab",
		&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
		token.TokenEq, int64(1),
		[]bool{true, false, false},
	)
	t.Cleanup(func() { _ = scan.Close() })

	rows := drainScan(t, scan)
	if !scan.keyCovered {
		t.Fatal("a projection selecting only the leading index column must be key-covered")
	}
	assertRowSet(t, rows, [][]any{
		{int64(1), nil, nil},
		{int64(1), nil, nil},
		{int64(1), nil, nil},
	})
	if c := scan.Counters(); c.CandidatesDecoded != 0 {
		t.Errorf("candidates decoded = %d, want 0", c.CandidatesDecoded)
	}
}

// Contract: a projection that selects a non-index column is not key-covered, so
// the scan decodes the base row and returns the right values.
func TestIndexScan_KeyCoveredNonIndexProjectionDecodes(t *testing.T) {
	tbl := keyCoveredScanTable(t)
	scan := newKeyCoveredScan(
		tbl, "idx_ab",
		&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
		token.TokenEq, int64(1),
		[]bool{true, true, true}, // c is not indexed
	)
	t.Cleanup(func() { _ = scan.Close() })

	rows := drainScan(t, scan)
	if scan.keyCovered {
		t.Fatal("a projection selecting a non-index column must not be key-covered")
	}
	assertRowSet(t, rows, [][]any{
		{int64(1), int64(10), "x"},
		{int64(1), int64(20), "y"},
		{int64(1), nil, "n"},
	})
	if c := scan.Counters(); c.CandidatesDecoded == 0 {
		t.Error("candidates decoded = 0, want the base row decoded for a non-index projection")
	}
}

// Contract: a key-covered projection over a workspace overlay still decodes, so a
// staged row's moved key is re-verified against the base row.
func TestIndexScan_KeyCoveredOverlayDecodes(t *testing.T) {
	tbl := keyCoveredScanTable(t)
	ws := table.NewWorkspace(nil)
	view := ws.ViewFor("t", tbl)
	if _, _, _, err := view.InsertRows([][]any{{int64(1), int64(30), "staged"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	scan := newKeyCoveredScan(
		view, "idx_ab",
		&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
		token.TokenEq, int64(1),
		[]bool{true, true, false},
	)
	t.Cleanup(func() { _ = scan.Close() })

	_ = drainScan(t, scan)
	if scan.keyCovered {
		t.Fatal("a scan over a workspace overlay must not be key-covered")
	}
	if c := scan.Counters(); c.CandidatesDecoded == 0 {
		t.Error("candidates decoded = 0, want a decode over a workspace overlay")
	}
}

// Contract: a projected index column whose key encoding is not value-preserving
// (a double, whose key normalizes -0.0 to +0.0; a timestamptz, whose key drops
// the UTC offset) is not key-covered, so the base row's exact value is returned.
func TestIndexScan_KeyCoveredLossyTypesDecode(t *testing.T) {
	t.Run("double keeps the sign of zero", func(t *testing.T) {
		tbl := newSeededTable(t,
			[]string{"id", "d"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "d", TypeID: encoding.TypeDouble},
			},
			[][]any{
				{int64(1), math.Copysign(0, -1)},
				{int64(2), float64(1)},
			},
		)
		registerCompositeIndex(t, tbl, []int{1}, []string{"d"}, "idx_d")
		scan := newKeyCoveredScan(
			tbl, "idx_d",
			&prql.ColumnRef{Index: 1, Name: "d", Type: prql.TypeFloat},
			token.TokenEq, math.Copysign(0, -1),
			[]bool{false, true},
		)
		t.Cleanup(func() { _ = scan.Close() })

		rows := drainScan(t, scan)
		if scan.keyCovered {
			t.Fatal("a double index column must not be key-covered")
		}
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1: %v", len(rows), rows)
		}
		f, ok := rows[0][1].(float64)
		if !ok || !math.Signbit(f) {
			t.Fatalf("value = %v, want -0.0 (sign preserved)", rows[0][1])
		}
	})

	t.Run("timestamptz keeps the offset", func(t *testing.T) {
		offset := encoding.TimestampTZ{Nanos: 1000, OffsetMinutes: 120}
		tbl := newSeededTable(t,
			[]string{"id", "at"},
			[]table.ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt},
				{Name: "at", TypeID: encoding.TypeTimestampTZ},
			},
			[][]any{
				{int64(1), offset},
				{int64(2), encoding.TimestampTZ{Nanos: 2000}},
			},
		)
		registerCompositeIndex(t, tbl, []int{1}, []string{"at"}, "idx_at")
		scan := newKeyCoveredScan(
			tbl, "idx_at",
			&prql.ColumnRef{Index: 1, Name: "at", Type: prql.TypeTimestamp},
			token.TokenEq, offset,
			[]bool{false, true},
		)
		t.Cleanup(func() { _ = scan.Close() })

		rows := drainScan(t, scan)
		if scan.keyCovered {
			t.Fatal("a timestamptz index column must not be key-covered")
		}
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1: %v", len(rows), rows)
		}
		got, ok := rows[0][1].(encoding.TimestampTZ)
		if !ok || got != offset {
			t.Fatalf("value = %v, want %+v (offset preserved)", rows[0][1], offset)
		}
	})
}

// Contract: for every probe shape, the key-covered values equal the base-decoded
// values — the differential that the fuzzer's join reference cannot cover for the
// scan.
func TestIndexScan_KeyCoveredMatchesBaseDecode(t *testing.T) {
	cases := []struct {
		name    string
		index   string
		ref     *prql.ColumnRef
		op      token.Type
		target  any
		project []bool
	}{
		{
			"single eq",
			"idx_a",
			&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
			token.TokenEq,
			int64(1),
			[]bool{true, false, false},
		},
		{
			"single range",
			"idx_a",
			&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
			token.TokenGte,
			int64(1),
			[]bool{true, false, false},
		},
		{
			"composite prefix",
			"idx_ab",
			&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
			token.TokenEq,
			int64(1),
			[]bool{true, true, false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbl := keyCoveredScanTable(t)
			covered := newKeyCoveredScan(tbl, tc.index, tc.ref, tc.op, tc.target, tc.project)
			t.Cleanup(func() { _ = covered.Close() })
			got := drainScan(t, covered)
			if !covered.keyCovered {
				t.Fatal("expected the key-covered path")
			}

			tbl2 := keyCoveredScanTable(t)
			base := newKeyCoveredScan(tbl2, tc.index, tc.ref, tc.op, tc.target, nil)
			t.Cleanup(func() { _ = base.Close() })
			want := drainScan(t, base)
			if base.keyCovered {
				t.Fatal("a nil projection must not be key-covered")
			}

			// Compare only the projected slots: the base decode fills them and
			// nils the rest, exactly as the key-covered path must.
			proj := func(rows [][]any) [][]any {
				out := make([][]any, len(rows))
				for i, r := range rows {
					sel := make([]any, len(r))
					for j := range r {
						if tc.project[j] {
							sel[j] = r[j]
						}
					}
					out[i] = sel
				}
				return out
			}
			assertRowSet(t, proj(got), proj(want))
		})
	}
}

// Contract: the key-covered path builds each candidate's values into one reused
// buffer, so a scan over N rows hands out N aliases of one slice, not N slices.
func TestIndexScan_KeyCoveredReusesValuesBuffer(t *testing.T) {
	tbl := keyCoveredScanTable(t)
	scan := newKeyCoveredScan(
		tbl, "idx_a",
		&prql.ColumnRef{Index: 0, Name: "a", Type: prql.TypeInt},
		token.TokenGte, int64(1),
		[]bool{true, false, false},
	)
	t.Cleanup(func() { _ = scan.Close() })

	ctx := context.Background()
	if err := scan.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	if !scan.keyCovered {
		t.Fatal("expected the key-covered path")
	}
	var bufs [][]any
	for {
		tup, err := scan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		bufs = append(bufs, tup.Values)
	}
	if len(bufs) < 2 {
		t.Fatalf("got %d rows, want at least 2", len(bufs))
	}
	for i := 1; i < len(bufs); i++ {
		if &bufs[i][0] != &bufs[i-1][0] {
			t.Fatalf("row %d built into a fresh buffer; the key-covered path must reuse one", i)
		}
	}
}
