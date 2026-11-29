package table

import (
	"bytes"
	"errors"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// workspaceView is the writer's view of one table inside a transaction: reads
// merge the committed state with the transaction's staged changes
// (read-your-own-writes), and mutations stage into the workspace instead of
// touching committed pages. It implements View, so the statement executors
// and the query engine consume it exactly as they consume a committed view —
// the single data path absorbs the overlay.
//
// The catalog parameter of the mutation methods is accepted for View
// conformance; the workspace checks constraints against the catalog it was
// constructed with.
type workspaceView struct {
	ws *Workspace
	tw *tableWorkspace
}

// Schema returns the table's column names in declaration order.
func (w *workspaceView) Schema() []string { return w.tw.base.Schema() }

// ColumnMeta returns the per-column type and constraint metadata.
func (w *workspaceView) ColumnMeta() []ColumnMeta { return w.tw.base.ColumnMeta() }

// Indexes returns the metadata of every index registered on the table.
func (w *workspaceView) Indexes() []IndexMeta { return w.tw.base.Indexes() }

// IndexTree returns the live committed tree for the named index, or nil.
// Staged index state is overlaid separately (StagedIndexCandidates).
func (w *workspaceView) IndexTree(name string) *index.Tree { return w.tw.base.IndexTree(name) }

// DistinctKeys returns the number of distinct keys in the named index's tree,
// read through the base table's read lock.
func (w *workspaceView) DistinctKeys(name string) (int, bool) {
	return w.tw.base.DistinctKeys(name)
}

// CountRange returns the number of committed index entries in [lo, hi],
// read through the base table's read lock.
func (w *workspaceView) CountRange(name string, lo, hi []byte, inclLo, inclHi bool) (int, bool) {
	return w.tw.base.CountRange(name, lo, hi, inclLo, inclHi)
}

// Scan returns an iterator over the merged committed + staged rows: committed
// rows in physical order (with staged patches applied, staged deletes
// removed), then staged inserts in stage order.
func (w *workspaceView) Scan() (RowIterator, error) {
	return w.ScanProjected(nil)
}

// ScanProjected is Scan with projection pushdown: the merged rows decode only
// the selected columns, and the staged rows are projected to match. A projection
// the base table cannot apply (a nil or mismatched projection, or a table with
// composite columns) is dropped, so the staged rows are never projected while
// the committed rows decode every column.
func (w *workspaceView) ScanProjected(project []bool) (RowIterator, error) {
	return w.ScanProjectedFiltered(project, nil)
}

// ScanProjectedFiltered implements RawFilterableView for the workspace view.
// When the workspace has no staged mutations on this table, it delegates
// directly to the base view so raw-byte filtering runs without mergedIterator
// wrapping. When staged inserts/deletes exist without patches, the raw filter
// still safely prunes committed base rows.
func (w *workspaceView) ScanProjectedFiltered(project []bool, filter *encoding.RawFilterSpec) (RowIterator, error) {
	if !projectable(project, w.tw.base.ColumnMeta()) {
		project = nil
	}
	if !w.tw.deleteAll && len(w.tw.staged) == 0 && len(w.tw.patches) == 0 && len(w.tw.deleted) == 0 {
		if filter != nil {
			if rfv, ok := w.tw.base.(RawFilterableView); ok {
				return rfv.ScanProjectedFiltered(project, filter)
			}
		}
		return w.tw.base.ScanProjected(project)
	}
	if w.tw.deleteAll {
		return &mergedIterator{
			tw:       w.tw,
			meta:     w.tw.base.ColumnMeta(),
			project:  project,
			baseDone: true,
		}, nil
	}
	var base RowIterator
	var err error
	if filter != nil && len(w.tw.patches) == 0 {
		if rfv, ok := w.tw.base.(RawFilterableView); ok {
			base, err = rfv.ScanProjectedFiltered(project, filter)
		} else {
			base, err = w.tw.base.ScanProjected(project)
		}
	} else {
		base, err = w.tw.base.ScanProjected(project)
	}
	if err != nil {
		return nil, err
	}
	return &mergedIterator{
		base:    base,
		tw:      w.tw,
		meta:    w.tw.base.ColumnMeta(),
		project: project,
	}, nil
}

// RowAt decodes the merged row at the given RowID: a tentative ID resolves to
// the staged values, a hidden committed ID reports the slot as deleted, and a
// committed ID returns the committed payload with staged patches applied.
func (w *workspaceView) RowAt(id page.RowID) ([]any, error) {
	if id.Flags() != 0 {
		s, ok := w.tw.tentative[id]
		if !ok || s.dead {
			return nil, page.ErrSlotDeleted
		}
		// Copied for the same reason as the merged iterator: the staged values
		// slice is reused verbatim by Apply.
		return append([]any(nil), s.vals...), nil
	}
	if w.tw.hidden(id) {
		return nil, page.ErrSlotDeleted
	}
	row, err := w.tw.base.RowAt(id)
	if err != nil {
		return nil, err
	}
	if cells, ok := w.tw.patches[id]; ok {
		row = applyCellUpdates(w.tw.base.ColumnMeta(), row, cells)
	}
	return row, nil
}

// RowAtProjected decodes the merged row at the given RowID, materializing only
// the selected columns. A projection the view cannot apply falls back to RowAt.
func (w *workspaceView) RowAtProjected(id page.RowID, project []bool) ([]any, error) {
	return w.RowAtProjectedInto(nil, id, project)
}

// RowAtProjectedInto is RowAtProjected decoding into dst when it has capacity, so
// a caller that decodes many rows (an index probe) reuses one buffer instead of
// allocating a slice per row. The returned slice may alias dst; the caller must
// not retain it past the next call. A nil dst allocates.
func (w *workspaceView) RowAtProjectedInto(dst []any, id page.RowID, project []bool) ([]any, error) {
	row, _, err := w.RowAtProjectedIntoBuf(dst, nil, id, project)
	return row, err
}

// RowAtProjectedIntoBuf is RowAtProjectedInto that also reuses overflowBuf
// across committed overflow-row reassemblies.
func (w *workspaceView) RowAtProjectedIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	return workspaceRowAtProjectedInto(
		w.tw, dst, overflowBuf, id, project,
		func(d []any, ob []byte, rid page.RowID, p []bool) ([]any, []byte, error) {
			return RowAtProjectedIntoBuf(w.tw.base, d, ob, rid, p)
		},
		func(d []any, ob []byte, rid page.RowID, p []bool) ([]any, []byte, error) {
			return RowAtProjectedIntoBufBorrowedJSONB(w.tw.base, d, ob, rid, p)
		},
		false,
	)
}

// RowAtProjectedIntoBufBorrowedJSONB implements OverflowJSONBBorrower for the
// workspace view, borrowing overflow JSONB slices only for unpatched committed rows.
func (w *workspaceView) RowAtProjectedIntoBufBorrowedJSONB(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	return workspaceRowAtProjectedInto(
		w.tw, dst, overflowBuf, id, project,
		func(d []any, ob []byte, rid page.RowID, p []bool) ([]any, []byte, error) {
			return RowAtProjectedIntoBuf(w.tw.base, d, ob, rid, p)
		},
		func(d []any, ob []byte, rid page.RowID, p []bool) ([]any, []byte, error) {
			return RowAtProjectedIntoBufBorrowedJSONB(w.tw.base, d, ob, rid, p)
		},
		true,
	)
}

// RowAtProjectedFilteredIntoBuf implements FilteredRowReader for workspaceView,
// forwarding unpatched committed rows to the base reader and decoding patched or
// tentative rows directly with matched=true so the caller evaluates the predicate.
func (w *workspaceView) RowAtProjectedFilteredIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	filter *encoding.RawFilterSpec,
) ([]any, bool, []byte, error) {
	return workspaceRowAtProjectedFilteredInto(
		w.tw, dst, overflowBuf, id, project, filter,
		func(
			d []any, ob []byte, rid page.RowID, p []bool, f *encoding.RawFilterSpec,
		) ([]any, bool, []byte, error) {
			return RowAtProjectedFilteredIntoBuf(w.tw.base, d, ob, rid, p, f)
		},
		func(d []any, ob []byte, rid page.RowID, p []bool) ([]any, []byte, error) {
			return RowAtProjectedIntoBuf(w.tw.base, d, ob, rid, p)
		},
	)
}

type (
	bufRowReader         func(dst []any, overflowBuf []byte, id page.RowID, project []bool) ([]any, []byte, error)
	filteredBufRowReader func(
		dst []any,
		overflowBuf []byte,
		id page.RowID,
		project []bool,
		filter *encoding.RawFilterSpec,
	) ([]any, bool, []byte, error)
)

func workspaceRowAtProjectedFilteredInto(
	tw *tableWorkspace,
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	filter *encoding.RawFilterSpec,
	readFiltered filteredBufRowReader,
	readCopy bufRowReader,
) ([]any, bool, []byte, error) {
	proj := project
	if !projectable(project, tw.base.ColumnMeta()) {
		proj = nil
	}
	if id.Flags() == 0 && !tw.hidden(id) {
		if _, patched := tw.patches[id]; !patched && readFiltered != nil {
			return readFiltered(dst, overflowBuf, id, proj, filter)
		}
	}
	row, nextBuf, err := workspaceRowAtProjectedInto(tw, dst, overflowBuf, id, proj, readCopy, nil, false)
	return row, err == nil, nextBuf, err
}

func workspaceRowAtProjectedInto(
	tw *tableWorkspace,
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	readCopy, readBorrowed bufRowReader,
	borrowOverflowJSONB bool,
) ([]any, []byte, error) {
	proj := project
	if !projectable(project, tw.base.ColumnMeta()) {
		proj = nil
	}
	if id.Flags() != 0 {
		s, ok := tw.tentative[id]
		if !ok || s.dead {
			return nil, overflowBuf, page.ErrSlotDeleted
		}
		if proj == nil {
			return append(dst[:0], s.vals...), overflowBuf, nil
		}
		// Copy first: projectRow nils columns in place and s.vals is handed to
		// Apply verbatim at commit.
		return projectRow(append(dst[:0], s.vals...), proj), overflowBuf, nil
	}
	if tw.hidden(id) {
		return nil, overflowBuf, page.ErrSlotDeleted
	}
	cells, patched := tw.patches[id]
	var row []any
	var nextBuf []byte
	var err error
	if borrowOverflowJSONB && !patched && readBorrowed != nil {
		row, nextBuf, err = readBorrowed(dst, overflowBuf, id, proj)
	} else {
		row, nextBuf, err = readCopy(dst, overflowBuf, id, proj)
	}
	if err != nil {
		return nil, nextBuf, err
	}
	if patched {
		row = applyCellUpdatesInto(dst, tw.base.ColumnMeta(), row, cells)
	}
	return row, nextBuf, nil
}

// RowCount returns the number of rows in the merged state.
func (w *workspaceView) RowCount() int {
	if w.tw.deleteAll {
		return w.tw.liveStaged
	}
	return w.tw.base.RowCount() - len(w.tw.deleted) + w.tw.liveStaged
}

// MaxAutoIncrement returns the highest identity value of the column at colIdx
// across the merged state, so the statement executor assigns the next identity
// value without rescanning the merged rows per insert.
func (w *workspaceView) MaxAutoIncrement(colIdx int) (int64, error) {
	return w.tw.maxAutoIncrement(colIdx)
}

// ResolveIndexedValue resolves the value and leaf metadata an index on colPath
// sees for the given row values, against the committed schema.
func (w *workspaceView) ResolveIndexedValue(
	values []any,
	colPath string,
	cat *catalog.Catalog,
) (any, ColumnMeta, error) {
	return w.tw.base.ResolveIndexedValue(values, colPath, cat)
}

// InsertRows stages the rows and returns their tentative RowIDs. No pages are
// touched and no undo entries are produced: the rows become physical at apply
// time. If staging any row fails, the entire batch is unwound.
func (w *workspaceView) InsertRows(
	rows [][]any,
	_ *catalog.Catalog,
) ([]page.RowID, []page.ID, []RowUndo, error) {
	sp := w.ws.Savepoint()
	ids := make([]page.RowID, 0, len(rows))
	for _, vals := range rows {
		id, err := w.ws.stageInsert(w.tw, vals)
		if err != nil {
			w.ws.RollbackTo(sp)
			return nil, nil, nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil, nil, nil
}

// UpdateRows stages the cell updates. If staging fails, all updates in the
// batch are unwound.
func (w *workspaceView) UpdateRows(cells []CellUpdate, _ *catalog.Catalog) ([]page.ID, []RowUndo, error) {
	sp := w.ws.Savepoint()
	if err := w.ws.stageUpdate(w.tw, cells); err != nil {
		w.ws.RollbackTo(sp)
		return nil, nil, err
	}
	return nil, nil, nil
}

// DeleteRows stages the row removals. If staging fails, all deletions in the
// batch are unwound.
func (w *workspaceView) DeleteRows(rowIDs []page.RowID, _ *catalog.Catalog) ([]page.ID, []RowUndo, error) {
	sp := w.ws.Savepoint()
	if err := w.ws.stageDelete(w.tw, rowIDs); err != nil {
		w.ws.RollbackTo(sp)
		return nil, nil, err
	}
	return nil, nil, nil
}

// DeleteAll stages the removal of every row.
func (w *workspaceView) DeleteAll() ([]page.ID, []RowUndo, error) {
	w.ws.stageDeleteAll(w.tw)
	return nil, nil, nil
}

// UndoRows is a no-op on a workspace view: staging produces no undo entries,
// and rollback discards the workspace instead of reversing page changes.
func (w *workspaceView) UndoRows([]RowUndo) error { return nil }

// PageImage returns a copy of a committed page's bytes. Staging never dirties
// pages, so the durability surface always reads committed state.
func (w *workspaceView) PageImage(id page.ID) ([]byte, error) { return w.tw.base.PageImage(id) }

// SetPageLSN stamps the replay-barrier LSN into a committed page header.
func (w *workspaceView) SetPageLSN(id page.ID, lsn uint64) error {
	return w.tw.base.SetPageLSN(id, lsn)
}

// IndexOverlay is implemented by views whose index state extends the live
// committed trees — the workspace view proposes its staged candidates here,
// and the index scan merges them with the tree's own.
//
// StagedIndexCandidates returns the RowIDs whose CURRENT key for the named
// index falls within the encoded-key bounds (a nil bound is open, incl flags
// set inclusivity), encoded with the same encoder the tree uses. It proposes
// staged inserts under their tentative IDs and committed rows the transaction
// patched under their physical IDs; rows the transaction deleted are never
// proposed. Candidate merging with tree lookups dedupes across physical IDs.
type IndexOverlay interface {
	StagedIndexCandidates(indexName string, low, high []byte, lowIncl, highIncl bool) ([]page.RowID, error)
	// StagedTextCandidates returns the RowIDs of staged inserts and patched
	// committed rows whose CURRENT value in the named column contains needle
	// (already lowercased), for the named full-text index. Rows the transaction
	// deleted are never proposed.
	StagedTextCandidates(indexName, column, needle string) ([]page.RowID, error)
}

// StagedIndexCandidates implements IndexOverlay for the workspace view. It
// serves the candidates from a per-index overlay of the staged inserts and
// patched committed rows (built once per staging change, not per probe), so an
// index join inside a write transaction does not re-encode the whole staged set
// on every outer row.
func (w *workspaceView) StagedIndexCandidates(
	indexName string,
	low, high []byte,
	lowIncl, highIncl bool,
) ([]page.RowID, error) {
	return stagedIndexCandidatesWith(w.tw, indexName, low, high, lowIncl, highIncl, w.tw.currentRow)
}

func stagedIndexCandidatesWith(
	tw *tableWorkspace,
	indexName string,
	low, high []byte,
	lowIncl, highIncl bool,
	rowReader func(page.RowID) ([]any, error),
) ([]page.RowID, error) {
	m, err := tw.overlayForWith(indexName, rowReader)
	if err != nil || m == nil {
		return nil, err
	}
	// Fast path: an exact-key probe (low == high, both inclusive) is a direct
	// lookup. The index join's equality probe is this shape.
	if low != nil && high != nil && bytes.Equal(low, high) && lowIncl && highIncl {
		if ids := m[string(low)]; len(ids) > 0 {
			return append([]page.RowID(nil), ids...), nil
		}
		return nil, nil
	}
	var out []page.RowID
	for k, ids := range m {
		if keyInRange([]byte(k), low, high, lowIncl, highIncl) {
			out = append(out, ids...)
		}
	}
	return out, nil
}

// StagedTextCandidates implements IndexOverlay for the workspace view: it
// proposes staged inserts and patched committed rows whose current value in
// column contains needle, so a full-text scan sees the transaction's own
// writes.
func (w *workspaceView) StagedTextCandidates(indexName, column, needle string) ([]page.RowID, error) {
	return stagedTextCandidatesWith(w.tw, indexName, column, needle, w.tw.currentRow)
}

func stagedTextCandidatesWith(
	tw *tableWorkspace,
	indexName, column, needle string,
	rowReader func(page.RowID) ([]any, error),
) ([]page.RowID, error) {
	var idx IndexMeta
	found := false
	for _, im := range tw.base.Indexes() {
		if im.Name == indexName {
			idx, found = im, true
			break
		}
	}
	if !found || !idx.IsText {
		return nil, nil
	}

	var out []page.RowID
	check := func(id page.RowID, row []any) error {
		val, _, err := tw.base.ResolveIndexedValue(row, column, nil)
		if err != nil {
			return err
		}
		s, ok := val.(string)
		if ok && strings.Contains(strings.ToLower(s), needle) {
			out = append(out, id)
		}
		return nil
	}

	for _, s := range tw.staged {
		if s.dead {
			continue
		}
		if err := check(s.rowID, s.vals); err != nil {
			return nil, err
		}
	}
	for id := range tw.patches {
		if tw.hidden(id) {
			continue
		}
		cur, err := rowReader(id)
		if err != nil {
			return nil, err
		}
		if err := check(id, cur); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// keyInRange reports whether the encoded key falls within the bounds. A nil
// bound is open; the incl flags set inclusivity at the present bound.
func keyInRange(k, low, high []byte, lowIncl, highIncl bool) bool {
	if low != nil {
		c := bytes.Compare(k, low)
		if lowIncl && c < 0 {
			return false
		}
		if !lowIncl && c <= 0 {
			return false
		}
	}
	if high != nil {
		c := bytes.Compare(k, high)
		if highIncl && c > 0 {
			return false
		}
		if !highIncl && c >= 0 {
			return false
		}
	}
	return true
}

// mergedIterator walks the merged committed + staged row state: the base
// iterator's rows (filtered and patched) followed by the live staged inserts
// in stage order.
type mergedIterator struct {
	base      RowIterator
	tw        *tableWorkspace
	meta      []ColumnMeta
	project   []bool
	baseDone  bool
	stagedIdx int
	batch     Batch
}

// Next returns the next merged row, or io.EOF when both sources are drained.
func (it *mergedIterator) Next() (Row, error) {
	if !it.baseDone {
		for {
			r, err := it.base.Next()
			if errors.Is(err, io.EOF) {
				it.baseDone = true
				break
			}
			if err != nil {
				return Row{}, err
			}
			if it.tw.hidden(r.RowID) {
				continue
			}
			if cells, ok := it.tw.patches[r.RowID]; ok {
				r.Values = applyCellUpdates(it.meta, r.Values, cells)
			}
			return r, nil
		}
	}
	for it.stagedIdx < len(it.tw.staged) {
		s := it.tw.staged[it.stagedIdx]
		it.stagedIdx++
		if s.dead {
			continue
		}
		// The copy is deliberate: s.vals is handed to Apply verbatim at commit,
		// so a caller retaining or mutating the returned row would corrupt the
		// staged state. Revisit only with profile evidence.
		return Row{RowID: s.rowID, Values: projectRow(append([]any(nil), s.vals...), it.project)}, nil
	}
	return Row{}, io.EOF
}

// projectRow nils the columns a projection does not select, so a projected
// scan's staged rows match its committed rows. A nil project leaves the row
// unchanged.
func projectRow(row []any, project []bool) []any {
	if project == nil {
		return row
	}
	for i := range row {
		if i < len(project) && !project[i] {
			row[i] = nil
		}
	}
	return row
}

// Close releases the base iterator (and with it the base scan's read lock).
func (it *mergedIterator) Close() error {
	if it.base != nil {
		return it.base.Close()
	}
	return nil
}

// BatchesPage reports that the merged view yields one row per batch: it
// interleaves committed and staged rows and patches committed rows in place, so
// it does not decode into a flat page batch.
func (it *mergedIterator) BatchesPage() bool { return false }

// NextBatch yields one merged row per batch. The merged view interleaves
// committed and staged rows and patches committed rows in place, so it does not
// decode into a flat page batch; it is a BatchRowIterator so a batch consumer
// reads it without an adapter. A batched merged scan is a follow-up.
func (it *mergedIterator) NextBatch() (*Batch, error) {
	r, err := it.Next()
	if err != nil {
		return nil, err
	}
	it.batch.RowIDs = append(it.batch.RowIDs[:0], r.RowID)
	it.batch.Rows = append(it.batch.Rows[:0], r.Values)
	return &it.batch, nil
}
