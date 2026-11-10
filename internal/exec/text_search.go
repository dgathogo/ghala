package exec

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

// TextSearchOperator resolves a `text.search "needle"` predicate: it matches a
// row when any text column contains the needle, case-insensitively (substring).
// When a full-text index covers every text column of the relation, the operator
// unions the per-column candidate sets and re-verifies each candidate; otherwise
// it scans. The result is identical either way.
type TextSearchOperator struct {
	TableName string
	// IndexName is the covering full-text index, or "" to scan.
	IndexName string
	// Needle is the lowercased substring to match.
	Needle string
	table  table.View

	matching []*Tuple
	cursor   int
}

// NewTextSearchOperator creates a TextSearchOperator for a lowercased needle.
// indexName is the covering full-text index, or "" to scan.
func NewTextSearchOperator(
	tableName, indexName, needle string,
	tbl table.View,
) *TextSearchOperator {
	return &TextSearchOperator{
		TableName: tableName,
		IndexName: indexName,
		Needle:    needle,
		table:     tbl,
	}
}

func (op *TextSearchOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.matching = nil
	op.cursor = 0
	if op.table == nil {
		return nil
	}

	trigrams := table.TextTrigrams(op.Needle)
	if op.IndexName == "" || len(trigrams) == 0 {
		return op.scanFallback(ctx)
	}
	tree := op.table.IndexTree(op.IndexName)
	idx, found := findIndexMeta(op.table, op.IndexName)
	if tree == nil || !found {
		return op.scanFallback(ctx)
	}

	// Union the per-column candidate sets: a row is a candidate when any indexed
	// column contains every needle trigram.
	candidates := make(map[page.RowID]struct{})
	for ordinal := range idx.Columns {
		colSet, err := op.columnCandidates(tree, ordinal, trigrams)
		if err != nil {
			return err
		}
		for id := range colSet {
			candidates[id] = struct{}{}
		}
	}

	// A workspace overlay proposes staged rows the committed tree cannot see.
	if ov, ok := op.table.(table.IndexOverlay); ok {
		for _, col := range idx.Columns {
			staged, err := ov.StagedTextCandidates(op.IndexName, col, op.Needle)
			if err != nil {
				return err
			}
			for _, id := range staged {
				candidates[id] = struct{}{}
			}
		}
	}

	for id := range candidates {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		row, rerr := op.table.RowAt(id)
		if rerr != nil {
			continue // stale entry; DML maintenance keeps these in sync
		}
		tup := &Tuple{RowID: id, Values: row}
		if op.verify(tup) {
			op.matching = append(op.matching, tup)
		}
	}
	return nil
}

// columnCandidates returns the RowIDs whose value in the given column ordinal
// contains every needle trigram: the intersection of the trigram row sets,
// scoped to that column by its ordinal prefix.
func (op *TextSearchOperator) columnCandidates(
	tree *index.Tree,
	ordinal int,
	trigrams [][3]byte,
) (map[page.RowID]struct{}, error) {
	prefix := []byte{byte(ordinal)}
	var candidates map[page.RowID]struct{}
	for i, t := range trigrams {
		lo := make([]byte, 0, len(prefix)+len(t))
		lo = append(lo, prefix...)
		lo = append(lo, t[:]...)
		hi := prefixUpperBound(lo)
		ids, err := tree.LookupRange(lo, hi, true, false)
		if err != nil {
			return nil, err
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
	return candidates, nil
}

// scanFallback walks the whole table, applying the same substring test. It is
// the correctness path when no covering index can serve the needle.
func (op *TextSearchOperator) scanFallback(ctx context.Context) error {
	iter, err := op.table.Scan()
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
			op.matching = append(op.matching, tup)
		}
	}
	return nil
}

// verify reports whether any text column of the tuple contains the needle,
// case-insensitively. Only varchar columns decode to a Go string, so a
// string-valued cell identifies a text column.
func (op *TextSearchOperator) verify(tup *Tuple) bool {
	for _, v := range tup.Values {
		if s, ok := v.(string); ok && strings.Contains(strings.ToLower(s), op.Needle) {
			return true
		}
	}
	return false
}

func (op *TextSearchOperator) Next(ctx context.Context) (*Tuple, error) {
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

func (op *TextSearchOperator) Close() error {
	op.matching = nil
	return nil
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
