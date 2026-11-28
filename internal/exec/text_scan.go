package exec

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// TextScanOperator resolves a `col ~ "needle"` predicate through a full-text
// (trigram) index: it intersects the row sets of the needle's trigrams, then
// re-verifies each candidate with a case-insensitive substring test. A needle
// shorter than 3 bytes, a missing tree, or a missing index falls back to a full
// scan with the same predicate, so the result is identical either way.
type TextScanOperator struct {
	TableName string
	IndexName string
	Ref       *prql.ColumnRef
	// ColOrdinal is the position of Ref's column within the index's column
	// list; it scopes the trigram lookup to that column.
	ColOrdinal int
	// Needle is the lowercased substring to match.
	Needle string
	// Sessions, when set, is the query's read-session set; the scan resolves rows
	// through its table's shared read session rather than locking per read.
	Sessions *table.SessionSet
	table    table.View
	bound    table.View

	matching []*Tuple
	cursor   int
	// candidatesDecoded is the explain-analyze counter.
	candidatesDecoded int64
}

// NewTextScanOperator creates a TextScanOperator for a resolved column
// reference, its ordinal within the index, and a lowercased needle.
func NewTextScanOperator(
	tableName, indexName string,
	ref *prql.ColumnRef,
	needle string,
	colOrdinal int,
	tbl table.View,
) *TextScanOperator {
	return &TextScanOperator{
		TableName:  tableName,
		IndexName:  indexName,
		Ref:        ref,
		ColOrdinal: colOrdinal,
		Needle:     needle,
		table:      tbl,
	}
}

func (op *TextScanOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.matching = nil
	op.cursor = 0
	op.candidatesDecoded = 0
	if op.table == nil {
		return nil
	}
	op.bound = op.session()

	tree := op.table.IndexTree(op.IndexName)
	trigrams := table.TextTrigrams(op.Needle)
	if tree == nil || len(trigrams) == 0 {
		return op.scanFallback(ctx)
	}

	// Scope every trigram probe to this column's ordinal, so a query on one
	// column never matches another indexed column's trigrams.
	prefix := []byte{byte(op.ColOrdinal)}
	candidates := make(map[page.RowID]struct{})
	for i, t := range trigrams {
		lo := make([]byte, 0, len(prefix)+len(t))
		lo = append(lo, prefix...)
		lo = append(lo, t[:]...)
		hi := prefixUpperBound(lo)
		ids, err := tree.LookupRange(lo, hi, true, false)
		if err != nil {
			return err
		}
		set := make(map[page.RowID]struct{}, len(ids))
		for _, id := range ids {
			set[id] = struct{}{}
		}
		if i == 0 {
			candidates = set
		} else {
			candidates = intersectRowIDs(candidates, set)
		}
		if len(candidates) == 0 {
			break
		}
	}

	// A workspace overlay proposes staged rows the committed tree cannot see.
	if ov, ok := op.bound.(table.IndexOverlay); ok {
		staged, err := ov.StagedTextCandidates(op.IndexName, op.Ref.Name, op.Needle)
		if err != nil {
			return err
		}
		for _, id := range staged {
			candidates[id] = struct{}{}
		}
	}

	ordered := make([]page.RowID, 0, len(candidates))
	for id := range candidates {
		ordered = append(ordered, id)
	}
	slices.Sort(ordered)

	for _, id := range ordered {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		op.candidatesDecoded++
		row, rerr := op.bound.RowAt(id)
		if rerr != nil {
			if errors.Is(rerr, page.ErrSlotDeleted) || errors.Is(rerr, page.ErrInvalidSlotIndex) {
				continue // stale entry; DML maintenance keeps these in sync
			}
			return rerr
		}
		tup := &Tuple{RowID: id, Values: row}
		if op.verify(tup) {
			op.matching = append(op.matching, tup)
		}
	}
	return nil
}

// scanFallback walks the whole table, applying the same substring test. It is
// the correctness path for a needle the trigram index cannot serve.
func (op *TextScanOperator) scanFallback(ctx context.Context) error {
	iter, err := op.bound.Scan()
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
		tup := &Tuple{RowID: row.RowID, Values: row.Values}
		if op.verify(tup) {
			op.matching = append(op.matching, tup.Clone())
		}
	}
	return nil
}

// verify reports whether the tuple's indexed value contains the needle,
// case-insensitively. It is the single re-verification both the index and scan
// paths share, so both return identical results.
func (op *TextScanOperator) verify(tup *Tuple) bool {
	val, err := resolveColumnRef(op.Ref, tup)
	if err != nil {
		return false
	}
	s, ok := val.(string)
	return ok && strings.Contains(strings.ToLower(s), op.Needle)
}

// intersectRowIDs returns the RowIDs present in both sets.
func intersectRowIDs(a, b map[page.RowID]struct{}) map[page.RowID]struct{} {
	if len(a) > len(b) {
		a, b = b, a
	}
	out := make(map[page.RowID]struct{}, len(a))
	for id := range a {
		if _, ok := b[id]; ok {
			out[id] = struct{}{}
		}
	}
	return out
}

func (op *TextScanOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.cursor >= len(op.matching) {
		return nil, io.EOF
	}
	t := op.matching[op.cursor]
	op.cursor++
	return t, nil
}

func (op *TextScanOperator) Close() error {
	op.matching = nil
	op.bound = nil
	return nil
}

// session returns the view the operator reads rows through: the session-bound
// view when the query carries a read-session set, else the view itself.
func (op *TextScanOperator) session() table.View {
	if op.Sessions != nil {
		return op.Sessions.Bind(op.table)
	}
	return op.table
}

func (op *TextScanOperator) Schema() []string {
	if op.table == nil {
		return nil
	}
	return op.table.Schema()
}

// FindTextIndex returns the metadata of a full-text index that indexes the
// named column, together with the column's ordinal within that index. A
// multi-column text index matches any of its columns.
func FindTextIndex(view table.View, column string) (table.IndexMeta, int, bool) {
	if view == nil {
		return table.IndexMeta{}, 0, false
	}
	for _, idx := range view.Indexes() {
		if !idx.IsText {
			continue
		}
		for ordinal, col := range idx.Columns {
			if strings.EqualFold(col, column) {
				return idx, ordinal, true
			}
		}
	}
	return table.IndexMeta{}, 0, false
}
