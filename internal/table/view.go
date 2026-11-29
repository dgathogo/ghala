package table

import (
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// View is the single data path: the interface through which every logical read
// and every logical write of row data flows. Query engines and statement
// executors hold a View, never a concrete *Table, so the compiler enforces the
// path — there is no second way for a query to touch rows.
//
// Locking is internal to the View: mutation methods take the table write lock
// and read methods take the read lock, so callers never acquire table locks
// themselves and cannot interleave steps of a mutation with foreign reads.
//
// Sanctioned exceptions (page-level access outside this seam; each is
// durability or recovery machinery, not data access):
//   - the table, buffer, index, and page packages themselves;
//   - startup recovery, which builds the state this seam reads, via
//     Table.RestoreChain and index.LoadTree;
//   - the checkpointer, which asks tables for page images via Table.PageImage;
//   - the orphan sweep.
//
// Anything else fetching pages or manipulating slots is a defect.
type View interface {
	// Schema returns the table's column names in declaration order.
	Schema() []string
	// ColumnMeta returns per-column type and constraint metadata.
	ColumnMeta() []ColumnMeta
	// Indexes returns the metadata of every index registered on the table.
	Indexes() []IndexMeta
	// IndexTree returns the live tree for the named index, or nil.
	IndexTree(name string) *index.Tree
	// DistinctKeys returns the number of distinct keys in the named index's tree,
	// or ok=false when the index has no live tree. It takes the table's read
	// lock, so a plan-time estimate reads a stable tree rather than racing a
	// concurrent writer's index maintenance (IndexTree is read at execution,
	// under the read gate, and takes no lock of its own).
	DistinctKeys(name string) (int, bool)
	// CountRange returns the number of indexed entries matching [lo, hi]
	// (inclusivity per inclLo/inclHi), or ok=false when the index has no live
	// tree. It takes the table's read lock, matching DistinctKeys.
	CountRange(name string, lo, hi []byte, inclLo, inclHi bool) (int, bool)

	// Scan returns an iterator over the table's rows in physical order.
	Scan() (RowIterator, error)
	// ScanProjected is Scan with projection pushdown: the iterator decodes only
	// the columns selected by project (len == len(ColumnMeta)), leaving every
	// other column nil. A nil project, a length mismatch, or a table whose
	// logical columns do not map one-to-one to physical leaves falls back to a
	// full Scan.
	ScanProjected(project []bool) (RowIterator, error)
	// RowAt decodes the row at the given physical RowID.
	RowAt(id page.RowID) ([]any, error)
	// RowAtProjected decodes the row at the given physical RowID, decoding only
	// the columns selected by project (len == len(ColumnMeta)); unselected
	// columns are nil. A nil project, a length mismatch, or a table with
	// composite columns falls back to RowAt.
	RowAtProjected(id page.RowID, project []bool) ([]any, error)
	// RowAtProjectedInto is RowAtProjected decoding into dst when it has capacity,
	// so a caller that decodes many rows (an index probe) reuses one buffer
	// instead of allocating a slice per row. The returned slice may alias dst;
	// the caller must not retain it past the next call. A nil dst allocates.
	RowAtProjectedInto(dst []any, id page.RowID, project []bool) ([]any, error)
	// RowCount returns the number of live rows.
	RowCount() int
	// ResolveIndexedValue resolves the value and leaf metadata an index on
	// colPath sees for the given row values.
	ResolveIndexedValue(values []any, colPath string, cat *catalog.Catalog) (any, ColumnMeta, error)

	// InsertRows appends evaluated rows, enforcing unique-index constraints,
	// and returns each row's physical RowID, the touched heap pages for WAL
	// framing, and the undo entries that reverse the insert.
	InsertRows(rows [][]any, cat *catalog.Catalog) ([]page.RowID, []page.ID, []RowUndo, error)
	// UpdateRows applies cell updates in place while maintaining index keys,
	// and returns the touched heap pages and the undo entries that restore the
	// prior payloads.
	UpdateRows(cells []CellUpdate, cat *catalog.Catalog) ([]page.ID, []RowUndo, error)
	// DeleteRows removes the rows at the given RowIDs and returns the touched
	// heap pages and the undo entries that restore the prior payloads.
	DeleteRows(rowIDs []page.RowID, cat *catalog.Catalog) ([]page.ID, []RowUndo, error)
	// DeleteAll removes every row and returns the touched heap pages and the
	// undo entries that restore every prior payload.
	DeleteAll() ([]page.ID, []RowUndo, error)
	// UndoRows reverses a batch of row-level changes in reverse order: an
	// inserted row's slot is marked dead, and an updated or deleted row's
	// prior payload is restored in place.
	UndoRows(entries []RowUndo) error

	// PageImage returns a copy of a page's bytes. Durability surface: used for
	// WAL framing and checkpoint images, never for row access.
	PageImage(id page.ID) ([]byte, error)
	// SetPageLSN stamps the replay-barrier LSN into a page header.
	SetPageLSN(id page.ID, lsn uint64) error
}

// PageImageCopier is an optional View extension that copies a page's bytes into
// dst (which must have length >= page.PageSize) without allocating a slice.
type PageImageCopier interface {
	CopyPageImage(id page.ID, dst []byte) error
}

// CopyPageImage copies id's raw page image through v into dst[:page.PageSize]
// when v implements PageImageCopier, returning the slice for WAL framing, or
// falls back to v.PageImage(id).
func CopyPageImage(v View, id page.ID, dst []byte) ([]byte, error) {
	if c, ok := v.(PageImageCopier); ok && len(dst) >= page.PageSize {
		buf := dst[:page.PageSize:page.PageSize]
		if err := c.CopyPageImage(id, buf); err != nil {
			return nil, err
		}
		return buf, nil
	}
	return v.PageImage(id)
}

// OverflowBufferReader is an optional View extension that lets repeated point
// lookups reuse both the row-value slice and the overflow-reassembly buffer.
type OverflowBufferReader interface {
	RowAtProjectedIntoBuf(dst []any, overflowBuf []byte, id page.RowID, project []bool) ([]any, []byte, error)
}

// RawFilterableView is an optional View extension that evaluates a simple
// raw-byte predicate during heap scans before decoding unselected rows.
type RawFilterableView interface {
	ScanProjectedFiltered(project []bool, filter *encoding.RawFilterSpec) (RowIterator, error)
}

// RowExistenceChecker is an optional View extension that verifies a physical
// RowID still points to a live slot without decoding row values.
type RowExistenceChecker interface {
	RowExists(id page.RowID) error
}

func rowExists(v View, id page.RowID) error {
	if c, ok := v.(RowExistenceChecker); ok {
		return c.RowExists(id)
	}
	_, err := v.RowAt(id)
	return err
}

// RowAtProjectedIntoBuf decodes the row at id through v, reusing dst and
// overflowBuf when v implements OverflowBufferReader and otherwise falling back
// to v.RowAtProjectedInto while preserving overflowBuf.
func RowAtProjectedIntoBuf(
	v View,
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	if r, ok := v.(OverflowBufferReader); ok {
		return r.RowAtProjectedIntoBuf(dst, overflowBuf, id, project)
	}
	row, err := v.RowAtProjectedInto(dst, id, project)
	return row, overflowBuf, err
}

// OverflowJSONBBorrower is an optional View extension for streaming consumers
// that materialize TypeJSONB slices before advancing to the next row. Borrowed
// slices alias the caller's overflow reassembly buffer only for overflow rows;
// inline rows are always copied.
type OverflowJSONBBorrower interface {
	RowAtProjectedIntoBufBorrowedJSONB(
		dst []any,
		overflowBuf []byte,
		id page.RowID,
		project []bool,
	) ([]any, []byte, error)
}

// RowAtProjectedIntoBufBorrowedJSONB decodes the row at id through v,
// borrowing TypeJSONB slices from overflowBuf for overflow payloads when
// supported and falling back to RowAtProjectedIntoBuf otherwise.
func RowAtProjectedIntoBufBorrowedJSONB(
	v View,
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	if r, ok := v.(OverflowJSONBBorrower); ok {
		return r.RowAtProjectedIntoBufBorrowedJSONB(dst, overflowBuf, id, project)
	}
	return RowAtProjectedIntoBuf(v, dst, overflowBuf, id, project)
}

// FilteredRowReader is an optional View extension that evaluates a raw encoded
// filter on the physical row payload before decoding columns. When the filter
// definitively rejects the row, matched is false and dst is left unchanged.
type FilteredRowReader interface {
	RowAtProjectedFilteredIntoBuf(
		dst []any,
		overflowBuf []byte,
		id page.RowID,
		project []bool,
		filter *encoding.RawFilterSpec,
	) ([]any, bool, []byte, error)
}

// RowAtProjectedFilteredIntoBuf decodes the row at id through v when filter does
// not reject it on encoded bytes, falling back to full decode + matched=true
// for views without FilteredRowReader or non-decisive cases.
func RowAtProjectedFilteredIntoBuf(
	v View,
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	filter *encoding.RawFilterSpec,
) ([]any, bool, []byte, error) {
	if filter != nil {
		if r, ok := v.(FilteredRowReader); ok {
			return r.RowAtProjectedFilteredIntoBuf(dst, overflowBuf, id, project, filter)
		}
	}
	row, nextBuf, err := RowAtProjectedIntoBuf(v, dst, overflowBuf, id, project)
	return row, err == nil, nextBuf, err
}
