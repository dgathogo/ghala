package table

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
)

// rebuildDerivedState recomputes the derived indexes and the identity counter
// from the restored staged inserts and patched committed rows. It is called
// after a rollback; updates and deletes refresh only the state they touched.
func (tw *tableWorkspace) rebuildDerivedState() error {
	tw.stagedOverlay = nil
	if err := tw.rebuildUniqueKeys(); err != nil {
		return err
	}
	if err := tw.rebuildAutoIncrement(); err != nil {
		return err
	}
	if tw.hasPKKeys() || tw.hasPKCommitted() {
		return tw.rebuildPKKeys()
	}
	return nil
}

// rebuildAutoIncrement recomputes the identity counter from the committed
// maximum and the current staged inserts and patched rows, so a rolled-back
// insert or update does not leave the counter advanced.
func (tw *tableWorkspace) rebuildAutoIncrement() error {
	tw.autoIncMax = nil
	tw.autoIncSeeded = nil
	for _, colIdx := range tw.ensureAutoIncCols() {
		if _, err := tw.maxAutoIncrement(colIdx); err != nil {
			return err
		}
	}
	for _, s := range tw.staged {
		if s.dead {
			continue
		}
		tw.noteAutoIncrement(s.vals)
	}
	for id := range tw.patches {
		if tw.hidden(id) {
			continue
		}
		cur, err := tw.currentRow(id)
		if err != nil {
			return err
		}
		tw.noteAutoIncrement(cur)
	}
	return nil
}

// hidden reports whether a committed RowID is invisible in the merged state.
func (tw *tableWorkspace) hidden(id page.RowID) bool {
	if tw.deleteAll {
		return true
	}
	_, del := tw.deleted[id]
	return del
}

// currentRow returns a committed row's merged values: the committed payload
// with this transaction's patches applied.
func (tw *tableWorkspace) currentRow(id page.RowID) ([]any, error) {
	row, err := tw.base.RowAt(id)
	if err != nil {
		return nil, err
	}
	if cells, ok := tw.patches[id]; ok {
		row = applyCellUpdates(tw.base.ColumnMeta(), row, cells)
	}
	return row, nil
}

// keyFor encodes the index key an index sees for the given merged row values.
// ok is false for NULL values, which indexes exclude by contract.
func (tw *tableWorkspace) keyFor(idx IndexMeta, row []any) ([]byte, bool, error) {
	return IndexKeyForRow(tw.base, tw.cat, idx, row)
}

func (tw *tableWorkspace) keyForInto(dst []byte, idx IndexMeta, row []any) ([]byte, bool, error) {
	return IndexKeyForRowInto(dst, tw.base, tw.cat, idx, row)
}

// invalidateOverlay drops the cached staged index overlay. Every operation that
// changes staged rows, patches, or deletions must call it.
func (tw *tableWorkspace) invalidateOverlay() {
	tw.stagedOverlay = nil
}

// overlayForWith returns the cached key→rowIDs overlay for the named value
// index, building it from the live staged inserts and patched committed rows
// (read through rowReader) on first use. A nil map means the table has no such
// index. The returned map is shared and must not be mutated by the caller.
func (tw *tableWorkspace) overlayForWith(
	indexName string,
	rowReader func(page.RowID) ([]any, error),
) (map[string][]page.RowID, error) {
	if len(tw.staged) == 0 && len(tw.patches) == 0 {
		return nil, nil
	}
	if m, ok := tw.stagedOverlay[indexName]; ok {
		return m, nil
	}
	var idx IndexMeta
	found := false
	for _, im := range tw.base.Indexes() {
		if im.Name == indexName {
			idx, found = im, true
			break
		}
	}
	if !found {
		return nil, nil
	}
	n := tw.liveStaged + len(tw.patches)
	m := make(map[string][]page.RowID, n)
	slab := make([]page.RowID, n)
	slabUsed := 0
	var stackKey [64]byte
	keyBuf := stackKey[:0]
	add := func(id page.RowID, row []any) error {
		k, ok, err := tw.keyForInto(keyBuf[:0], idx, row)
		if err != nil {
			return err
		}
		keyBuf = k
		if len(idx.Columns) == 1 && !ok {
			return nil
		}
		if cur, exists := m[string(k)]; exists {
			m[string(k)] = append(cur, id)
			return nil
		}
		if slabUsed < len(slab) {
			slab[slabUsed] = id
			m[string(k)] = slab[slabUsed : slabUsed+1 : slabUsed+1]
			slabUsed++
			return nil
		}
		m[string(k)] = []page.RowID{id}
		return nil
	}
	for _, s := range tw.staged {
		if s.dead {
			continue
		}
		if err := add(s.rowID, s.vals); err != nil {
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
		if err := add(id, cur); err != nil {
			return nil, err
		}
	}
	if tw.stagedOverlay == nil {
		tw.stagedOverlay = make(map[string]map[string][]page.RowID)
	}
	tw.stagedOverlay[indexName] = m
	return m, nil
}

// uniqueViolation reports whether any live row in the merged state already
// holds the given encoded key for a unique index. self is excluded (a row may
// keep its own key). Three sources are checked: staged inserts, committed
// rows this transaction patched (their committed tree key is stale), and the
// committed tree itself (filtered by hidden rows and re-keyed patches).
func (tw *tableWorkspace) uniqueViolation(idx IndexMeta, key []byte, self page.RowID) (bool, error) {
	if tw.uniqueKeys != nil {
		if keys, ok := tw.uniqueKeys[idx.Name]; ok {
			if existingID, found := keys[string(key)]; found && existingID != self {
				return true, nil
			}
		}
	} else {
		for _, s := range tw.staged {
			if s.dead || s.rowID == self {
				continue
			}
			k, ok, err := tw.keyFor(idx, s.vals)
			if err != nil {
				return false, err
			}
			if ok && bytes.Equal(k, key) {
				return true, nil
			}
		}
		for id := range tw.patches {
			if id == self || tw.hidden(id) {
				continue
			}
			cur, err := tw.currentRow(id)
			if err != nil {
				return false, err
			}
			k, ok, err := tw.keyFor(idx, cur)
			if err != nil {
				return false, err
			}
			if ok && bytes.Equal(k, key) {
				return true, nil
			}
		}
	}
	tree := tw.base.IndexTree(idx.Name)
	if tree == nil {
		return false, nil
	}
	ids, err := tree.LookupAll(key)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if id == self || tw.hidden(id) {
			continue
		}
		if cells, patched := tw.patches[id]; patched && tw.patchTouchesIndex(idx, cells) {
			continue
		}
		return true, nil
	}
	return false, nil
}

func (tw *tableWorkspace) patchTouchesIndex(idx IndexMeta, cells []CellUpdate) bool {
	return cellsTouchIndex(tw.base.Schema(), idx, cells)
}

func (tw *tableWorkspace) updateTouchedFlags(
	groups []rowCellGroup,
	pkCols, autoIncCols []int,
) (pkTouched, uniqueTouched, autoIncTouched bool) {
	var uniqueIndexes []IndexMeta
	for _, idx := range tw.base.Indexes() {
		if idx.IsUnique {
			uniqueIndexes = append(uniqueIndexes, idx)
		}
	}
	schema := tw.base.Schema()
	for _, group := range groups {
		for _, cu := range group.cells {
			if !pkTouched && slices.Contains(pkCols, cu.ColIdx) {
				pkTouched = true
			}
			if !autoIncTouched && slices.Contains(autoIncCols, cu.ColIdx) {
				autoIncTouched = true
			}
		}
		if !uniqueTouched {
			for _, idx := range uniqueIndexes {
				if cellsTouchIndex(schema, idx, group.cells) {
					uniqueTouched = true
					break
				}
			}
		}
		if pkTouched && uniqueTouched && autoIncTouched {
			break
		}
	}
	return pkTouched, uniqueTouched, autoIncTouched
}

// checkUnique rejects a merged row state that would collide in a unique
// index. self is the row's own identity (zero for a fresh insert).
func (tw *tableWorkspace) checkUnique(row []any, self page.RowID) error {
	if !tw.hasUniqueIndexes() {
		return nil
	}
	for _, idx := range tw.base.Indexes() {
		if !idx.IsUnique {
			continue
		}
		key, ok, err := tw.keyFor(idx, row)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		violated, err := tw.uniqueViolation(idx, key, self)
		if err != nil {
			return err
		}
		if violated {
			return fmt.Errorf(
				"%w: duplicate value for unique index %q",
				ErrConstraintViolation,
				idx.Name,
			)
		}
	}
	return nil
}

// stageInsert stages one row and returns its tentative identity.
func (ws *Workspace) stageInsert(tw *tableWorkspace, vals []any) (page.RowID, error) {
	tw.invalidateOverlay()
	if ws.stagedRows >= ws.limit {
		return 0, ErrWorkspaceFull
	}
	if err := tw.checkUnique(vals, 0); err != nil {
		return 0, err
	}
	id := ws.nextTentativeID()
	s := &stagedInsert{rowID: id, vals: append([]any(nil), vals...)}
	tw.staged = append(tw.staged, s)
	if tw.tentative == nil {
		tw.tentative = make(map[page.RowID]*stagedInsert)
	}
	tw.tentative[id] = s
	tw.liveStaged++
	ws.stagedRows++
	ws.undo = append(ws.undo, undoRecord{kind: undoInsert, tw: tw, id: id})

	if tw.hasUniqueIndexes() {
		tw.ensureUniqueKeys()
		for _, idx := range tw.base.Indexes() {
			if !idx.IsUnique {
				continue
			}
			k, ok, err := tw.keyFor(idx, vals)
			if err == nil && ok {
				if tw.uniqueKeys[idx.Name] == nil {
					tw.uniqueKeys[idx.Name] = make(map[string]page.RowID)
				}
				tw.uniqueKeys[idx.Name][string(k)] = id
			}
		}
	}
	if tw.hasPKKeys() {
		tw.recordStagedPK(vals, id)
	}
	tw.noteAutoIncrement(vals)
	return id, nil
}

// nextTentativeID allocates a RowID from the flagged tentative space. The
// counter occupies the upper 48 bits, so identities are unique for the life
// of the workspace and never collide with physical RowIDs, whose flags are
// always zero.
func (ws *Workspace) nextTentativeID() page.RowID {
	ws.nextTentative++
	return page.RowID(ws.nextTentative<<16 | uint64(tentativeFlag))
}

// stageUpdate stages cell updates. Updates to staged rows fold into the
// staged values; updates to committed rows accumulate as patches in stage
// order. All candidate updates are applied first so that unique constraints
// are validated against the complete final batch state (supporting shifts
// and swaps); on any validation error the caller rolls back the workspace.
//
// The unique-key index is refreshed incrementally — the updated rows' current
// keys are dropped, then their new keys are recorded — so a transaction of N
// update statements is O(N) rather than rebuilding the index from every
// patched row each statement.
func (ws *Workspace) stageUpdate(tw *tableWorkspace, cells []CellUpdate) error {
	if len(cells) == 0 {
		return nil
	}
	tw.invalidateOverlay()
	pkCols := tw.ensurePKCols()
	autoIncCols := tw.ensureAutoIncCols()
	hasUnique := tw.hasUniqueIndexes()
	hasAutoInc := len(autoIncCols) > 0

	// Fast path for a single-cell committed update when no unique indexes,
	// auto-increment tracking, or primary-key indexes need maintenance.
	if len(cells) == 1 && !hasUnique && !hasAutoInc && !tw.hasPKKeys() &&
		!slices.Contains(pkCols, cells[0].ColIdx) {
		cu := cells[0]
		if cu.RowID.Flags() != 0 {
			s, ok := tw.tentative[cu.RowID]
			if !ok {
				return fmt.Errorf("staged update of unknown staged row %v", cu.RowID)
			}
			ws.undo = append(ws.undo, undoRecord{kind: undoSetVals, tw: tw, s: s, vals: s.vals})
			s.vals = applyCellUpdates(tw.base.ColumnMeta(), s.vals, cells)
			return nil
		}
		if tw.hidden(cu.RowID) {
			return fmt.Errorf("staged update of deleted row %v", cu.RowID)
		}
		if err := rowExists(tw.base, cu.RowID); err != nil {
			return err
		}
		if tw.patches == nil {
			tw.patches = make(map[page.RowID][]CellUpdate)
		}
		old, had := tw.patches[cu.RowID]
		ws.undo = append(ws.undo, undoRecord{kind: undoSetPatch, tw: tw, id: cu.RowID, cells: old, had: had})
		tw.patches[cu.RowID] = append(old, cu)
		return nil
	}

	groups := groupCellsByRow(cells, -1)

	// Phase 1: validate target rows exist and are not hidden.
	for _, g := range groups {
		rowID := g.rowID
		if rowID.Flags() != 0 {
			if _, ok := tw.tentative[rowID]; !ok {
				return fmt.Errorf("staged update of unknown staged row %v", rowID)
			}
		} else {
			if tw.hidden(rowID) {
				return fmt.Errorf("staged update of deleted row %v", rowID)
			}
			if err := rowExists(tw.base, rowID); err != nil {
				return err
			}
		}
	}

	pkTouched, uniqueTouched, autoIncTouched := tw.updateTouchedFlags(groups, pkCols, autoIncCols)

	// Phase 2: drop the updated rows' current keys, then apply the candidate
	// updates. Dropping before applying lets a batch shift or swap keys.
	if hasUnique && uniqueTouched {
		for _, g := range groups {
			rowID := g.rowID
			if rowID.Flags() != 0 {
				if err := tw.removeUniqueKeys(tw.tentative[rowID].vals, rowID); err != nil {
					return err
				}
				continue
			}
			// A committed row's key enters the index on its first patch, so only a
			// row already patched has an entry to drop.
			if _, had := tw.patches[rowID]; !had {
				continue
			}
			cur, err := tw.currentRow(rowID)
			if err != nil {
				return err
			}
			if err := tw.removeUniqueKeys(cur, rowID); err != nil {
				return err
			}
		}
	}
	if tw.patches == nil {
		tw.patches = make(map[page.RowID][]CellUpdate, len(groups))
	}
	for _, g := range groups {
		rowID := g.rowID
		group := g.cells
		if rowID.Flags() != 0 {
			s := tw.tentative[rowID]
			ws.undo = append(ws.undo, undoRecord{kind: undoSetVals, tw: tw, s: s, vals: s.vals})
			s.vals = applyCellUpdates(tw.base.ColumnMeta(), s.vals, group)
		} else {
			old, had := tw.patches[rowID]
			ws.undo = append(ws.undo, undoRecord{kind: undoSetPatch, tw: tw, id: rowID, cells: old, had: had})
			tw.patches[rowID] = append(old, group...)
		}
	}

	// Phase 3: record the updated rows' new keys, validate them against the
	// committed tree, and refresh the primary-key index.
	needUnique := hasUnique && uniqueTouched
	needAutoInc := hasAutoInc && autoIncTouched
	needPK := tw.hasPKKeys() && !pkTouched
	if needUnique || needAutoInc || needPK {
		for _, g := range groups {
			rowID := g.rowID
			var row []any
			var err error
			if rowID.Flags() != 0 {
				row = tw.tentative[rowID].vals
			} else {
				row, err = tw.currentRow(rowID)
				if err != nil {
					return err
				}
			}
			if needUnique {
				if err := tw.addUniqueKeys(row, rowID); err != nil {
					return err
				}
				if err := tw.checkUnique(row, rowID); err != nil {
					return err
				}
			}
			if needAutoInc {
				tw.noteAutoIncrement(row)
			}
			if needPK {
				tw.recordStagedPK(row, rowID)
			}
		}
	}
	if pkTouched {
		return tw.validatePrimaryKeyUniqueness()
	}
	return nil
}

// stageDelete stages row removals. Deleting a staged row drops it; deleting a
// committed row hides it and drops any patch accumulated for it. The key
// indexes are refreshed incrementally — only the deleted rows' entries are
// dropped — so a transaction of N delete statements is O(N) rather than
// rebuilding the indexes from every staged and patched row each statement.
func (ws *Workspace) stageDelete(tw *tableWorkspace, rowIDs []page.RowID) error {
	tw.invalidateOverlay()
	needKeyDrop := len(tw.uniqueKeys) > 0 || tw.hasPKKeys()
	for _, id := range rowIDs {
		if id.Flags() != 0 {
			s, ok := tw.tentative[id]
			if !ok {
				return fmt.Errorf("staged delete of unknown staged row %v", id)
			}
			if needKeyDrop {
				if err := tw.dropKeys(s.vals, id); err != nil {
					return err
				}
			}
			ws.undo = append(ws.undo, undoRecord{kind: undoSetDead, tw: tw, id: id, s: s})
			s.dead = true
			delete(tw.tentative, id)
			tw.liveStaged--
			ws.stagedRows--
			continue
		}
		if err := rowExists(tw.base, id); err != nil {
			return err
		}
		if tw.hidden(id) {
			continue
		}
		// Only a patched row has an entry in the key indexes to drop.
		if needKeyDrop {
			if _, patched := tw.patches[id]; patched {
				cur, err := tw.currentRow(id)
				if err != nil {
					return err
				}
				if err := tw.dropKeys(cur, id); err != nil {
					return err
				}
			}
		}
		old, had := tw.patches[id]
		ws.undo = append(ws.undo, undoRecord{kind: undoSetDeleted, tw: tw, id: id, cells: old, had: had})
		if tw.deleted == nil {
			tw.deleted = make(map[page.RowID]struct{}, len(rowIDs))
		}
		tw.deleted[id] = struct{}{}
		delete(tw.patches, id)
	}
	return nil
}

// stageDeleteAll stages the removal of every row: the whole committed state
// becomes invisible and all previously staged state for the table is dropped,
// because rows staged before the delete-all were deleted by it.
func (ws *Workspace) stageDeleteAll(tw *tableWorkspace) {
	ws.undo = append(ws.undo, undoRecord{
		kind: undoDeleteAll, tw: tw, snap: tw.snapshot(), live: tw.liveStaged, had: tw.deleteAll,
	})
	ws.stagedRows -= tw.liveStaged
	tw.clear()
	tw.deleteAll = true
}

// apply replays the staged operations through the committed view in the
// constraint-safe phase order and collects the touched pages and undo
// entries.
func (tw *tableWorkspace) apply(cat *catalog.Catalog) ([]page.ID, error) {
	tw.undoOfApply = nil
	var touched []page.ID

	if tw.deleteAll {
		t, u, err := tw.base.DeleteAll()
		touched = append(touched, t...)
		tw.undoOfApply = append(tw.undoOfApply, u...)
		if err != nil {
			return touched, err
		}
	}
	if len(tw.deleted) > 0 {
		ids := make([]page.RowID, 0, len(tw.deleted))
		for id := range tw.deleted {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		t, u, err := tw.base.DeleteRows(ids, cat)
		touched = append(touched, t...)
		tw.undoOfApply = append(tw.undoOfApply, u...)
		if err != nil {
			return touched, err
		}
	}
	if len(tw.patches) > 0 {
		ids := make([]page.RowID, 0, len(tw.patches))
		for id := range tw.patches {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		var cells []CellUpdate
		for _, id := range ids {
			cells = append(cells, tw.patches[id]...)
		}
		t, u, err := tw.base.UpdateRows(cells, cat)
		touched = append(touched, t...)
		tw.undoOfApply = append(tw.undoOfApply, u...)
		if err != nil {
			return touched, err
		}
	}
	if tw.liveStaged > 0 {
		rows := make([][]any, 0, tw.liveStaged)
		for _, s := range tw.staged {
			if s.dead {
				continue
			}
			rows = append(rows, s.vals)
		}
		_, t, u, err := tw.base.InsertRows(rows, cat)
		touched = append(touched, t...)
		tw.undoOfApply = append(tw.undoOfApply, u...)
		if err != nil {
			return touched, err
		}
	}
	return touched, nil
}

// collectOrphanedOverflow gathers overflow page IDs superseded by committed
// updates/deletes in undo. Calling this after apply succeeds preserves the
// chains in memory until the commit is durable (or reverted on abort).
func (tw *tableWorkspace) collectOrphanedOverflow(undo []RowUndo) []uint32 {
	tbl, ok := tw.base.(*Table)
	if !ok || len(undo) == 0 {
		return nil
	}
	var (
		ids  []uint32
		seen map[uint32]struct{}
	)
	for _, u := range undo {
		if u.Inserted || len(u.Payload) < overflowHeaderSize || u.Payload[0] != rowFormatV4Tag {
			continue
		}
		chain := tbl.overflowChainIDs(u.Payload)
		for _, pid := range chain {
			if seen == nil {
				seen = make(map[uint32]struct{}, len(chain))
			}
			if _, dup := seen[pid]; dup {
				continue
			}
			seen[pid] = struct{}{}
			ids = append(ids, pid)
		}
	}
	return ids
}
