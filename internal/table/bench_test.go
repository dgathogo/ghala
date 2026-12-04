package table

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"ghala.dev/internal/buffer"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
	"ghala.dev/internal/storage"
)

func benchTable(b *testing.B) *Table {
	b.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	p, err := newBenchPool()
	if err != nil {
		b.Fatalf("NewPool: %v", err)
	}
	tbl.SetPool(p)
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	tbl.RegisterIndex(IndexMeta{Name: "idx_email", Columns: []string{"email"}, IsUnique: true},
		index.NewTree(1, func() (uint32, error) { return 2, nil }))
	return tbl
}

// newBenchPool returns a buffer pool over a RAM-backed page store (the test
// helper's construction, without its testing.T plumbing).
func newBenchPool() (*buffer.Pool, error) {
	return buffer.NewPool(storage.NewMemIO(), 64)
}

// seedRows inserts n rows (id = i, email = "u<i>@x", fixed width) and returns
// their RowIDs. Fixed-width emails keep updates same-size, so the update
// benchmark measures in-place rewrite + index surgery, not overflow reallocation.
func seedRows(b *testing.B, tbl *Table, n int) []page.RowID {
	b.Helper()
	rows := make([][]any, 0, n)
	for i := range n {
		rows = append(rows, []any{int64(i), fmt.Sprintf("u%06d@x", i)})
	}
	rowIDs, _, _, err := tbl.InsertRows(rows, catalog.NewCatalog())
	if err != nil {
		b.Fatalf("seed insert: %v", err)
	}
	return rowIDs
}

// BenchmarkInsertRows measures batched inserts into a table already holding n
// live rows: unique-index collision checks, row serialization, heap append,
// and index entry insertion.
func BenchmarkInsertRows(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			tbl := benchTable(b)
			seedRows(b, tbl, n)
			cat := catalog.NewCatalog()

			const batch = 100
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				rows := make([][]any, 0, batch)
				for j := range batch {
					rows = append(rows, []any{int64(1 << 40), fmt.Sprintf("bench%d@x", j)})
				}
				b.StartTimer()

				if _, _, _, err := tbl.InsertRows(rows, cat); err != nil {
					b.Fatal(err)
				}

				b.StopTimer()
				// Drop the batch so every iteration sees the same n live rows.
				delIDs := make([]page.RowID, 0, batch)
				iter, err := tbl.Scan()
				if err != nil {
					b.Fatal(err)
				}
				for {
					row, err := iter.Next()
					if err != nil {
						break
					}
					if row.Values[0] == int64(1<<40) {
						delIDs = append(delIDs, row.RowID)
					}
				}
				_ = iter.Close()
				if _, _, err := tbl.DeleteRows(delIDs, cat); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			b.ReportMetric(float64(batch*b.N)/b.Elapsed().Seconds(), "rows/sec")
		})
	}
}

// BenchmarkUpdateRows measures in-place cell updates that also move a unique
// index key (old key out, new key in): slot read, row decode, re-encode,
// slot rewrite, index surgery.
func BenchmarkUpdateRows(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			tbl := benchTable(b)
			rowIDs := seedRows(b, tbl, n)
			cat := catalog.NewCatalog()

			const batch = 100
			b.ReportAllocs()
			for b.Loop() {
				cells := make([]CellUpdate, 0, batch)
				for j := range batch {
					// Update the email of every 100th row: the index key moves
					// on every update.
					idx := (j * 100) % len(rowIDs)
					cells = append(cells, CellUpdate{
						RowID:  rowIDs[idx],
						ColIdx: 1,
						NewVal: fmt.Sprintf("w%06d@x", j),
					})
				}
				if _, _, err := tbl.UpdateRows(cells, cat); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(batch*b.N)/b.Elapsed().Seconds(), "rows/sec")
		})
	}
}

func BenchmarkUpdateRows_TextIndexDiff(b *testing.B) {
	setup := func(b *testing.B) (*Table, []page.RowID, *catalog.Catalog) {
		b.Helper()
		tbl := NewTableWithMeta(
			[]string{"id", "title", "body", "hits"},
			[]ColumnMeta{
				{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
				{Name: "title", TypeID: encoding.TypeVarchar},
				{Name: "body", TypeID: encoding.TypeVarchar},
				{Name: "hits", TypeID: encoding.TypeInt},
			},
		)
		tbl.SetRootPageID(10)
		p, err := newBenchPool()
		if err != nil {
			b.Fatalf("NewPool: %v", err)
		}
		tbl.SetPool(p)
		next := uint32(11)
		alloc := func() (uint32, error) {
			id := next
			next++
			return id, nil
		}
		tbl.SetHeapAllocator(alloc)
		tbl.RegisterIndex(IndexMeta{Name: "fts", Columns: []string{"title", "body"}, IsText: true},
			index.NewTree(1, alloc))
		cat := catalog.NewCatalog()
		rows := make([][]any, 200)
		for i := range rows {
			rows[i] = []any{
				int64(i),
				fmt.Sprintf("Station %03d Smooth Jazz FM", i),
				"Continuous ambient and classic jazz broadcast worldwide",
				int64(i),
			}
		}
		rowIDs, _, _, err := tbl.InsertRows(rows, cat)
		if err != nil {
			b.Fatalf("InsertRows: %v", err)
		}
		return tbl, rowIDs, cat
	}

	b.Run("unchanged_text_column", func(b *testing.B) {
		tbl, rowIDs, cat := setup(b)
		sameTitles := make([]string, len(rowIDs))
		for j := range rowIDs {
			sameTitles[j] = fmt.Sprintf("Station %03d Smooth Jazz FM", j)
		}
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			rowIdx := i % len(rowIDs)
			rid := rowIDs[rowIdx]
			i++
			cells := []CellUpdate{
				{RowID: rid, ColIdx: 1, NewVal: sameTitles[rowIdx]},
				{RowID: rid, ColIdx: 3, NewVal: int64(i)},
			}
			touched, _, err := tbl.UpdateRows(cells, cat)
			if err != nil {
				b.Fatal(err)
			}
			if len(touched) == 0 {
				b.Fatal("expected non-noop update")
			}
		}
	})

	b.Run("partial_word_edit", func(b *testing.B) {
		tbl, rowIDs, cat := setup(b)
		jazzTitles := make([]string, len(rowIDs))
		soulTitles := make([]string, len(rowIDs))
		for j := range rowIDs {
			jazzTitles[j] = fmt.Sprintf("Station %03d Smooth Jazz FM", j)
			soulTitles[j] = fmt.Sprintf("Station %03d Smooth Soul FM", j)
		}
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			rowIdx := i % len(rowIDs)
			pass := i / len(rowIDs)
			title := soulTitles[rowIdx]
			if pass%2 == 1 {
				title = jazzTitles[rowIdx]
			}
			i++
			cells := []CellUpdate{{RowID: rowIDs[rowIdx], ColIdx: 1, NewVal: title}}
			touched, _, err := tbl.UpdateRows(cells, cat)
			if err != nil {
				b.Fatal(err)
			}
			if len(touched) == 0 {
				b.Fatal("expected non-noop update")
			}
		}
	})
}

// BenchmarkDeleteRows measures slot deletion plus index-tree rebuild over a
// table holding n live rows.
func BenchmarkDeleteRows(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			cat := catalog.NewCatalog()

			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				tbl := benchTable(b)
				rowIDs := seedRows(b, tbl, n)
				b.StartTimer()

				// Delete every 10th row: the index rebuild dominates, and the
				// workload is identical every iteration.
				delIDs := make([]page.RowID, 0, n/10)
				for i := 0; i < len(rowIDs); i += 10 {
					delIDs = append(delIDs, rowIDs[i])
				}
				if _, _, err := tbl.DeleteRows(delIDs, cat); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64((n/10)*b.N)/b.Elapsed().Seconds(), "rows/sec")
		})
	}
}

// BenchmarkSerializeRow isolates the per-row encode cost: leaf layout, varint
// headers, varchar bytes.
func BenchmarkSerializeRow(b *testing.B) {
	tbl := benchTable(b)
	row := []any{int64(42), "benchmark@example.com"}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := SerializeRow(tbl, row); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkScan measures the read path: a full heap-chain scan through the
// View seam, decoding every row from its pinned page frame. Two live-row counts
// separate per-page overhead (1k) from heap-chain traversal (100k).
func BenchmarkScan(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			tbl := benchTable(b)
			seedRows(b, tbl, n)

			b.ReportAllocs()
			for b.Loop() {
				iter, err := tbl.Scan()
				if err != nil {
					b.Fatal(err)
				}
				for {
					_, err := iter.Next()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				_ = iter.Close()
			}
			b.ReportMetric(float64(n*b.N)/b.Elapsed().Seconds(), "rows/sec")
		})
	}
}

// BenchmarkScanProjected measures the projection-pushdown read path: the same
// heap-chain scan, decoding only the selected column. The gap against
// BenchmarkScan is the cost of decoding the unselected columns.
func BenchmarkScanProjected(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			tbl := benchTable(b)
			seedRows(b, tbl, n)
			project := []bool{true, false}

			b.ReportAllocs()
			for b.Loop() {
				iter, err := tbl.ScanProjected(project)
				if err != nil {
					b.Fatal(err)
				}
				for {
					_, err := iter.Next()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				_ = iter.Close()
			}
			b.ReportMetric(float64(n*b.N)/b.Elapsed().Seconds(), "rows/sec")
		})
	}
}

// BenchmarkScanBatch measures the batch-transport read path: the same heap-chain
// scan, drained one page at a time through NextBatch. The gap against
// BenchmarkScan is the per-row call overhead the batch amortizes across a page.
func BenchmarkScanBatch(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("rows=%d", n), func(b *testing.B) {
			tbl := benchTable(b)
			seedRows(b, tbl, n)

			b.ReportAllocs()
			for b.Loop() {
				iter, err := tbl.Scan()
				if err != nil {
					b.Fatal(err)
				}
				bi := iter.(BatchRowIterator)
				for {
					_, err := bi.NextBatch()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				_ = iter.Close()
			}
			b.ReportMetric(float64(n*b.N)/b.Elapsed().Seconds(), "rows/sec")
		})
	}
}

// BenchmarkWorkspace_UpdateStatements measures a transaction of many single-row
// update statements into one workspace. The unique-key index must be refreshed
// for the rows each statement touched, not rebuilt from every patched row, or
// the cost grows O(N²) in the number of statements.
func BenchmarkWorkspace_UpdateStatements(b *testing.B) {
	const statements = 1000
	tbl := benchTable(b)
	rowIDs := seedRows(b, tbl, statements)

	b.ReportAllocs()
	for b.Loop() {
		ws := NewWorkspace(nil)
		view := ws.ViewFor("t", tbl)
		for i, id := range rowIDs {
			if _, _, err := view.UpdateRows(
				[]CellUpdate{{RowID: id, ColIdx: 1, NewVal: fmt.Sprintf("w%06d@x", i)}},
				nil,
			); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkWorkspace_DeleteStatements measures a transaction of many single-row
// delete statements into one workspace over a table whose rows all carry a
// staged patch. The key indexes must be refreshed for the rows each statement
// deleted, not rebuilt from every patched row, or the cost grows O(N²).
func BenchmarkWorkspace_DeleteStatements(b *testing.B) {
	const statements = 1000
	tbl := benchTable(b)
	rowIDs := seedRows(b, tbl, statements)

	b.ReportAllocs()
	for b.Loop() {
		ws := NewWorkspace(nil)
		view := ws.ViewFor("t", tbl)
		// Patch every row so each carries a staged patch to rebuild from.
		cells := make([]CellUpdate, 0, statements)
		for i, id := range rowIDs {
			cells = append(cells, CellUpdate{RowID: id, ColIdx: 1, NewVal: fmt.Sprintf("w%06d@x", i)})
		}
		if _, _, err := view.UpdateRows(cells, nil); err != nil {
			b.Fatal(err)
		}
		for _, id := range rowIDs {
			if _, _, err := view.DeleteRows([]page.RowID{id}, nil); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkWorkspace_Savepoint measures capturing a savepoint over a workspace
// holding n staged rows. It must be O(1) and allocation-free: the savepoint
// records only the mutation-log length, so its cost does not grow with the
// staged state. Before the undo log it deep-copied the whole state, making a
// transaction of N rows O(N²) because a savepoint is taken per statement.
func BenchmarkWorkspace_Savepoint(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("staged=%d", n), func(b *testing.B) {
			tbl := benchTable(b)
			ws := NewWorkspace(nil)
			view := ws.ViewFor("t", tbl)
			rows := make([][]any, 0, n)
			for i := range n {
				rows = append(rows, []any{int64(i), fmt.Sprintf("u%d@x", i)})
			}
			if _, _, _, err := view.InsertRows(rows, nil); err != nil {
				b.Fatalf("stage: %v", err)
			}

			b.ReportAllocs()
			for b.Loop() {
				_ = ws.Savepoint()
			}
		})
	}
}

func benchStagedOverlay(b *testing.B, n int) (IndexOverlay, []byte) {
	b.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	pool, err := buffer.NewPool(storage.NewMemIO(), 64)
	if err != nil {
		b.Fatalf("NewPool: %v", err)
	}
	tbl.SetPool(pool)
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) { id := next; next++; return id, nil })
	tbl.RegisterIndex(IndexMeta{Name: "idx_email", Columns: []string{"email"}}, nil)

	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", tbl)
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i + 1), fmt.Sprintf("u%06d@x", i)}
	}
	if _, _, _, err := view.InsertRows(rows, nil); err != nil {
		b.Fatalf("staged insert: %v", err)
	}

	key, ok, err := index.EncodeIndexKey(
		ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(),
		"u000500@x",
	)
	if err != nil || !ok {
		b.Fatalf("encode key: ok=%v err=%v", ok, err)
	}
	return view.(IndexOverlay), key
}

// BenchmarkWorkspaceOverlay_StagedCandidates measures a probe against a large
// staged set once the overlay is cached: the per-probe cost is the exact-key
// lookup, independent of the staged row count.
func BenchmarkWorkspaceOverlay_StagedCandidates(b *testing.B) {
	ov, key := benchStagedOverlay(b, 2000)
	if _, err := ov.StagedIndexCandidates("idx_email", key, key, true, true); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ov.StagedIndexCandidates("idx_email", key, key, true, true); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWorkspaceOverlay_StagedCandidatesRebuild forces the overlay to be
// rebuilt on every probe, reproducing the pre-cache cost (re-encode and
// range-test every staged row per probe) for comparison.
func BenchmarkWorkspaceOverlay_StagedCandidatesRebuild(b *testing.B) {
	ov, key := benchStagedOverlay(b, 2000)
	w := ov.(*workspaceView)
	b.ReportAllocs()
	for b.Loop() {
		w.tw.invalidateOverlay()
		if _, err := ov.StagedIndexCandidates("idx_email", key, key, true, true); err != nil {
			b.Fatal(err)
		}
	}
}
