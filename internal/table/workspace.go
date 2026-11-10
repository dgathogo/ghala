package table

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrWorkspaceFull reports that a transaction staged more rows than the
// workspace's limit allows. It replaces the buffer pool's NO-STEAL bound as
// the hard cap on transaction size: uncommitted rows live in the workspace,
// not in pinned pool pages, so the limit is stated and configurable rather
// than an artifact of pool capacity.
var ErrWorkspaceFull = errors.New("zenithdb: staged workspace limit exceeded")

// DefaultStagedRowLimit is the default cap on the number of live staged rows
// one workspace holds across all tables. Staged rows live in the Go heap with
// no spill, so the cap is a memory bound: at a few hundred bytes per row, ten
// million rows is on the order of a few GB. It is sized so a bulk sync of a
// large catalog fits in one transaction; raise it per database with
// engine.Options.StagedRowLimit.
const DefaultStagedRowLimit = 10_000_000

// tentativeFlag marks a RowID as staged. Physical RowIDs always carry zero
// flags, so a nonzero flag space can never collide with a committed row.
const tentativeFlag = page.FlagTentative

// AppliedTable reports the outcome of applying one table's staged operations
// to its committed view. Touched pages are the heap pages the apply modified
// (for WAL framing); Undo reverses the applied changes if a later table's
// apply fails.
type AppliedTable struct {
	Name    string
	View    View
	Touched []page.ID
	Undo    []RowUndo
}

// Workspace stages one transaction's uncommitted row changes across tables.
// Mutations never touch committed pages: staged inserts are held with
// tentative RowIDs, updates are patches over committed rows, and deletes hide
// rows. The writer's reads go through the workspace view (ViewFor), which
// merges committed and staged state; every other reader sees committed state
// only. Commit applies the staged operations through the committed views;
// rollback discards them.
//
// A Workspace is not safe for concurrent use: it belongs to one transaction,
// driven by one goroutine at a time.
type Workspace struct {
	cat   *catalog.Catalog
	limit int

	tables map[string]*tableWorkspace
	order  []string // registration order; the apply order

	stagedRows    int // live staged rows across all tables
	nextTentative uint64
}

// NewWorkspace creates an empty workspace with the default staged-row limit.
// The catalog (may be nil) supplies declared enum values for index-key
// encoding of composite enum leaves.
func NewWorkspace(cat *catalog.Catalog) *Workspace {
	return NewWorkspaceWithLimit(cat, DefaultStagedRowLimit)
}

// NewWorkspaceWithLimit creates an empty workspace that refuses to stage more
// than maxStagedRows live rows.
func NewWorkspaceWithLimit(cat *catalog.Catalog, maxStagedRows int) *Workspace {
	if maxStagedRows < 1 {
		maxStagedRows = 1
	}
	return &Workspace{
		cat:    cat,
		limit:  maxStagedRows,
		tables: make(map[string]*tableWorkspace),
	}
}

// Empty reports whether no staged state exists in any table.
func (ws *Workspace) Empty() bool {
	return ws.stagedRows == 0 && !ws.anyTableState()
}

func (ws *Workspace) anyTableState() bool {
	for _, tw := range ws.tables {
		if tw.hasState() {
			return true
		}
	}
	return false
}

// Reset discards all staged state in every table. Table registrations are
// kept and cleared in place, so views already handed out observe the reset.
func (ws *Workspace) Reset() {
	for _, tw := range ws.tables {
		tw.clear()
	}
	ws.stagedRows = 0
}

// tableWorkspaceSavepoint snapshots one table's staged state.
type tableWorkspaceSavepoint struct {
	deleteAll  bool
	deleted    map[page.RowID]struct{}
	patches    map[page.RowID][]CellUpdate
	staged     []*stagedInsert
	stagedVals map[*stagedInsert][]any
	stagedDead map[*stagedInsert]bool
	tentative  map[page.RowID]*stagedInsert
	liveStaged int
}

// WorkspaceSavepoint captures the staged state of a workspace so that a
// statement or sub-batch can be rolled back without discarding earlier work.
type WorkspaceSavepoint struct {
	tables        map[string]tableWorkspaceSavepoint
	orderLen      int
	stagedRows    int
	nextTentative uint64
}

// Savepoint captures the current staged state across all tables.
func (ws *Workspace) Savepoint() WorkspaceSavepoint {
	sp := WorkspaceSavepoint{
		tables:        make(map[string]tableWorkspaceSavepoint, len(ws.tables)),
		orderLen:      len(ws.order),
		stagedRows:    ws.stagedRows,
		nextTentative: ws.nextTentative,
	}
	for name, tw := range ws.tables {
		tsp := tableWorkspaceSavepoint{
			deleteAll:  tw.deleteAll,
			deleted:    make(map[page.RowID]struct{}, len(tw.deleted)),
			patches:    make(map[page.RowID][]CellUpdate, len(tw.patches)),
			staged:     append([]*stagedInsert(nil), tw.staged...),
			stagedVals: make(map[*stagedInsert][]any, len(tw.staged)),
			stagedDead: make(map[*stagedInsert]bool, len(tw.staged)),
			tentative:  make(map[page.RowID]*stagedInsert, len(tw.tentative)),
			liveStaged: tw.liveStaged,
		}
		for id := range tw.deleted {
			tsp.deleted[id] = struct{}{}
		}
		for id, cells := range tw.patches {
			tsp.patches[id] = append([]CellUpdate(nil), cells...)
		}
		maps.Copy(tsp.tentative, tw.tentative)
		for _, s := range tw.staged {
			tsp.stagedVals[s] = append([]any(nil), s.vals...)
			tsp.stagedDead[s] = s.dead
		}
		sp.tables[name] = tsp
	}
	return sp
}

// RollbackTo restores the workspace to a previously captured savepoint.
func (ws *Workspace) RollbackTo(sp WorkspaceSavepoint) {
	ws.stagedRows = sp.stagedRows
	ws.nextTentative = sp.nextTentative
	ws.order = ws.order[:sp.orderLen]

	for name := range ws.tables {
		if _, ok := sp.tables[name]; !ok {
			delete(ws.tables, name)
		}
	}

	for name, tsp := range sp.tables {
		tw, ok := ws.tables[name]
		if !ok {
			continue
		}
		tw.deleteAll = tsp.deleteAll
		tw.liveStaged = tsp.liveStaged
		tw.deleted = tsp.deleted
		tw.patches = tsp.patches
		tw.staged = tsp.staged
		tw.tentative = tsp.tentative
		for s, vals := range tsp.stagedVals {
			s.vals = vals
			s.dead = tsp.stagedDead[s]
		}
		_ = tw.rebuildUniqueKeys() // restoring known-valid state from savepoint
	}
}

// ViewFor returns the workspace-aware view for a table: reads merge committed
// and staged state, and mutations stage into the workspace. The base view is
// the table's committed-state view; the workspace keeps it to apply the
// staged operations at commit time.
func (ws *Workspace) ViewFor(name string, base View) View {
	tw, ok := ws.tables[name]
	if !ok {
		tw = &tableWorkspace{
			base:       base,
			cat:        ws.cat,
			deleted:    make(map[page.RowID]struct{}),
			patches:    make(map[page.RowID][]CellUpdate),
			tentative:  make(map[page.RowID]*stagedInsert),
			uniqueKeys: make(map[string]map[string]page.RowID),
		}
		tw.initUniqueKeys()
		ws.tables[name] = tw
		ws.order = append(ws.order, name)
	}
	return &workspaceView{ws: ws, tw: tw}
}

// Apply replays every table's staged operations through its committed view,
// in registration order. Within a table the phases run in the order
// delete-all, deletes, updates, inserts — the order that makes a key freed by
// a staged delete or update available to a staged insert, since staging
// checks constraints against the committed state the writer serialized
// against.
//
// On success the workspace is emptied. On failure the already-applied tables
// are returned with their undo entries so the caller can revert them; the
// failing table's state is left untouched for diagnosis.
func (ws *Workspace) Apply() ([]AppliedTable, error) {
	var applied []AppliedTable
	for _, name := range ws.order {
		tw := ws.tables[name]
		if !tw.hasState() {
			continue
		}
		touched, err := tw.apply(ws.cat)
		// The failing table's partial undo entries are reported too, so the
		// caller can revert every mutation the apply made.
		entry := AppliedTable{Name: name, View: tw.base, Touched: touched, Undo: tw.undoOfApply}
		if err != nil {
			return append(applied, entry), err
		}
		applied = append(applied, entry)
	}
	ws.Reset()
	return applied, nil
}

// StagedProvider overlays a workspace on a table provider: GetTable returns
// the workspace-aware view for the table (reads merge committed and staged
// state, mutations stage), while GetPhysical stays committed-state only — it
// is the DDL escape hatch and physical machinery, never a row path, and DDL
// never stages.
func StagedProvider(inner Provider, ws *Workspace) Provider {
	return stagedProvider{inner: inner, ws: ws}
}

type stagedProvider struct {
	inner Provider
	ws    *Workspace
}

// GetTable returns the workspace-aware view for the named table.
func (p stagedProvider) GetTable(name string) (View, error) {
	v, err := p.inner.GetTable(name)
	if err != nil {
		return nil, err
	}
	return p.ws.ViewFor(name, v), nil
}

// GetPhysical returns the concrete committed table.
func (p stagedProvider) GetPhysical(name string) (*Table, error) {
	return p.inner.GetPhysical(name)
}

// stagedInsert is one staged row: its tentative identity and logical values.
type stagedInsert struct {
	rowID page.RowID
	vals  []any
	dead  bool // deleted by a later staged operation
}

// tableWorkspace holds the staged state for one table.
type tableWorkspace struct {
	base View
	cat  *catalog.Catalog

	deleteAll  bool
	deleted    map[page.RowID]struct{}
	patches    map[page.RowID][]CellUpdate
	staged     []*stagedInsert
	tentative  map[page.RowID]*stagedInsert
	liveStaged int

	// uniqueKeys maps indexName -> encodedUniqueKey -> rowID for O(1) duplicate
	// detection during staging.
	uniqueKeys map[string]map[string]page.RowID

	// undoOfApply collects the undo entries the apply produced, so a failed
	// commit can revert the applied pages.
	undoOfApply []RowUndo
}

func (tw *tableWorkspace) hasState() bool {
	return tw.deleteAll || len(tw.deleted) > 0 || len(tw.patches) > 0 || tw.liveStaged > 0
}

// clear drops all staged state, keeping the base view registration.
func (tw *tableWorkspace) clear() {
	tw.deleteAll = false
	tw.deleted = make(map[page.RowID]struct{})
	tw.patches = make(map[page.RowID][]CellUpdate)
	tw.staged = nil
	tw.tentative = make(map[page.RowID]*stagedInsert)
	tw.liveStaged = 0
	tw.undoOfApply = nil
	tw.initUniqueKeys()
}

func (tw *tableWorkspace) initUniqueKeys() {
	tw.uniqueKeys = make(map[string]map[string]page.RowID)
	for _, idx := range tw.base.Indexes() {
		if !idx.IsUnique {
			continue
		}
		tw.uniqueKeys[idx.Name] = make(map[string]page.RowID)
	}
}

// rebuildUniqueKeys indexes all currently live staged and patched rows by their
// encoded keys for every unique index, returning an error if two staged or
// patched rows collide with each other.
func (tw *tableWorkspace) rebuildUniqueKeys() error {
	tw.uniqueKeys = make(map[string]map[string]page.RowID)
	for _, idx := range tw.base.Indexes() {
		if !idx.IsUnique {
			continue
		}
		tw.uniqueKeys[idx.Name] = make(map[string]page.RowID)
	}
	for _, s := range tw.staged {
		if s.dead {
			continue
		}
		for _, idx := range tw.base.Indexes() {
			if !idx.IsUnique {
				continue
			}
			k, ok, err := tw.keyFor(idx, s.vals)
			if err != nil {
				return err
			}
			if ok {
				if prevID, exists := tw.uniqueKeys[idx.Name][string(k)]; exists && prevID != s.rowID {
					return fmt.Errorf(
						"%w: duplicate value for unique index %q",
						ErrConstraintViolation,
						idx.Name,
					)
				}
				tw.uniqueKeys[idx.Name][string(k)] = s.rowID
			}
		}
	}
	for id := range tw.patches {
		if tw.hidden(id) {
			continue
		}
		cur, err := tw.currentRow(id)
		if err != nil {
			return err
		}
		for _, idx := range tw.base.Indexes() {
			if !idx.IsUnique {
				continue
			}
			k, ok, err := tw.keyFor(idx, cur)
			if err != nil {
				return err
			}
			if ok {
				if prevID, exists := tw.uniqueKeys[idx.Name][string(k)]; exists && prevID != id {
					return fmt.Errorf(
						"%w: duplicate value for unique index %q",
						ErrConstraintViolation,
						idx.Name,
					)
				}
				tw.uniqueKeys[idx.Name][string(k)] = id
			}
		}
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
		if _, patched := tw.patches[id]; patched {
			continue
		}
		return true, nil
	}
	return false, nil
}

// checkUnique rejects a merged row state that would collide in a unique
// index. self is the row's own identity (zero for a fresh insert).
func (tw *tableWorkspace) checkUnique(row []any, self page.RowID) error {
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
	if ws.stagedRows >= ws.limit {
		return 0, ErrWorkspaceFull
	}
	if err := tw.checkUnique(vals, 0); err != nil {
		return 0, err
	}
	id := ws.nextTentativeID()
	s := &stagedInsert{rowID: id, vals: append([]any(nil), vals...)}
	tw.staged = append(tw.staged, s)
	tw.tentative[id] = s
	tw.liveStaged++
	ws.stagedRows++

	if tw.uniqueKeys != nil {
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
func (ws *Workspace) stageUpdate(tw *tableWorkspace, cells []CellUpdate) error {
	order := make([]page.RowID, 0, len(cells))
	grouped := make(map[page.RowID][]CellUpdate, len(cells))
	for _, cu := range cells {
		if _, ok := grouped[cu.RowID]; !ok {
			order = append(order, cu.RowID)
		}
		grouped[cu.RowID] = append(grouped[cu.RowID], cu)
	}

	// Phase 1: validate target rows exist and are not hidden.
	for _, rowID := range order {
		if rowID.Flags() != 0 {
			if _, ok := tw.tentative[rowID]; !ok {
				return fmt.Errorf("staged update of unknown staged row %v", rowID)
			}
		} else {
			if tw.hidden(rowID) {
				return fmt.Errorf("staged update of deleted row %v", rowID)
			}
			if _, err := tw.base.RowAt(rowID); err != nil {
				return err
			}
		}
	}

	// Phase 2: apply candidate updates into the workspace.
	for _, rowID := range order {
		group := grouped[rowID]
		if rowID.Flags() != 0 {
			s := tw.tentative[rowID]
			s.vals = applyCellUpdates(tw.base.ColumnMeta(), s.vals, group)
		} else {
			tw.patches[rowID] = append(tw.patches[rowID], group...)
		}
	}

	// Rebuild and validate intra-workspace unique keys across the merged batch.
	if err := tw.rebuildUniqueKeys(); err != nil {
		return err
	}

	// Phase 3: validate unique constraints against the committed tree.
	for _, rowID := range order {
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
		if err := tw.checkUnique(row, rowID); err != nil {
			return err
		}
	}
	return nil
}

// stageDelete stages row removals. Deleting a staged row drops it; deleting a
// committed row hides it and drops any patch accumulated for it.
func (ws *Workspace) stageDelete(tw *tableWorkspace, rowIDs []page.RowID) error {
	for _, id := range rowIDs {
		if id.Flags() != 0 {
			s, ok := tw.tentative[id]
			if !ok {
				return fmt.Errorf("staged delete of unknown staged row %v", id)
			}
			s.dead = true
			delete(tw.tentative, id)
			tw.liveStaged--
			ws.stagedRows--
			continue
		}
		if _, err := tw.base.RowAt(id); err != nil {
			return err
		}
		if tw.hidden(id) {
			continue
		}
		tw.deleted[id] = struct{}{}
		delete(tw.patches, id)
	}
	return tw.rebuildUniqueKeys()
}

// stageDeleteAll stages the removal of every row: the whole committed state
// becomes invisible and all previously staged state for the table is dropped,
// because rows staged before the delete-all were deleted by it.
func (ws *Workspace) stageDeleteAll(tw *tableWorkspace) {
	ws.stagedRows -= tw.liveStaged
	tw.clear()
	tw.deleteAll = true
	tw.initUniqueKeys()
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
