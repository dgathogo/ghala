package table

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrIntegrityViolation indicates a physical table heap, overflow chain, or
// index tree disagrees with logical table invariants.
var ErrIntegrityViolation = errors.New("zenithdb: table integrity violation")

// VerifyOverflowChains validates the table's heap page chain, page CRCs,
// slot integrity, and every reachable v4 overflow chain. It returns the set of
// all overflow page IDs reachable from live slots.
func (t *Table) VerifyOverflowChains() (map[page.ID]struct{}, error) {
	t.ReadLock()
	defer t.ReadUnlock()

	reachable := make(map[page.ID]struct{})
	if t.virtual {
		return reachable, nil
	}
	if len(t.heapPageIDs) == 0 {
		return reachable, nil
	}
	if t.pool == nil {
		return nil, fmt.Errorf("%w: %w", ErrIntegrityViolation, ErrNoPool)
	}

	seenHeap := make(map[page.ID]struct{}, len(t.heapPageIDs))
	for hi, hid := range t.heapPageIDs {
		if _, dup := seenHeap[hid]; dup {
			return nil, fmt.Errorf("%w: duplicate heap page %d", ErrIntegrityViolation, hid)
		}
		seenHeap[hid] = struct{}{}

		f, err := t.pool.FetchPage(hid)
		if err != nil {
			return nil, fmt.Errorf("%w: fetch heap page %d: %w", ErrIntegrityViolation, hid, err)
		}
		err = t.verifyHeapPage(hid, hi, f.Data(), f.IsDirty(), reachable)
		_ = t.pool.UnpinPage(hid, false)
		if err != nil {
			return nil, err
		}
	}
	return reachable, nil
}

func (t *Table) verifyHeapPage(
	hid page.ID,
	heapIdx int,
	data []byte,
	isDirty bool,
	reachable map[page.ID]struct{},
) error {
	sp, err := page.WrapSlottedPageValue(data)
	if err != nil {
		return fmt.Errorf("%w: heap page %d layout: %w", ErrIntegrityViolation, hid, err)
	}
	if sp.PageType() != page.PageTypeHeap {
		return fmt.Errorf("%w: heap page %d has type %d", ErrIntegrityViolation, hid, sp.PageType())
	}
	if !isDirty {
		if err := sp.VerifyChecksum(); err != nil {
			return fmt.Errorf("%w: heap page %d checksum: %w", ErrIntegrityViolation, hid, err)
		}
	}

	wantNext := page.ID(0)
	if heapIdx+1 < len(t.heapPageIDs) {
		wantNext = t.heapPageIDs[heapIdx+1]
	}
	if sp.NextPageID() != wantNext {
		return fmt.Errorf(
			"%w: heap page %d NextPageID = %d, want %d",
			ErrIntegrityViolation,
			hid,
			sp.NextPageID(),
			wantNext,
		)
	}

	slots := sp.SlotCount()
	for slot := range slots {
		payload, gerr := sp.Get(slot)
		if errors.Is(gerr, page.ErrSlotDeleted) {
			continue
		}
		if gerr != nil {
			return fmt.Errorf("%w: heap page %d slot %d: %w", ErrIntegrityViolation, hid, slot, gerr)
		}
		if len(payload) > 0 && payload[0] == rowFormatV4Tag {
			if err := t.verifySingleOverflowChain(hid, slot, payload, reachable); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Table) verifySingleOverflowChain(
	hid page.ID,
	slot uint16,
	payload []byte,
	reachable map[page.ID]struct{},
) error {
	if len(payload) < overflowHeaderSize {
		return fmt.Errorf("%w: heap (%d,%d) short v4 header %d", ErrIntegrityViolation, hid, slot, len(payload))
	}
	total := int(binary.LittleEndian.Uint32(payload[1:5]))
	cur := page.ID(binary.LittleEndian.Uint32(payload[5:9]))
	if cur == 0 || total <= 0 {
		return fmt.Errorf("%w: heap (%d,%d) invalid v4 overflow header (total=%d first=%d)",
			ErrIntegrityViolation, hid, slot, total, cur)
	}

	var accumulated int
	for cur != 0 {
		if _, dup := reachable[cur]; dup {
			return fmt.Errorf(
				"%w: overflow page %d referenced more than once (cycle or shared)",
				ErrIntegrityViolation,
				cur,
			)
		}
		reachable[cur] = struct{}{}

		of, err := t.pool.FetchPage(cur)
		if err != nil {
			return fmt.Errorf("%w: fetch overflow page %d: %w", ErrIntegrityViolation, cur, err)
		}
		chunkLen, next, err := inspectOverflowPage(cur, of.Data(), of.IsDirty())
		_ = t.pool.UnpinPage(cur, false)
		if err != nil {
			return err
		}
		accumulated += chunkLen
		if accumulated > total {
			return fmt.Errorf("%w: heap (%d,%d) overflow bytes %d > expected %d",
				ErrIntegrityViolation, hid, slot, accumulated, total)
		}
		cur = next
	}

	if accumulated != total {
		return fmt.Errorf("%w: heap (%d,%d) overflow bytes %d != expected %d",
			ErrIntegrityViolation, hid, slot, accumulated, total)
	}
	return nil
}

func inspectOverflowPage(pid page.ID, data []byte, isDirty bool) (int, page.ID, error) {
	sp, err := page.WrapSlottedPageValue(data)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: overflow page %d layout: %w", ErrIntegrityViolation, pid, err)
	}
	if sp.PageType() != page.PageTypeOverflow {
		return 0, 0, fmt.Errorf("%w: overflow page %d has type %d", ErrIntegrityViolation, pid, sp.PageType())
	}
	if !isDirty {
		if err := sp.VerifyChecksum(); err != nil {
			return 0, 0, fmt.Errorf("%w: overflow page %d checksum: %w", ErrIntegrityViolation, pid, err)
		}
	}
	chunk, err := sp.Get(0)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: overflow page %d slot 0: %w", ErrIntegrityViolation, pid, err)
	}
	return len(chunk), sp.NextPageID(), nil
}

type indexEntryPair struct {
	key   string
	rowID page.RowID
}

// VerifyIndexes validates every registered index tree's internal B+Tree
// invariants and verifies an exact 1:1 bijection between live heap rows and
// index entries (covering unique constraints, composite NULL sentinels,
// empty-string keys, FTS trigram keys, and primary-key uniqueness).
func (t *Table) VerifyIndexes(cat *catalog.Catalog) error {
	t.ReadLock()
	defer t.ReadUnlock()

	if t.virtual {
		return nil
	}

	rows, err := t.collectLockedRows()
	if err != nil {
		return fmt.Errorf("%w: scan rows: %w", ErrIntegrityViolation, err)
	}

	if err := verifyPrimaryKeyUniqueness(t.columnMeta, rows); err != nil {
		return err
	}

	for _, idx := range t.indexes {
		tree := t.indexTrees[idx.Name]
		if tree == nil {
			continue
		}
		if err := tree.Verify(); err != nil {
			return fmt.Errorf("%w: index %q tree: %w", ErrIntegrityViolation, idx.Name, err)
		}
		if err := t.verifySingleIndexBijection(cat, idx, tree, rows); err != nil {
			return err
		}
	}
	return nil
}

func (t *Table) collectLockedRows() ([]Row, error) {
	iter, err := t.scanLocked()
	if err != nil {
		return nil, err
	}
	defer func() { _ = iter.Close() }()

	var rows []Row
	for {
		r, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
		rows = append(rows, r.Clone())
	}
	return rows, nil
}

func verifyPrimaryKeyUniqueness(metas []ColumnMeta, rows []Row) error {
	pkCols := primaryKeyCols(metas)
	if len(pkCols) == 0 {
		return nil
	}
	seen := make(map[string]page.RowID, len(rows))
	for _, r := range rows {
		for _, ci := range pkCols {
			if valueAt(r.Values, ci) == nil {
				return fmt.Errorf("%w: row %v has NULL primary key column %d", ErrIntegrityViolation, r.RowID, ci)
			}
		}
		k := PrimaryKeyKey(r.Values, pkCols)
		if prev, dup := seen[k]; dup {
			return fmt.Errorf("%w: duplicate primary key between rows %v and %v", ErrIntegrityViolation, prev, r.RowID)
		}
		seen[k] = r.RowID
	}
	return nil
}

func (t *Table) verifySingleIndexBijection(
	cat *catalog.Catalog,
	idx IndexMeta,
	tree interface {
		VisitEntries(func(key []byte, rowID page.RowID) error) error
	},
	rows []Row,
) error {
	expected := make(map[indexEntryPair]int, len(rows))
	var uniqueKeys map[string]page.RowID
	if idx.IsUnique && !idx.IsText {
		uniqueKeys = make(map[string]page.RowID, len(rows))
	}

	var keyBuf []byte
	for _, r := range rows {
		if idx.IsText {
			if err := VisitTextIndexKeysForRow(t, idx, r.Values, r.RowID, func(k []byte) error {
				expected[indexEntryPair{key: string(k), rowID: r.RowID}]++
				return nil
			}); err != nil {
				return fmt.Errorf("%w: build expected FTS keys for %q: %w", ErrIntegrityViolation, idx.Name, err)
			}
			continue
		}

		encoded, ok, err := IndexKeyForRowInto(keyBuf[:0], t, cat, idx, r.Values)
		if err != nil {
			return fmt.Errorf("%w: encode key for %q: %w", ErrIntegrityViolation, idx.Name, err)
		}
		keyBuf = encoded
		if (!ok && len(idx.Columns) == 1) || encoded == nil {
			// Single-column NULL produces no index entry.
			continue
		}
		kStr := string(encoded)
		if uniqueKeys != nil && ok {
			if prev, dup := uniqueKeys[kStr]; dup {
				return fmt.Errorf("%w: duplicate unique key in %q between %v and %v",
					ErrIntegrityViolation, idx.Name, prev, r.RowID)
			}
			uniqueKeys[kStr] = r.RowID
		}
		expected[indexEntryPair{key: kStr, rowID: r.RowID}]++
	}

	var extraCount int
	if err := tree.VisitEntries(func(key []byte, rid page.RowID) error {
		ep := indexEntryPair{key: string(key), rowID: rid}
		n, ok := expected[ep]
		if !ok || n <= 0 {
			extraCount++
			return fmt.Errorf("%w: index %q has extra/orphaned entry for row %v", ErrIntegrityViolation, idx.Name, rid)
		}
		if n == 1 {
			delete(expected, ep)
		} else {
			expected[ep] = n - 1
		}
		return nil
	}); err != nil {
		return err
	}

	if extraCount == 0 && len(expected) > 0 {
		for ep := range expected {
			return fmt.Errorf("%w: index %q is missing entry for row %v", ErrIntegrityViolation, idx.Name, ep.rowID)
		}
	}
	return nil
}
