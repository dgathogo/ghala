package table

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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

	// undo is the mutation log a savepoint rewinds. Every staging mutation
	// appends the record that reverses it, so Savepoint is O(1) (it records the
	// log length) and RollbackTo replays only the mutations made since. Without
	// it, a savepoint had to deep-copy the whole staged state, making a
	// transaction of N rows O(N²) because a savepoint is taken per statement.
	undo []undoRecord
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
	ws.undo = ws.undo[:0]
}

// undoKind identifies the workspace mutation an undo record reverses.
type undoKind uint8

const (
	// undoRegisterTable reverses ViewFor registering a new table.
	undoRegisterTable undoKind = iota
	// undoInsert reverses a staged insert.
	undoInsert
	// undoSetVals reverses an in-place update of a staged insert's values.
	undoSetVals
	// undoSetDead reverses marking a staged insert dead and unlinking it.
	undoSetDead
	// undoSetPatch reverses setting a committed row's patch list.
	undoSetPatch
	// undoSetDeleted reverses hiding a committed row (and dropping its patch).
	undoSetDeleted
	// undoDeleteAll reverses clearing a table's staged state for a delete-all.
	undoDeleteAll
)

// undoRecord reverses one workspace mutation. Records are appended in mutation
// order and replayed in reverse by RollbackTo, so a savepoint costs O(1): it
// records only the log length.
type undoRecord struct {
	kind  undoKind
	tw    *tableWorkspace
	name  string        // undoRegisterTable
	id    page.RowID    // undoInsert, undoSetDead, undoSetPatch, undoSetDeleted
	s     *stagedInsert // undoSetVals, undoSetDead
	vals  []any         // undoSetVals: the values to restore
	cells []CellUpdate  // undoSetPatch, undoSetDeleted: the patch list to restore
	had   bool          // undoSetPatch, undoSetDeleted: the patch key existed
	snap  *tableSnapshot
	live  int // undoDeleteAll: liveStaged before the clear
}

// tableSnapshot captures a table's staged maps and slice so undoDeleteAll can
// restore them. clear replaces the maps and slice rather than mutating them, so
// the snapshot holds the previous references and costs O(1).
type tableSnapshot struct {
	staged    []*stagedInsert
	tentative map[page.RowID]*stagedInsert
	deleted   map[page.RowID]struct{}
	patches   map[page.RowID][]CellUpdate
}

// snapshot captures the table's staged containers by reference for undoDeleteAll.
func (tw *tableWorkspace) snapshot() *tableSnapshot {
	return &tableSnapshot{
		staged:    tw.staged,
		tentative: tw.tentative,
		deleted:   tw.deleted,
		patches:   tw.patches,
	}
}

// WorkspaceSavepoint marks a point in the workspace's mutation log so a
// statement or sub-batch can be rolled back without discarding earlier work.
// It is O(1) to capture: the mutations themselves carry their undo.
type WorkspaceSavepoint struct {
	undoLen int
}

// Savepoint captures the current mutation-log position.
func (ws *Workspace) Savepoint() WorkspaceSavepoint {
	return WorkspaceSavepoint{undoLen: len(ws.undo)}
}

// RollbackTo rewinds the workspace to a previously captured savepoint by
// replaying the mutations made since, in reverse. It is O(mutations since the
// savepoint), not O(staged state).
func (ws *Workspace) RollbackTo(sp WorkspaceSavepoint) {
	for i := len(ws.undo) - 1; i >= sp.undoLen; i-- {
		ws.undo[i].revert(ws)
	}
	ws.undo = ws.undo[:sp.undoLen]

	// The unique-key and primary-key indexes and the identity counter are
	// derived state; rebuild them from the restored staged rows rather than
	// tracking them in the undo log.
	for _, tw := range ws.tables {
		_ = tw.rebuildDerivedState() // restoring known-valid state from savepoint
	}
}

// revert reverses the mutation this record describes. The caller replays records
// newest-first, so each record sees the state left by the mutations after it.
func (r *undoRecord) revert(ws *Workspace) {
	switch r.kind {
	case undoRegisterTable:
		delete(ws.tables, r.name)
		ws.order = ws.order[:len(ws.order)-1]
	case undoInsert:
		r.tw.staged = r.tw.staged[:len(r.tw.staged)-1]
		delete(r.tw.tentative, r.id)
		r.tw.liveStaged--
		ws.stagedRows--
		ws.nextTentative--
	case undoSetVals:
		r.s.vals = r.vals
	case undoSetDead:
		r.s.dead = false
		r.tw.tentative[r.id] = r.s
		r.tw.liveStaged++
		ws.stagedRows++
	case undoSetPatch:
		if r.had {
			r.tw.patches[r.id] = r.cells
		} else {
			delete(r.tw.patches, r.id)
		}
	case undoSetDeleted:
		delete(r.tw.deleted, r.id)
		if r.had {
			r.tw.patches[r.id] = r.cells
		} else {
			delete(r.tw.patches, r.id)
		}
	case undoDeleteAll:
		r.tw.staged = r.snap.staged
		r.tw.tentative = r.snap.tentative
		r.tw.deleted = r.snap.deleted
		r.tw.patches = r.snap.patches
		r.tw.liveStaged = r.live
		r.tw.deleteAll = r.had
		ws.stagedRows += r.live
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
			base:        base,
			cat:         ws.cat,
			deleted:     make(map[page.RowID]struct{}),
			patches:     make(map[page.RowID][]CellUpdate),
			tentative:   make(map[page.RowID]*stagedInsert),
			uniqueKeys:  make(map[string]map[string]page.RowID),
			pkCols:      primaryKeyCols(base.ColumnMeta()),
			autoIncCols: autoIncrementCols(base.ColumnMeta()),
		}
		tw.initUniqueKeys()
		ws.tables[name] = tw
		ws.order = append(ws.order, name)
		ws.undo = append(ws.undo, undoRecord{kind: undoRegisterTable, name: name})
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

	// pkCols are the primary-key column indices, derived once from the base
	// metadata (empty when the table has no primary key).
	pkCols []int
	// autoIncCols are the identity column indices, derived once from the base
	// metadata (empty when the table has no identity column).
	autoIncCols []int
	// pkCommitted indexes the committed rows' primary keys, built once on the
	// first lookup. pkKeys indexes this transaction's staged inserts and
	// patched committed rows, maintained incrementally. Together they answer
	// LookupPrimaryKey in O(1) without rescanning the accumulated staged rows,
	// which would make a transaction of N insert statements O(N²).
	pkCommitted map[string]page.RowID
	pkKeys      map[string]page.RowID

	// autoIncMax caches the highest identity value seen per column, and
	// autoIncSeeded marks columns whose cache has been seeded from the base
	// table. Together they make an omitted identity value max+1 without
	// rescanning the merged view per row.
	autoIncMax    map[int]int64
	autoIncSeeded map[int]bool

	// undoOfApply collects the undo entries the apply produced, so a failed
	// commit can revert the applied pages.
	undoOfApply []RowUndo

	// stagedOverlay caches, per index name, the encoded key of every live staged
	// insert and patched committed row, so StagedIndexCandidates does not
	// re-encode the whole staged set on every probe — which would make an index
	// join inside a transaction O(outerRows × stagedRows). It is built lazily per
	// index and dropped on any staging change.
	stagedOverlay map[string]map[string][]page.RowID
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
	tw.pkCommitted = nil
	tw.pkKeys = nil
	tw.autoIncMax = nil
	tw.autoIncSeeded = nil
	tw.stagedOverlay = nil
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

// autoIncrementCols returns the indices of the identity columns.
func autoIncrementCols(metas []ColumnMeta) []int {
	var cols []int
	for i := range metas {
		if metas[i].IsAutoIncrement {
			cols = append(cols, i)
		}
	}
	return cols
}

// autoIncrementSource is implemented by views that cache the highest identity
// value per column (the physical table), so seeding a workspace's identity
// counter does not rescan the committed rows.
type autoIncrementSource interface {
	maxAutoIncrement(colIdx int) (int64, error)
}

// maxAutoIncrement returns the highest identity value of the column at colIdx
// across the merged view: the committed maximum (seeded once from the base
// table) raised by this transaction's staged inserts and patched rows. The
// cache is advanced on insert and on an update that touches the identity
// column, so a transaction of N insert statements is O(N) rather than
// rescanning the merged view per row. Identity values are never reused, so a
// delete does not lower it.
func (tw *tableWorkspace) maxAutoIncrement(colIdx int) (int64, error) {
	if !tw.autoIncSeeded[colIdx] {
		base, err := tw.baseAutoIncrement(colIdx)
		if err != nil {
			return 0, err
		}
		if tw.autoIncMax == nil {
			tw.autoIncMax = make(map[int]int64)
		}
		if base > tw.autoIncMax[colIdx] {
			tw.autoIncMax[colIdx] = base
		}
		if tw.autoIncSeeded == nil {
			tw.autoIncSeeded = make(map[int]bool)
		}
		tw.autoIncSeeded[colIdx] = true
	}
	return tw.autoIncMax[colIdx], nil
}

// baseAutoIncrement returns the highest identity value of colIdx among the
// committed rows, using the base table's cache when available and scanning the
// base view once otherwise.
func (tw *tableWorkspace) baseAutoIncrement(colIdx int) (int64, error) {
	if src, ok := tw.base.(autoIncrementSource); ok {
		return src.maxAutoIncrement(colIdx)
	}
	var max int64
	iter, err := tw.base.Scan()
	if err != nil {
		return 0, err
	}
	defer func() { _ = iter.Close() }()
	for {
		r, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
		if colIdx < len(r.Values) {
			if n, ok := r.Values[colIdx].(int64); ok && n > max {
				max = n
			}
		}
	}
	return max, nil
}

// noteAutoIncrement advances the identity cache from a staged row's values. The
// cache only ever grows, so a delete or a lower explicit value does not lower
// it.
func (tw *tableWorkspace) noteAutoIncrement(vals []any) {
	for _, i := range tw.autoIncCols {
		if i >= len(vals) {
			continue
		}
		n, ok := vals[i].(int64)
		if !ok {
			continue
		}
		if tw.autoIncMax == nil {
			tw.autoIncMax = make(map[int]int64)
		}
		if cur, ok := tw.autoIncMax[i]; !ok || n > cur {
			tw.autoIncMax[i] = n
		}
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

// removeUniqueKeys drops the given row's entries from the unique-key index.
// self is the row's own identity, so a key held by another row is left alone.
func (tw *tableWorkspace) removeUniqueKeys(row []any, self page.RowID) error {
	for _, idx := range tw.base.Indexes() {
		if !idx.IsUnique {
			continue
		}
		k, ok, err := tw.keyFor(idx, row)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if id, found := tw.uniqueKeys[idx.Name][string(k)]; found && id == self {
			delete(tw.uniqueKeys[idx.Name], string(k))
		}
	}
	return nil
}

// addUniqueKeys records the given row's entries in the unique-key index,
// returning an error when another staged or patched row already holds a key.
func (tw *tableWorkspace) addUniqueKeys(row []any, self page.RowID) error {
	for _, idx := range tw.base.Indexes() {
		if !idx.IsUnique {
			continue
		}
		k, ok, err := tw.keyFor(idx, row)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if tw.uniqueKeys[idx.Name] == nil {
			tw.uniqueKeys[idx.Name] = make(map[string]page.RowID)
		}
		if prevID, exists := tw.uniqueKeys[idx.Name][string(k)]; exists && prevID != self {
			return fmt.Errorf(
				"%w: duplicate value for unique index %q",
				ErrConstraintViolation,
				idx.Name,
			)
		}
		tw.uniqueKeys[idx.Name][string(k)] = self
	}
	return nil
}

// dropKeys removes the given row's entries from the unique-key and primary-key
// indexes. self is the row's own identity, so a key held by another row is left
// alone.
func (tw *tableWorkspace) dropKeys(row []any, self page.RowID) error {
	if err := tw.removeUniqueKeys(row, self); err != nil {
		return err
	}
	if tw.pkKeys != nil {
		key := PrimaryKeyKey(row, tw.pkCols)
		if id, ok := tw.pkKeys[key]; ok && id == self {
			delete(tw.pkKeys, key)
		}
	}
	return nil
}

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
	if tw.pkCommitted != nil {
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
	for _, colIdx := range tw.autoIncCols {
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
	m := make(map[string][]page.RowID)
	add := func(id page.RowID, row []any) error {
		k, _, err := tw.keyFor(idx, row)
		if err != nil {
			return err
		}
		if k != nil {
			m[string(k)] = append(m[string(k)], id)
		}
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
	tw.tentative[id] = s
	tw.liveStaged++
	ws.stagedRows++
	ws.undo = append(ws.undo, undoRecord{kind: undoInsert, tw: tw, id: id})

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
	if tw.pkKeys != nil {
		tw.pkKeys[PrimaryKeyKey(vals, tw.pkCols)] = id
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
	tw.invalidateOverlay()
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

	// A patch that leaves the primary key unchanged keeps the row's existing
	// index entry, so only a patch that touches a primary-key column needs the
	// primary-key index rebuilt.
	pkTouched := false
	for _, rowID := range order {
		for _, cu := range grouped[rowID] {
			if slices.Contains(tw.pkCols, cu.ColIdx) {
				pkTouched = true
				break
			}
		}
		if pkTouched {
			break
		}
	}

	// Phase 2: drop the updated rows' current keys, then apply the candidate
	// updates. Dropping before applying lets a batch shift or swap keys.
	for _, rowID := range order {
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
	for _, rowID := range order {
		group := grouped[rowID]
		if rowID.Flags() != 0 {
			s := tw.tentative[rowID]
			ws.undo = append(ws.undo, undoRecord{kind: undoSetVals, s: s, vals: s.vals})
			s.vals = applyCellUpdates(tw.base.ColumnMeta(), s.vals, group)
		} else {
			old, had := tw.patches[rowID]
			ws.undo = append(ws.undo, undoRecord{kind: undoSetPatch, tw: tw, id: rowID, cells: old, had: had})
			tw.patches[rowID] = append(tw.patches[rowID], group...)
		}
	}

	// Phase 3: record the updated rows' new keys, validate them against the
	// committed tree, and refresh the primary-key index.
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
		if err := tw.addUniqueKeys(row, rowID); err != nil {
			return err
		}
		if err := tw.checkUnique(row, rowID); err != nil {
			return err
		}
		tw.noteAutoIncrement(row)
		if tw.pkKeys != nil && !pkTouched {
			tw.pkKeys[PrimaryKeyKey(row, tw.pkCols)] = rowID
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
	for _, id := range rowIDs {
		if id.Flags() != 0 {
			s, ok := tw.tentative[id]
			if !ok {
				return fmt.Errorf("staged delete of unknown staged row %v", id)
			}
			if err := tw.dropKeys(s.vals, id); err != nil {
				return err
			}
			ws.undo = append(ws.undo, undoRecord{kind: undoSetDead, tw: tw, id: id, s: s})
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
		// Only a patched row has an entry in the key indexes to drop.
		if _, patched := tw.patches[id]; patched {
			cur, err := tw.currentRow(id)
			if err != nil {
				return err
			}
			if err := tw.dropKeys(cur, id); err != nil {
				return err
			}
		}
		old, had := tw.patches[id]
		ws.undo = append(ws.undo, undoRecord{kind: undoSetDeleted, tw: tw, id: id, cells: old, had: had})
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
