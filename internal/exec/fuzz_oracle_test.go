package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/jsonb"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// scanOnlyView wraps a physical *table.Table implementing strictly table.View
// without embedding *table.Table, hiding all indexes, index statistics, and
// optional raw-filter/projection pushdown interfaces so planners must emit full
// table scans over the identical committed rows.
type scanOnlyView struct {
	base *table.Table
}

var _ table.View = (*scanOnlyView)(nil)

func (v *scanOnlyView) Schema() []string               { return v.base.Schema() }
func (v *scanOnlyView) ColumnMeta() []table.ColumnMeta { return v.base.ColumnMeta() }
func (v *scanOnlyView) Indexes() []table.IndexMeta     { return nil }
func (v *scanOnlyView) IndexTree(string) *index.Tree   { return nil }
func (v *scanOnlyView) DistinctKeys(string) (int, bool) {
	return 0, false
}

func (v *scanOnlyView) CountRange(string, []byte, []byte, bool, bool) (int, bool) {
	return 0, false
}
func (v *scanOnlyView) Scan() (table.RowIterator, error) { return v.base.Scan() }
func (v *scanOnlyView) ScanProjected([]bool) (table.RowIterator, error) {
	return v.base.Scan()
}
func (v *scanOnlyView) RowAt(id page.RowID) ([]any, error) { return v.base.RowAt(id) }
func (v *scanOnlyView) RowAtProjected(id page.RowID, p []bool) ([]any, error) {
	return v.base.RowAtProjected(id, p)
}

func (v *scanOnlyView) RowAtProjectedInto(dst []any, id page.RowID, p []bool) ([]any, error) {
	return v.base.RowAtProjectedInto(dst, id, p)
}
func (v *scanOnlyView) RowCount() int { return v.base.RowCount() }

func (v *scanOnlyView) ResolveIndexedValue(
	values []any,
	col string,
	cat *catalog.Catalog,
) (any, table.ColumnMeta, error) {
	return v.base.ResolveIndexedValue(values, col, cat)
}

func (v *scanOnlyView) InsertRows(
	rows [][]any,
	cat *catalog.Catalog,
) ([]page.RowID, []page.ID, []table.RowUndo, error) {
	return v.base.InsertRows(rows, cat)
}

func (v *scanOnlyView) UpdateRows(cells []table.CellUpdate, cat *catalog.Catalog) ([]page.ID, []table.RowUndo, error) {
	return v.base.UpdateRows(cells, cat)
}

func (v *scanOnlyView) DeleteRows(rowIDs []page.RowID, cat *catalog.Catalog) ([]page.ID, []table.RowUndo, error) {
	return v.base.DeleteRows(rowIDs, cat)
}

func (v *scanOnlyView) DeleteAll() ([]page.ID, []table.RowUndo, error) { return v.base.DeleteAll() }
func (v *scanOnlyView) UndoRows(entries []table.RowUndo) error         { return v.base.UndoRows(entries) }

func (v *scanOnlyView) PageImage(id page.ID) ([]byte, error) { return v.base.PageImage(id) }

func (v *scanOnlyView) SetPageLSN(id page.ID, lsn uint64) error { return v.base.SetPageLSN(id, lsn) }

type oracleProvider struct {
	name string
	view table.View
	phys *table.Table
}

func (p *oracleProvider) GetTable(name string) (table.View, error) {
	if strings.EqualFold(name, p.name) {
		return p.view, nil
	}
	return nil, fmt.Errorf("table not found: %s", name)
}

func (p *oracleProvider) GetPhysical(name string) (*table.Table, error) {
	if strings.EqualFold(name, p.name) && p.phys != nil {
		return p.phys, nil
	}
	return nil, fmt.Errorf("table not found: %s", name)
}

func buildOracleTable(tb testing.TB, data []byte) (*table.Table, *oracleProvider, *oracleProvider) {
	tb.Helper()
	r := &fuzzReader{data: data}

	schema := []string{"id", "grp", "score", "code", "tag", "uval", "body", "meta"}
	meta := []table.ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "grp", TypeID: encoding.TypeInt, IsNullable: true},
		{Name: "score", TypeID: encoding.TypeDouble, IsNullable: true},
		{Name: "code", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "tag", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "uval", TypeID: encoding.TypeInt, IsNullable: true},
		{Name: "body", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "meta", TypeID: encoding.TypeJSONB, IsNullable: true},
	}

	tbl := newTestTable(tb, schema, meta)
	nextIdxPage := uint32(1000)
	idxAlloc := func() (uint32, error) {
		id := nextIdxPage
		nextIdxPage++
		return id, nil
	}
	reg := func(im table.IndexMeta) {
		h, _ := idxAlloc()
		tbl.RegisterIndex(im, index.NewTree(h, idxAlloc))
	}
	reg(table.IndexMeta{Name: "idx_id", Columns: []string{"id"}, IsUnique: true})
	reg(table.IndexMeta{Name: "idx_grp", Columns: []string{"grp"}})
	reg(table.IndexMeta{Name: "idx_score", Columns: []string{"score"}})
	reg(table.IndexMeta{Name: "idx_code", Columns: []string{"code"}})
	reg(table.IndexMeta{Name: "idx_code_tag", Columns: []string{"code", "tag"}})
	reg(table.IndexMeta{Name: "idx_uval", Columns: []string{"uval"}, IsUnique: true})
	reg(table.IndexMeta{Name: "idx_body_fts", Columns: []string{"body"}, IsText: true})

	codes := []any{nil, "", "pre_a", "pre_b", "pre_c", "jazz", "rock", "zz"}
	tags := []any{nil, "", "t1", "t2", "t3"}
	bodies := []any{
		nil,
		"",
		"jazz radio",
		"Smooth JAZZ stream",
		"classic rock",
		"blues lounge",
		strings.Repeat("overflow-jazz-track-", 460),
	}

	nrows := 8 + r.intn(28)
	if len(data) > 0 && data[0]&1 == 1 {
		nrows = 90 + r.intn(90)
	}
	rows := make([][]any, nrows)
	usedUval := make(map[int64]bool, nrows)

	smallDoc, err := jsonb.Encode([]byte(`{"kind":"small","n":3,"nested":{"v":"ok"}}`))
	if err != nil {
		tb.Fatalf("encode smallDoc: %v", err)
	}
	largeDoc, err := jsonb.Encode([]byte(`{"kind":"large","n":42,"nested":{"v":"big"}}`))
	if err != nil {
		tb.Fatalf("encode largeDoc: %v", err)
	}

	for i := range nrows {
		var grp any
		switch v := r.intn(9); {
		case v < 3:
			grp = nil
		default:
			grp = int64(v - 5) // -2 .. 3
		}

		var score any
		switch v := r.intn(10); v {
		case 0, 1:
			score = nil
		case 2:
			score = math.Copysign(0, -1)
		case 3:
			score = math.NaN()
		default:
			score = float64(v-5) / 2.0
		}

		code := codes[r.intn(len(codes))]
		tag := tags[r.intn(len(tags))]

		var uval any
		if r.intn(3) != 0 {
			cand := int64(i*3 + r.intn(3))
			for usedUval[cand] {
				cand++
			}
			usedUval[cand] = true
			uval = cand
		}

		body := bodies[r.intn(len(bodies))]
		var doc any
		switch r.intn(4) {
		case 0:
			doc = nil
		case 1:
			doc = smallDoc
		default:
			doc = largeDoc
		}

		rows[i] = []any{int64(i + 1), grp, score, code, tag, uval, body, doc}
	}

	if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
		tb.Fatalf("InsertRows oracle table: %v", err)
	}
	idxProv := &oracleProvider{name: "items", view: tbl, phys: tbl}
	scanProv := &oracleProvider{name: "items", view: &scanOnlyView{base: tbl}, phys: tbl}
	return tbl, idxProv, scanProv
}

func runPlanRows(ctx context.Context, query string, provider table.Provider, batch bool) ([][]any, error) {
	plan, err := resolveAndBuild(query, provider, nil, nil)
	if err != nil {
		return nil, err
	}
	if !batch {
		if err := plan.Init(ctx); err != nil {
			_ = plan.Close()
			return nil, err
		}
		defer func() { _ = plan.Close() }()
		var out [][]any
		for range 10000 {
			tup, nerr := plan.Next(ctx)
			if errors.Is(nerr, io.EOF) {
				return out, nil
			}
			if nerr != nil {
				return nil, nerr
			}
			out = append(out, slices.Clone(tup.Values))
		}
		return out, nil
	}

	bo := AsBatch(plan)
	if err := bo.Init(ctx); err != nil {
		_ = bo.Close()
		return nil, err
	}
	defer func() { _ = bo.Close() }()
	var out [][]any
	for range 10000 {
		b, berr := bo.NextBatch(ctx)
		if errors.Is(berr, io.EOF) {
			return out, nil
		}
		if berr != nil {
			return nil, berr
		}
		for _, r := range b.Rows {
			out = append(out, slices.Clone(r))
		}
	}
	return out, nil
}

func exactRowsEqual(a, b [][]any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if joinRowKey(a[i]) != joinRowKey(b[i]) {
			return false
		}
	}
	return true
}

func oracleEquivalenceQueries(r *fuzzReader) []struct {
	q       string
	ordered bool
} {
	grpTargets := []string{"-2", "0", "2"}
	codeTargets := []string{`""`, `"pre_a"`, `"jazz"`}
	gVal := grpTargets[r.intn(len(grpTargets))]
	cVal := codeTargets[r.intn(len(codeTargets))]
	takeN := 1 + r.intn(10)

	return []struct {
		q       string
		ordered bool
	}{
		{q: fmt.Sprintf(`from items | filter grp == %s | select { id, grp }`, gVal)},
		{q: fmt.Sprintf(`from items | filter grp != %s | select { id, grp }`, gVal)},
		{q: fmt.Sprintf(`from items | filter grp >= %s && grp <= 2 | select { id, grp }`, gVal)},
		{q: `from items | filter grp == null | select { id }`},
		{q: `from items | filter grp != null | select { id }`},
		{q: `from items | filter score >= -1.0 && score <= 1.0 | select { id, score }`},
		{q: fmt.Sprintf(`from items | filter code == %s | select { id, code }`, cVal)},
		{q: `from items | filter code == "" | select { id, code }`},
		{q: `from items | filter code == null | select { id }`},
		{q: `from items | filter uval == 3 | select { id, uval }`},
		{q: `from items | filter code == "pre_a" && tag == "t1" | select { id }`},
		{q: `from items | filter code == "pre_a" && tag >= "t1" | select { id, tag }`},
		{q: `from items | filter (code | in ["", "pre_a", "jazz"]) | select { id, code }`},
		{q: `from items | filter (grp | in [-2, 0, 2]) | select { id, grp }`},
		{q: `from items | filter (text.starts_with "pre_" code) | select { id, code }`},
		{q: `from items | filter (text.contains "jazz" body) | select { id }`},
		{q: `from items | filter body ~ "jazz" | select { id }`},
		{q: `from items | filter (text.search "jazz") | select { id }`},
		{
			q: `from items | filter (json.get "$.kind" meta) == "large" | derive { n = json.get "$.n" meta, v = json.get "$.nested.v" meta } | select { id, n, v }`,
		},
		{q: fmt.Sprintf(`from items | sort { grp, id } | select { id, grp } | take %d`, takeN), ordered: true},
		{q: fmt.Sprintf(`from items | sort { -code, id } | select { id, code } | take %d`, takeN), ordered: true},
		{q: `from items | filter code != null | sort { -grp, id } | select { id, grp } | take 3..8`, ordered: true},
		{q: `from items | group {code} (take 1) | sort {code} | select { code }`, ordered: true},
		{q: `from items | group {grp} (take 1) | sort {grp} | select { grp }`, ordered: true},
		{q: `from items | group {code} (aggregate { n = count }) | select { code, n }`},
		{
			q: `from items | group {grp} (aggregate { n = count, s = sum id, mn = min score, mx = max score }) | select { grp, n, s, mn, mx }`,
		},
		{q: `from items | aggregate { n = count }`},
		{
			q: `from items | derive { tier = case [ grp > 1 => "hi", grp == 0 => "zero", true => "lo" ] } | select { id, tier }`,
		},
	}
}

func checkPlanEquivalenceOnce(t *testing.T, data []byte) {
	t.Helper()
	_, idxProv, scanProv := buildOracleTable(t, data)
	ctx := context.Background()
	queries := oracleEquivalenceQueries(&fuzzReader{data: data})

	for _, tc := range queries {
		idxRows, idxErr := runPlanRows(ctx, tc.q, idxProv, false)
		batchRows, batchErr := runPlanRows(ctx, tc.q, idxProv, true)
		scanRows, scanErr := runPlanRows(ctx, tc.q, scanProv, false)

		if (idxErr == nil) != (scanErr == nil) || (idxErr == nil) != (batchErr == nil) {
			t.Fatalf("error mismatch for %q: idx=%v batch=%v scan=%v", tc.q, idxErr, batchErr, scanErr)
		}
		if idxErr != nil {
			continue
		}
		if tc.ordered {
			if !exactRowsEqual(idxRows, scanRows) || !exactRowsEqual(idxRows, batchRows) {
				t.Fatalf("ordered mismatch for %q:\n  idx:   %v\n  batch: %v\n  scan:  %v",
					tc.q, idxRows, batchRows, scanRows)
			}
			continue
		}
		if !sameMultiset(idxRows, scanRows) || !sameMultiset(idxRows, batchRows) {
			t.Fatalf("multiset mismatch for %q:\n  idx:   %v\n  batch: %v\n  scan:  %v",
				tc.q, idxRows, batchRows, scanRows)
		}
	}
}

func oracleTLPPredicate(r *fuzzReader, depth int) string {
	atoms := []string{
		`grp == 0`,
		`grp != 0`,
		`grp < 1`,
		`grp >= -1`,
		`score > 0.0`,
		`score <= 0.0`,
		`code == ""`,
		`code == "pre_a"`,
		`code != "jazz"`,
		`tag >= "t1"`,
		`uval > 5`,
		`(grp | in [-2, 0, 2])`,
		`(code | in ["", "pre_a", "jazz"])`,
		`(text.starts_with "pre_" code)`,
		`(text.contains "jazz" body)`,
		`((json.get "$.kind" meta) == "large")`,
	}
	if depth <= 0 || len(r.data)-r.pos == 0 {
		return atoms[r.intn(len(atoms))]
	}
	switch r.intn(4) {
	case 0:
		return "!(" + oracleTLPPredicate(r, depth-1) + ")"
	case 1:
		return "(" + oracleTLPPredicate(r, depth-1) + " && " + oracleTLPPredicate(r, depth-1) + ")"
	case 2:
		return "(" + oracleTLPPredicate(r, depth-1) + " || " + oracleTLPPredicate(r, depth-1) + ")"
	default:
		return atoms[r.intn(len(atoms))]
	}
}

func checkTLPOnce(t *testing.T, data []byte) {
	t.Helper()
	_, idxProv, scanProv := buildOracleTable(t, data)
	ctx := context.Background()
	r := &fuzzReader{data: data}

	allRows, err := runPlanRows(ctx, `from items | select { id }`, scanProv, false)
	if err != nil {
		t.Fatalf("scan allRows: %v", err)
	}

	for range 6 {
		pred := oracleTLPPredicate(r, 2)
		qT := fmt.Sprintf(`from items | filter (%s) | select { id }`, pred)
		qF := fmt.Sprintf(`from items | filter !(%s) | select { id }`, pred)
		qN := fmt.Sprintf(`from items | filter ((%s) == null) | select { id }`, pred)

		idxT, err := runPlanRows(ctx, qT, idxProv, false)
		if err != nil {
			t.Fatalf("indexed T (%s): %v", pred, err)
		}
		idxF, err := runPlanRows(ctx, qF, idxProv, false)
		if err != nil {
			t.Fatalf("indexed F (%s): %v", pred, err)
		}
		idxN, err := runPlanRows(ctx, qN, idxProv, false)
		if err != nil {
			t.Fatalf("indexed N (%s): %v", pred, err)
		}

		scanT, err := runPlanRows(ctx, qT, scanProv, false)
		if err != nil {
			t.Fatalf("scan T (%s): %v", pred, err)
		}
		scanF, err := runPlanRows(ctx, qF, scanProv, false)
		if err != nil {
			t.Fatalf("scan F (%s): %v", pred, err)
		}
		scanN, err := runPlanRows(ctx, qN, scanProv, false)
		if err != nil {
			t.Fatalf("scan N (%s): %v", pred, err)
		}

		if !sameMultiset(idxT, scanT) || !sameMultiset(idxF, scanF) || !sameMultiset(idxN, scanN) {
			t.Fatalf("indexed vs scan diverged for predicate %q:\n  idx=(%v,%v,%v)\n  scan=(%v,%v,%v)",
				pred, idxT, idxF, idxN, scanT, scanF, scanN)
		}

		merged := make([][]any, 0, len(idxT)+len(idxF)+len(idxN))
		merged = append(merged, idxT...)
		merged = append(merged, idxF...)
		merged = append(merged, idxN...)
		if !sameMultiset(merged, allRows) {
			t.Fatalf("TLP partition violated for predicate %q: |T|=%d |F|=%d |N|=%d total=%d\n  merged=%v\n  all=%v",
				pred, len(idxT), len(idxF), len(idxN), len(allRows), merged, allRows)
		}
	}
}

func fuzzOracleCorpusSeeds() [][]byte {
	return [][]byte{
		{0},
		{1, 2, 3, 4, 5, 6, 7, 8},
		{2, 0, 1, 3, 0, 2, 1, 0, 3, 1},
		{3, 8, 7, 6, 5, 4, 3, 2, 1, 0, 11, 13, 17, 19},
		{0xFF, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07},
		{0x12, 0x34, 0x56, 0x78, 0x9A, 0xBC, 0xDE, 0xF0},
		{0x05, 0x00, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03},
		{0x07, 0xFF, 0xFE, 0xFD, 0xFC, 0xFB, 0xFA, 0xF9},
		{0x08, 0x04, 0x04, 0x04, 0x02, 0x02, 0x01, 0x01},
		{0x0B, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70},
		{0x10, 0xAA, 0x55, 0xAA, 0x55, 0xAA, 0x55, 0xAA},
		{0x15, 0x03, 0x06, 0x09, 0x0C, 0x0F, 0x12, 0x15},
	}
}

// FuzzQueryPlanEquivalence verifies indexed, raw-filtered, loose-scan,
// order-scan, and batch query plans agree with full-table sequential scans.
func FuzzQueryPlanEquivalence(f *testing.F) {
	for _, s := range fuzzOracleCorpusSeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		checkPlanEquivalenceOnce(t, data)
	})
}

// FuzzTernaryLogicPartitioning verifies three-valued boolean partitioning
// P ∪ !P ∪ (P == null) across indexed and unindexed query plans.
func FuzzTernaryLogicPartitioning(f *testing.F) {
	for _, s := range fuzzOracleCorpusSeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		checkTLPOnce(t, data)
	})
}

// TestQueryOracles_RandomizedSweep runs deterministic pseudo-random tables and
// predicates through both query equivalence and TLP oracles on every test run.
func TestQueryOracles_RandomizedSweep(t *testing.T) {
	runs := 100
	if testing.Short() {
		runs = 30
	}
	if raw := os.Getenv("ZENITH_ORACLE_RUNS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			t.Fatalf("invalid ZENITH_ORACLE_RUNS=%q", raw)
		}
		runs = n
	}

	rng := rand.New(rand.NewPCG(0x20261129, 0x9e3779b97f4a7c15))
	buf := make([]byte, 48)
	for i := range runs {
		for j := range buf {
			buf[j] = byte(rng.IntN(256))
		}
		t.Run(fmt.Sprintf("equi_%03d", i), func(t *testing.T) {
			checkPlanEquivalenceOnce(t, buf)
		})
		t.Run(fmt.Sprintf("tlp_%03d", i), func(t *testing.T) {
			checkTLPOnce(t, buf)
		})
	}
}
