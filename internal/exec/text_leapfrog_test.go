package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/table"
)

func buildLargeTextCorpusTable(t testing.TB, rowCount int) (*table.Table, table.IndexMeta, *catalog.Catalog) {
	t.Helper()
	tbl := newTestTable(
		t,
		[]string{"id", "title", "body"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "body", TypeID: encoding.TypeVarchar},
		},
	)
	nextID := uint32(900)
	alloc := func() (uint32, error) {
		id := nextID
		nextID++
		return id, nil
	}
	tree := index.NewTree(nextID, alloc)
	nextID++
	meta := table.IndexMeta{Name: "idx_fts", Columns: []string{"title", "body"}, IsText: true}
	tbl.RegisterIndex(meta, tree)

	cat := catalog.NewCatalog()
	rows := make([][]any, rowCount)
	for i := range rowCount {
		genre := "common_prefix_station"
		if i%3 == 0 {
			genre = "café_smooth_jazz"
		}
		rows[i] = []any{
			int64(i),
			fmt.Sprintf("%s_item_%04d", genre, i),
			fmt.Sprintf("broadcast feed description number_%04d", i),
		}
	}
	if _, _, _, err := tbl.InsertRows(rows, cat); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	return tbl, meta, cat
}

func collectOpIDs(t *testing.T, op Operator) []int64 {
	t.Helper()
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = op.Close() }()
	var ids []int64
	for {
		tup, err := op.Next(context.Background())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	slices.Sort(ids)
	return ids
}

func TestTextLeapfrog_ScanAndSearchParity(t *testing.T) {
	tbl, meta, cat := buildLargeTextCorpusTable(t, 1200)

	// Delete a slice of rows and update one so empty holes / stale entries are exercised.
	rows, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	delIDs := []page.RowID{rows[10].RowID, rows[500].RowID, rows[1100].RowID}
	if _, _, err := tbl.DeleteRows(delIDs, cat); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	if _, _, err := tbl.UpdateRows([]table.CellUpdate{
		{RowID: rows[42].RowID, ColIdx: 1, NewVal: "rare_updated_beacon_xyz"},
	}, cat); err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	if err := tbl.VerifyIndexes(cat); err != nil {
		t.Fatalf("VerifyIndexes: %v", err)
	}

	needles := []string{
		"station_item_0999", // selective suffix after common prefix
		"common_prefix",     // high-frequency match
		"café_smooth",       // non-ASCII UTF-8
		"description",       // only in body (ordinal 1)
		"beacon_xyz",        // updated row
		"ja",                // < 3 bytes -> scan fallback
		"item_0500",         // deleted row -> 0 results
		"zzzz_nonexistent",  // 0 results
	}

	for _, needle := range needles {
		t.Run("search_"+needle, func(t *testing.T) {
			idxOp := NewTextSearchOperator("items", meta.Name, []string{"title", "body"}, needle, tbl)
			scanOp := NewTextSearchOperator("items", "", []string{"title", "body"}, needle, tbl)
			got := collectOpIDs(t, idxOp)
			want := collectOpIDs(t, scanOp)
			if !slices.Equal(got, want) {
				t.Fatalf("TextSearch(%q): got %v, want %v", needle, got, want)
			}
		})
		t.Run("scan_"+needle, func(t *testing.T) {
			ref := &prql.ColumnRef{Name: "title", Index: 1}
			idxOp := NewTextScanOperator("items", meta.Name, ref, strings.ToLower(needle), 0, tbl)
			scanOp := NewTextScanOperator("items", "", ref, strings.ToLower(needle), 0, tbl)
			got := collectOpIDs(t, idxOp)
			want := collectOpIDs(t, scanOp)
			if !slices.Equal(got, want) {
				t.Fatalf("TextScan(%q): got %v, want %v", needle, got, want)
			}
		})
	}
}

func TestTextLeapfrog_SingleAndMultiTrigramDirect(t *testing.T) {
	tbl, meta, _ := buildLargeTextCorpusTable(t, 400)
	tree := tbl.IndexTree(meta.Name)

	// 1 trigram directly via leapfrogTextColumn.
	tri1 := table.TextTrigrams("item_01") // > 1 trigram; use exact 3-byte needle
	if len(tri1) == 0 {
		t.Fatal("expected trigrams")
	}
	idsSingle, err := leapfrogTextColumn(context.Background(), nil, tree, 0, tri1[:1])
	if err != nil {
		t.Fatalf("leapfrog 1 trigram: %v", err)
	}
	if len(idsSingle) == 0 {
		t.Fatal("expected matches for single trigram")
	}
	if !slices.IsSorted(idsSingle) {
		t.Fatal("expected sorted RowIDs from single-trigram leapfrog")
	}

	// Empty trigrams / nil tree / invalid ordinal.
	emptyIDs, err := leapfrogTextColumn(context.Background(), nil, tree, 0, nil)
	if err != nil || len(emptyIDs) != 0 {
		t.Fatalf("expected empty on nil trigrams, got %v err=%v", emptyIDs, err)
	}
	nilIDs, err := leapfrogTextColumn(context.Background(), nil, nil, 0, tri1)
	if err != nil || len(nilIDs) != 0 {
		t.Fatalf("expected empty on nil tree, got %v err=%v", nilIDs, err)
	}
	if _, err := leapfrogTextColumn(context.Background(), nil, tree, 256, tri1); err == nil {
		t.Fatal("expected error for ordinal out of byte range")
	}

	// > 16 trigrams (heap path) matches full scan.
	longNeedle := "common_prefix_station_item_0398" // > 16 distinct trigrams (398 % 3 != 0)
	if len(table.TextTrigrams(longNeedle)) <= 16 {
		t.Fatalf("test setup expected >16 trigrams")
	}
	gotLong := collectOpIDs(t, NewTextSearchOperator("items", meta.Name, []string{"title", "body"}, longNeedle, tbl))
	wantLong := collectOpIDs(t, NewTextSearchOperator("items", "", []string{"title", "body"}, longNeedle, tbl))
	if !slices.Equal(gotLong, wantLong) || len(gotLong) != 1 {
		t.Fatalf("long >16 trigram search = %v, want %v", gotLong, wantLong)
	}

	// Pre-canceled context exits cleanly for both 1-trigram and k-way leapfrog.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := leapfrogTextColumn(cancelCtx, nil, tree, 0, tri1[:1]); !errors.Is(err, context.Canceled) {
		t.Fatalf("1-trigram canceled err = %v, want context.Canceled", err)
	}
	if _, err := leapfrogTextColumn(cancelCtx, nil, tree, 0, tri1); !errors.Is(err, context.Canceled) {
		t.Fatalf("k-way canceled err = %v, want context.Canceled", err)
	}

	// ordinal == 255 + [0xFF, 0xFF, 0xFF] (hi == nil open upper bound) + duplicate RowIDs.
	nextSpecial := uint32(950)
	spTree := index.NewTree(nextSpecial, func() (uint32, error) {
		nextSpecial++
		return nextSpecial, nil
	})
	ffTri := [3]byte{0xFF, 0xFF, 0xFF}
	kFF := make([]byte, 12)
	kFF[0] = 255
	copy(kFF[1:4], ffTri[:])
	// Insert duplicate RowID 42 and RowID 99 under (255, 0xFF, 0xFF, 0xFF).
	for _, rid := range []page.RowID{42, 42, 99} {
		// Copy kFF with big-endian RID suffix.
		kc := slices.Clone(kFF)
		kc[11] = byte(rid)
		_ = spTree.Insert(kc, rid)
	}
	gotFF, err := leapfrogTextColumn(context.Background(), nil, spTree, 255, [][3]byte{ffTri})
	if err != nil {
		t.Fatalf("255/0xFF leapfrog: %v", err)
	}
	if !slices.Equal(gotFF, []page.RowID{42, 99}) {
		t.Fatalf("255/0xFF RowIDs = %v, want [42 99]", gotFF)
	}

	// Workspace overlay staged inserts, updates, and deletes on both TextScan and TextSearch.
	ws := table.NewWorkspace(nil)
	ov := ws.ViewFor("items", tbl)
	allRows, _ := table.ScanAll(tbl)
	if _, _, _, err := ov.InsertRows([][]any{{int64(9999), "staged_overlay_unique_jazz", "body"}}, nil); err != nil {
		t.Fatalf("overlay insert: %v", err)
	}
	if _, _, err := ov.UpdateRows([]table.CellUpdate{
		{RowID: allRows[5].RowID, ColIdx: 1, NewVal: "updated_overlay_needle_wxyz"},
	}, nil); err != nil {
		t.Fatalf("overlay update: %v", err)
	}
	if _, _, err := ov.DeleteRows([]page.RowID{allRows[7].RowID}, nil); err != nil {
		t.Fatalf("overlay delete: %v", err)
	}
	for _, needle := range []string{"staged_overlay_unique", "updated_overlay_needle", "item_0007"} {
		opSearch := NewTextSearchOperator("items", meta.Name, []string{"title", "body"}, needle, ov)
		scanSearch := NewTextSearchOperator("items", "", []string{"title", "body"}, needle, ov)
		if !slices.Equal(collectOpIDs(t, opSearch), collectOpIDs(t, scanSearch)) {
			t.Fatalf("overlay TextSearch(%q) mismatch", needle)
		}
		ref := &prql.ColumnRef{Name: "title", Index: 1}
		opScan := NewTextScanOperator("items", meta.Name, ref, needle, 0, ov)
		scanScan := NewTextScanOperator("items", "", ref, needle, 0, ov)
		if !slices.Equal(collectOpIDs(t, opScan), collectOpIDs(t, scanScan)) {
			t.Fatalf("overlay TextScan(%q) mismatch", needle)
		}
	}
}

func BenchmarkTextSearch_Leapfrog(b *testing.B) {
	tbl, meta, _ := buildLargeTextCorpusTable(b, 4000)
	ctx := context.Background()

	b.Run("selective_suffix_on_common_prefix", func(b *testing.B) {
		op := NewTextSearchOperator(
			"items", meta.Name, []string{"title", "body"},
			"common_prefix_station_item_3997", tbl,
		)
		defer func() { _ = op.Close() }()
		b.ReportAllocs()
		for b.Loop() {
			if err := op.Init(ctx); err != nil {
				b.Fatalf("Init: %v", err)
			}
			for {
				_, err := op.Next(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					b.Fatalf("Next: %v", err)
				}
			}
		}
	})

	b.Run("single_col_text_scan", func(b *testing.B) {
		ref := &prql.ColumnRef{Name: "title", Index: 1}
		op := NewTextScanOperator(
			"items", meta.Name, ref, "common_prefix_station_item_3997", 0, tbl,
		)
		defer func() { _ = op.Close() }()
		b.ReportAllocs()
		for b.Loop() {
			if err := op.Init(ctx); err != nil {
				b.Fatalf("Init: %v", err)
			}
			for {
				_, err := op.Next(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					b.Fatalf("Next: %v", err)
				}
			}
		}
	})
}
