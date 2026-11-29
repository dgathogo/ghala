package exec

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// TextSearchOperator resolves a cross-column substring search: it matches a row
// when any of the named columns contains the needle, case-insensitively. It
// backs both `text.search "needle"` (every text column) and a collapsed
// `c1 ~ n or c2 ~ n or …` disjunction (the disjunction's columns). When a
// full-text index covers the columns, the operator unions their per-column
// candidate sets and re-verifies each candidate; otherwise it scans. The result
// is identical either way.
type TextSearchOperator struct {
	TableName string
	// IndexName is a full-text index covering Columns, or "" to scan.
	IndexName string
	// Columns are the searched columns: a row matches when any contains the
	// needle.
	Columns []string
	// Needle is the lowercased substring to match.
	Needle string
	// Project, when non-nil, selects the columns downstream operators read.
	Project []bool
	// Sessions, when set, is the query's read-session set; the operator resolves
	// rows through its table's shared read session rather than locking per read.
	Sessions *table.SessionSet
	table    table.View
	bound    table.View

	colIdx      []int
	scanProj    []bool
	iter        table.RowIterator
	tuple       Tuple
	candidates  []page.RowID
	decodeBuf   []any
	overflowBuf []byte
	cursor      int
	// candidatesDecoded is the explain-analyze counter.
	candidatesDecoded int64
}

// NewTextSearchOperator creates a TextSearchOperator for a lowercased needle
// over the named columns. indexName is a full-text index covering them, or ""
// to scan.
func NewTextSearchOperator(
	tableName, indexName string,
	columns []string,
	needle string,
	tbl table.View,
) *TextSearchOperator {
	return &TextSearchOperator{
		TableName: tableName,
		IndexName: indexName,
		Columns:   columns,
		Needle:    needle,
		table:     tbl,
	}
}

func (op *TextSearchOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	if op.iter != nil {
		_ = op.iter.Close()
		op.iter = nil
	}
	op.candidates = op.candidates[:0]
	op.scanProj = nil
	op.cursor = 0
	op.candidatesDecoded = 0
	if op.table == nil {
		return nil
	}
	op.bound = op.session()
	op.colIdx = op.resolveColumns()

	trigrams := table.TextTrigrams(op.Needle)
	if op.IndexName == "" || len(trigrams) == 0 {
		return op.scanFallback(ctx)
	}
	tree := op.table.IndexTree(op.IndexName)
	idx, found := findIndexMeta(op.table, op.IndexName)
	if tree == nil || !found {
		return op.scanFallback(ctx)
	}

	op.scanProj = op.buildScanProj()

	// Union the per-column candidate sets: a row is a candidate when any searched
	// column contains every needle trigram.
	var colScratch, probeScratch []page.RowID
	for _, col := range op.Columns {
		ordinal, ok := indexOrdinal(idx.Columns, col)
		if !ok {
			continue
		}
		colIDs, err := op.columnCandidates(tree, ordinal, trigrams, &colScratch, &probeScratch)
		if err != nil {
			return err
		}
		op.candidates = append(op.candidates, colIDs...)
	}

	// A workspace overlay proposes staged rows the committed tree cannot see.
	if ov, ok := op.bound.(table.IndexOverlay); ok {
		for _, col := range op.Columns {
			staged, err := ov.StagedTextCandidates(op.IndexName, col, op.Needle)
			if err != nil {
				return err
			}
			op.candidates = append(op.candidates, staged...)
		}
	}

	if len(op.candidates) > 1 {
		slices.Sort(op.candidates)
		op.candidates = slices.Compact(op.candidates)
	}
	return nil
}

// columnCandidates returns the sorted distinct RowIDs whose value in the given
// column ordinal contains every needle trigram: the intersection of the
// trigram row sets, scoped to that column by its ordinal prefix.
func (op *TextSearchOperator) columnCandidates(
	tree *index.Tree,
	ordinal int,
	trigrams [][3]byte,
	candidates *[]page.RowID,
	probe *[]page.RowID,
) ([]page.RowID, error) {
	var lo [4]byte
	var hiBuf [4]byte
	lo[0] = byte(ordinal)
	acc := (*candidates)[:0]
	for i, t := range trigrams {
		copy(lo[1:4], t[:])
		hi := prefixUpperBoundInto(hiBuf[:0], lo[:])
		ids, err := tree.LookupRangeInto((*probe)[:0], lo[:], hi, true, false)
		*probe = ids
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			*candidates = acc[:0]
			return nil, nil
		}
		if len(ids) > 1 {
			slices.Sort(ids)
			ids = slices.Compact(ids)
			*probe = ids
		}
		if i == 0 {
			acc = append(acc[:0], ids...)
		} else {
			acc = intersectSortedRowIDs(acc, ids)
		}
		if len(acc) == 0 {
			break
		}
	}
	*candidates = acc
	return acc, nil
}

// intersectSortedRowIDs computes the sorted intersection in place in dst.
func intersectSortedRowIDs(dst, other []page.RowID) []page.RowID {
	out := dst[:0]
	i, j := 0, 0
	for i < len(dst) && j < len(other) {
		switch {
		case dst[i] < other[j]:
			i++
		case other[j] < dst[i]:
			j++
		default:
			out = append(out, dst[i])
			i++
			j++
		}
	}
	return out
}

func (op *TextSearchOperator) buildScanProj() []bool {
	if op.Project == nil {
		return nil
	}
	scanProj := slices.Clone(op.Project)
	for _, ci := range op.colIdx {
		if ci >= 0 && ci < len(scanProj) {
			scanProj[ci] = true
		}
	}
	return scanProj
}

// scanFallback opens a streaming iterator over the table so Next filters rows
// without materializing all matching tuples up front. It restricts decoding to
// op.Project union op.colIdx when op.Project is known.
func (op *TextSearchOperator) scanFallback(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	iter, err := op.bound.ScanProjected(op.buildScanProj())
	if err != nil {
		return err
	}
	op.iter = iter
	return nil
}

// verifyValues reports whether any searched column contains the needle,
// case-insensitively. Only varchar columns decode to a Go string.
func (op *TextSearchOperator) verifyValues(vals []any) bool {
	for _, i := range op.colIdx {
		if i < 0 || i >= len(vals) {
			continue
		}
		if s, ok := vals[i].(string); ok && containsFold(s, op.Needle) {
			return true
		}
	}
	return false
}

// resolveColumns maps the searched column names to their positions in a row.
func (op *TextSearchOperator) resolveColumns() []int {
	schema := op.table.Schema()
	idx := make([]int, 0, len(op.Columns))
	for _, name := range op.Columns {
		for i, s := range schema {
			if strings.EqualFold(s, name) {
				idx = append(idx, i)
				break
			}
		}
	}
	return idx
}

func (op *TextSearchOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.iter != nil {
		for {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			row, rerr := op.iter.Next()
			if errors.Is(rerr, io.EOF) {
				_ = op.iter.Close()
				op.iter = nil
				return nil, io.EOF
			}
			if rerr != nil {
				_ = op.iter.Close()
				op.iter = nil
				return nil, rerr
			}
			if op.verifyValues(row.Values) {
				op.tuple = Tuple{RowID: row.RowID, Values: row.Values}
				return &op.tuple, nil
			}
		}
	}
	for op.cursor < len(op.candidates) {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		id := op.candidates[op.cursor]
		op.cursor++
		row, overBuf, rerr := table.RowAtProjectedIntoBuf(
			op.bound, op.decodeBuf, op.overflowBuf, id, op.scanProj,
		)
		op.overflowBuf = overBuf
		if rerr != nil {
			if errors.Is(rerr, page.ErrSlotDeleted) || errors.Is(rerr, page.ErrInvalidSlotIndex) {
				continue // stale entry; DML maintenance keeps these in sync
			}
			return nil, rerr
		}
		op.decodeBuf = row
		op.candidatesDecoded++
		if op.verifyValues(row) {
			op.tuple = Tuple{RowID: id, Values: row}
			return &op.tuple, nil
		}
	}
	return nil, io.EOF
}

func (op *TextSearchOperator) Close() error {
	var err error
	if op.iter != nil {
		err = op.iter.Close()
		op.iter = nil
	}
	op.candidates = nil
	op.decodeBuf = nil
	op.overflowBuf = nil
	op.scanProj = nil
	op.bound = nil
	return err
}

// session returns the view the operator reads rows through: the session-bound
// view when the query carries a read-session set, else the view itself.
func (op *TextSearchOperator) session() table.View {
	if op.Sessions != nil {
		return op.Sessions.Bind(op.table)
	}
	return op.table
}

func (op *TextSearchOperator) Schema() []string {
	if op.table == nil {
		return nil
	}
	return op.table.Schema()
}

// findIndexMeta returns the metadata of the named index, or false when absent.
func findIndexMeta(view table.View, name string) (table.IndexMeta, bool) {
	for _, idx := range view.Indexes() {
		if strings.EqualFold(idx.Name, name) {
			return idx, true
		}
	}
	return table.IndexMeta{}, false
}

// indexOrdinal returns the position of column within an index's column list.
func indexOrdinal(columns []string, column string) (int, bool) {
	for i, c := range columns {
		if strings.EqualFold(c, column) {
			return i, true
		}
	}
	return 0, false
}
