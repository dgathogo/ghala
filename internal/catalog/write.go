package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

type stagedSeq struct {
	val    int64
	seqKey int64
	dirty  bool
}

type flushedSeq struct {
	lowerName string
	val       int64
	seqKey    int64
}

type writeSavepoint struct {
	name           string
	staged         *Catalog
	schemaRoot     page.ID
	schemaEpoch    uint64
	schemaChanged  bool
	onCommitHooked bool
	maxSysKey      int64
	seqHooked      bool
	seqs           map[string]stagedSeq
}

// WriteCatalog stages uncommitted DDL and sequence mutations inside a single WriteTx.
type WriteCatalog struct {
	mgr            *Manager
	rw             pager.PageReadWriter
	staged         *Catalog
	baseEpoch      uint64
	schemaRoot     page.ID
	schemaEpoch    uint64
	schemaChanged  bool
	onCommitHooked bool
	maxSysKey      int64
	seqHooked      bool
	seqs           map[string]stagedSeq
	flushSeqFn     func(context.Context) error
	spSeq          uint64
	savepoints     []writeSavepoint
}

func withoutCancelCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

func checkWriteCtx(ctx context.Context) error {
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// BeginWrite starts a transactional WriteCatalog backed by rw's live state.
func (m *Manager) BeginWrite(ctx context.Context, rw pager.PageReadWriter) (*WriteCatalog, error) {
	if err := checkWriteCtx(ctx); err != nil {
		return nil, err
	}
	if m == nil || rw == nil {
		return nil, ErrInvalidArgument
	}
	if err := rw.FlushBeforeCommit(ctx); err != nil {
		return nil, err
	}
	sb := rw.Superblock()
	var staged *Catalog
	if sb.SchemaRootPageID == page.SuperblockPageID {
		staged = NewEmptyCatalog(sb.SchemaEpoch, 0)
	} else {
		if uint32(sb.SchemaRootPageID) >= rw.TotalPages() {
			return nil, ErrCorruptCatalog
		}
		var err error
		if cur := m.latest.Load(); cur != nil &&
			cur.Epoch() == sb.SchemaEpoch &&
			cur.SchemaRootPageID() == sb.SchemaRootPageID {
			staged, err = syncCatalogFromLiveSysSchema(ctx, rw, cur, sb.SchemaRootPageID)
		} else {
			staged, err = LoadCatalogFromReader(ctx, rw)
		}
		if err != nil {
			return nil, err
		}
	}
	return &WriteCatalog{
		mgr:         m,
		rw:          rw,
		staged:      staged,
		baseEpoch:   sb.SchemaEpoch,
		schemaRoot:  sb.SchemaRootPageID,
		schemaEpoch: sb.SchemaEpoch,
		maxSysKey:   staged.maxSysKey,
	}, nil
}

func syncCatalogFromLiveSysSchema(
	ctx context.Context,
	rw pager.PageReader,
	cur *Catalog,
	root page.ID,
) (*Catalog, error) {
	scanned, err := scanSysSchema(ctx, rw, root)
	if err != nil {
		return nil, err
	}
	if len(scanned.enums) != len(cur.enums) ||
		len(scanned.types) != len(cur.types) ||
		len(scanned.tables) != len(cur.tables) ||
		len(scanned.views) != len(cur.views) ||
		len(scanned.indexes) != len(cur.indexes) ||
		len(scanned.textIndexes) != len(cur.textIndexes) {
		return LoadCatalogFromReader(ctx, rw)
	}
	cat := cur.withRootAndKeys(root, scanned.sysKeys, scanned.maxSysKey)
	for _, s := range scanned.seqs {
		tbl, ok := cat.Table(s.tableName)
		if !ok {
			return nil, ErrCorruptCatalog
		}
		if s.sequenceCol != "" {
			col, _, hasCol := tbl.Column(s.sequenceCol)
			if !hasCol || !col.AutoIncrement {
				return nil, ErrCorruptCatalog
			}
			tbl.SequenceCol = col.Name
		}
		tbl.SequenceVal = s.sequenceVal
	}
	return cat, nil
}

// Current returns the current staged immutable *Catalog snapshot.
func (w *WriteCatalog) Current() *Catalog {
	if w == nil {
		return nil
	}
	return w.staged
}

// HasUncommittedDDL reports whether this transaction staged schema DDL changes.
func (w *WriteCatalog) HasUncommittedDDL() bool {
	return w != nil && w.schemaChanged
}

func (w *WriteCatalog) checkActive(ctx context.Context) error {
	if err := checkWriteCtx(ctx); err != nil {
		return err
	}
	if w == nil || w.rw == nil || w.staged == nil {
		return ErrInvalidArgument
	}
	return nil
}

func (w *WriteCatalog) nextDDLEpoch() uint64 {
	if !w.schemaChanged {
		return w.baseEpoch + 1
	}
	return w.schemaEpoch
}

func (w *WriteCatalog) withTxSavepoint(ctx context.Context, fn func() error) error {
	w.spSeq++
	sp := fmt.Sprintf("__ghala_cat_%d", w.spSeq)
	if err := w.rw.Savepoint(ctx, sp); err != nil {
		return err
	}
	prevStaged := w.staged
	prevRoot := w.schemaRoot
	prevEpoch := w.schemaEpoch
	prevChanged := w.schemaChanged
	prevHooked := w.onCommitHooked
	prevMaxSysKey := w.maxSysKey
	prevSeqHooked := w.seqHooked
	var prevSeqs map[string]stagedSeq
	if len(w.seqs) > 0 {
		prevSeqs = maps.Clone(w.seqs)
	}

	restore := func() {
		w.staged = prevStaged
		w.schemaRoot = prevRoot
		w.schemaEpoch = prevEpoch
		w.schemaChanged = prevChanged
		w.onCommitHooked = prevHooked
		w.maxSysKey = prevMaxSysKey
		w.seqHooked = prevSeqHooked
		w.seqs = prevSeqs
	}

	if err := fn(); err != nil {
		rbErr := w.rw.RollbackTo(withoutCancelCtx(ctx), sp)
		var relErr error
		if rbErr == nil {
			relErr = w.rw.ReleaseSavepoint(sp)
			restore()
		}
		return errors.Join(err, rbErr, relErr)
	}
	if err := w.rw.ReleaseSavepoint(sp); err != nil {
		rbErr := w.rw.RollbackTo(withoutCancelCtx(ctx), sp)
		var relErr error
		if rbErr == nil {
			relErr = w.rw.ReleaseSavepoint(sp)
			restore()
		}
		return errors.Join(err, rbErr, relErr)
	}
	return nil
}

func (w *WriteCatalog) commitDDL(ctx context.Context, built *Catalog) (*Catalog, error) {
	committed, err := writeCatalogToSysSchema(ctx, w.rw, built)
	if err != nil {
		return nil, err
	}
	w.staged = committed
	w.schemaRoot = committed.SchemaRootPageID()
	w.schemaEpoch = committed.Epoch()
	w.schemaChanged = true
	w.maxSysKey = committed.maxSysKey
	w.seqs = nil
	if !w.onCommitHooked {
		w.rw.OnCommit(w.PublishCommitted)
		w.onCommitHooked = true
	}
	return committed, nil
}

// PublishCommitted atomically publishes the staged *Catalog snapshot to Manager after commit.
func (w *WriteCatalog) PublishCommitted() {
	if w == nil || w.mgr == nil || !w.schemaChanged || w.staged == nil {
		return
	}
	w.mgr.latest.Store(w.staged)
}

// Savepoint captures an undo snapshot of the staged catalog state.
func (w *WriteCatalog) Savepoint(name string) error {
	if w == nil || w.staged == nil {
		return ErrInvalidArgument
	}
	var seqsCopy map[string]stagedSeq
	if len(w.seqs) > 0 {
		seqsCopy = maps.Clone(w.seqs)
	}
	w.savepoints = append(w.savepoints, writeSavepoint{
		name:           name,
		staged:         w.staged,
		schemaRoot:     w.schemaRoot,
		schemaEpoch:    w.schemaEpoch,
		schemaChanged:  w.schemaChanged,
		onCommitHooked: w.onCommitHooked,
		maxSysKey:      w.maxSysKey,
		seqHooked:      w.seqHooked,
		seqs:           seqsCopy,
	})
	return nil
}

// RollbackTo restores the staged catalog state to the most recent savepoint named name.
func (w *WriteCatalog) RollbackTo(name string) error {
	if w == nil || w.staged == nil {
		return ErrInvalidArgument
	}
	for i, sp := range slices.Backward(w.savepoints) {
		if sp.name == name {
			w.savepoints = w.savepoints[:i+1]
			w.staged = sp.staged
			w.schemaRoot = sp.schemaRoot
			w.schemaEpoch = sp.schemaEpoch
			w.schemaChanged = sp.schemaChanged
			w.onCommitHooked = sp.onCommitHooked
			w.maxSysKey = sp.maxSysKey
			w.seqHooked = sp.seqHooked
			if len(sp.seqs) > 0 {
				w.seqs = maps.Clone(sp.seqs)
			} else {
				w.seqs = nil
			}
			return nil
		}
	}
	return fmt.Errorf("%w: savepoint %q", ErrNotFound, name)
}

// ReleaseSavepoint discards the most recent savepoint named name and any newer savepoints.
func (w *WriteCatalog) ReleaseSavepoint(name string) error {
	if w == nil || w.staged == nil {
		return ErrInvalidArgument
	}
	for i, sp := range slices.Backward(w.savepoints) {
		if sp.name == name {
			w.savepoints = w.savepoints[:i]
			return nil
		}
	}
	return fmt.Errorf("%w: savepoint %q", ErrNotFound, name)
}

// SequenceVal returns table's effective uncommitted sequence watermark, folding staged updates.
func (w *WriteCatalog) SequenceVal(table string) (int64, bool) {
	if w == nil || w.staged == nil || table == "" {
		return 0, false
	}
	tbl, ok := w.staged.Table(table)
	if !ok {
		return 0, false
	}
	if len(w.seqs) > 0 {
		if entry, has := w.seqs[strings.ToLower(tbl.Name)]; has {
			return entry.val, true
		}
	}
	return tbl.SequenceVal, true
}

// StagedSequenceVal returns table's staged sequence watermark when modified in this transaction.
func (w *WriteCatalog) StagedSequenceVal(table string) (int64, bool) {
	if w == nil || w.staged == nil || len(w.seqs) == 0 || table == "" {
		return 0, false
	}
	tbl, ok := w.staged.Table(table)
	if !ok {
		return 0, false
	}
	entry, has := w.seqs[strings.ToLower(tbl.Name)]
	if !has {
		return 0, false
	}
	return entry.val, true
}

// RegisterBeforeCommit ensures the catalog sequence flush callback is registered on rw.
func (w *WriteCatalog) RegisterBeforeCommit() {
	if w == nil || w.rw == nil || w.seqHooked {
		return
	}
	if w.flushSeqFn == nil {
		w.flushSeqFn = w.FlushSequences
	}
	w.rw.BeforeCommit(w.flushSeqFn)
	w.seqHooked = true
}

func (w *WriteCatalog) stageSequenceVal(lowerName string, newVal, prevSeqKey int64) error {
	if w.schemaRoot == page.SuperblockPageID {
		return ErrCorruptCatalog
	}
	if w.seqs == nil {
		w.seqs = make(map[string]stagedSeq, 4)
	}
	w.seqs[lowerName] = stagedSeq{
		val:    newVal,
		seqKey: prevSeqKey,
		dirty:  true,
	}
	if !w.seqHooked {
		w.RegisterBeforeCommit()
	}
	return nil
}

// NextSequenceVal advances and stages table's sequence watermark without bumping SchemaEpoch.
func (w *WriteCatalog) NextSequenceVal(ctx context.Context, table string) (int64, error) {
	if err := w.checkActive(ctx); err != nil {
		return 0, err
	}
	if table == "" {
		return 0, ErrInvalidArgument
	}
	tbl, ok := w.staged.Table(table)
	if !ok {
		return 0, fmt.Errorf("%w: table %q", ErrNotFound, table)
	}
	lowerName := strings.ToLower(tbl.Name)
	curVal := tbl.SequenceVal
	var prevSeqKey int64
	if entry, has := w.seqs[lowerName]; has {
		curVal = entry.val
		prevSeqKey = entry.seqKey
	}
	if curVal == math.MaxInt64 {
		return 0, fmt.Errorf("%w: table %q sequence exhausted", ErrSequenceOverflow, tbl.Name)
	}
	nextVal := curVal + 1
	if err := w.stageSequenceVal(lowerName, nextVal, prevSeqKey); err != nil {
		return 0, err
	}
	return nextVal, nil
}

// ObserveExplicitVal advances table's sequence watermark to at least val without bumping SchemaEpoch.
func (w *WriteCatalog) ObserveExplicitVal(ctx context.Context, table string, val int64) error {
	if err := w.checkActive(ctx); err != nil {
		return err
	}
	if table == "" {
		return ErrInvalidArgument
	}
	tbl, ok := w.staged.Table(table)
	if !ok {
		return fmt.Errorf("%w: table %q", ErrNotFound, table)
	}
	lowerName := strings.ToLower(tbl.Name)
	curVal := tbl.SequenceVal
	var prevSeqKey int64
	if entry, has := w.seqs[lowerName]; has {
		curVal = entry.val
		prevSeqKey = entry.seqKey
	}
	if val <= curVal {
		return nil
	}
	return w.stageSequenceVal(lowerName, val, prevSeqKey)
}

// SetSequenceWatermark stages an explicit sequence watermark for table's
// autoincrement column without bumping SchemaEpoch.
func (w *WriteCatalog) SetSequenceWatermark(ctx context.Context, table, column string, watermark int64) error {
	if err := w.checkActive(ctx); err != nil {
		return err
	}
	if table == "" || column == "" || watermark < 0 {
		return ErrInvalidArgument
	}
	tbl, ok := w.staged.Table(table)
	if !ok {
		return fmt.Errorf("%w: table %q", ErrNotFound, table)
	}
	col, _, hasCol := tbl.Column(column)
	if !hasCol {
		return fmt.Errorf("%w: column %q on table %q", ErrNotFound, column, tbl.Name)
	}
	if !col.AutoIncrement || !strings.EqualFold(tbl.SequenceCol, col.Name) {
		return fmt.Errorf("%w: column %s.%s is not an autoincrement column", ErrInvalidArgument, tbl.Name, col.Name)
	}
	lowerName := strings.ToLower(tbl.Name)
	var prevSeqKey int64
	if entry, has := w.seqs[lowerName]; has {
		prevSeqKey = entry.seqKey
	}
	return w.stageSequenceVal(lowerName, watermark, prevSeqKey)
}

// FlushSequences writes any dirty staged sequence watermarks into sys_schema.
func (w *WriteCatalog) FlushSequences(ctx context.Context) error {
	if w == nil || len(w.seqs) == 0 {
		return nil
	}
	var dirtyKeys []string
	for k, entry := range w.seqs {
		if entry.dirty {
			dirtyKeys = append(dirtyKeys, k)
		}
	}
	if len(dirtyKeys) == 0 {
		return nil
	}
	if err := w.checkActive(ctx); err != nil {
		return err
	}
	if w.schemaRoot == page.SuperblockPageID {
		return ErrCorruptCatalog
	}
	slices.Sort(dirtyKeys)

	type flushedRollbackEntry struct {
		lowerName  string
		flushedVal int64
		prevSeqKey int64
	}
	var rbEntries []flushedRollbackEntry
	defer func() {
		if len(rbEntries) == 0 {
			return
		}
		// If an enclosing savepoint (e.g., another caller in a group-commit
		// batch) rolls back these sys_schema writes without WriteCatalog.RollbackTo
		// already rewinding w.seqs, mark only those unchanged flushed entries dirty.
		w.rw.OnSavepointRollback(func() {
			for _, rb := range rbEntries {
				entry, ok := w.seqs[rb.lowerName]
				if ok && !entry.dirty && entry.val == rb.flushedVal {
					entry.dirty = true
					entry.seqKey = rb.prevSeqKey
					w.seqs[rb.lowerName] = entry
				}
			}
		})
	}()

	var flushed []flushedSeq
	if w.schemaChanged {
		flushed = make([]flushedSeq, 0, len(dirtyKeys))
		defer func() {
			if len(flushed) > 0 {
				w.staged = w.staged.withSequenceUpdates(flushed, w.maxSysKey)
			}
		}()
	}
	bt := btree.Table{Root: w.schemaRoot}
	for _, lowerName := range dirtyKeys {
		tbl, ok := w.staged.Table(lowerName)
		if !ok {
			delete(w.seqs, lowerName)
			continue
		}
		entry := w.seqs[lowerName]
		seqKey := entry.seqKey
		if seqKey == 0 {
			if k, hasKey := w.staged.sysKeys[sysObjKey{kind: KindSequence, name: lowerName}]; hasKey {
				seqKey = k
			} else {
				w.maxSysKey++
				seqKey = w.maxSysKey
			}
		}
		payload := encodeSysRow(sysRow{
			kind: KindSequence,
			seq: sysSequenceRow{
				tableName:   tbl.Name,
				sequenceCol: tbl.SequenceCol,
				sequenceVal: entry.val,
			},
		})
		if err := bt.Put(ctx, w.rw, seqKey, payload); err != nil {
			return err
		}
		rbEntries = append(rbEntries, flushedRollbackEntry{
			lowerName:  lowerName,
			flushedVal: entry.val,
			prevSeqKey: entry.seqKey,
		})
		entry.seqKey = seqKey
		entry.dirty = false
		w.seqs[lowerName] = entry
		if w.schemaChanged {
			flushed = append(flushed, flushedSeq{
				lowerName: lowerName,
				val:       entry.val,
				seqKey:    seqKey,
			})
		}
	}
	return nil
}

func (w *WriteCatalog) stagedWithSeqs() *Catalog {
	if w == nil || w.staged == nil || len(w.seqs) == 0 {
		return w.staged
	}
	updates := make([]flushedSeq, 0, len(w.seqs))
	for lowerName, entry := range w.seqs {
		if _, ok := w.staged.tables[lowerName]; !ok {
			continue
		}
		updates = append(updates, flushedSeq{
			lowerName: lowerName,
			val:       entry.val,
			seqKey:    entry.seqKey,
		})
	}
	if len(updates) == 0 {
		return w.staged
	}
	return w.staged.withSequenceUpdates(updates, w.maxSysKey)
}

func (c *Catalog) withSequenceUpdates(updates []flushedSeq, maxSysKey int64) *Catalog {
	out := &Catalog{
		epoch:            c.epoch,
		schemaRootPageID: c.schemaRootPageID,
		tables:           make(map[string]*TableDef, len(c.tables)),
		tableOrder:       c.tableOrder,
		views:            c.views,
		viewOrder:        c.viewOrder,
		types:            c.types,
		typeOrder:        c.typeOrder,
		enums:            c.enums,
		enumOrder:        c.enumOrder,
		indexes:          make(map[string]indexLookup, len(c.indexes)),
		textIndexes:      make(map[string]textIndexLookup, len(c.textIndexes)),
		sysKeys:          make(map[sysObjKey]int64, len(c.sysKeys)+len(updates)),
		maxSysKey:        max(c.maxSysKey, maxSysKey),
	}
	maps.Copy(out.tables, c.tables)
	maps.Copy(out.indexes, c.indexes)
	maps.Copy(out.textIndexes, c.textIndexes)
	maps.Copy(out.sysKeys, c.sysKeys)
	c.prqlColsMu.RLock()
	if len(c.prqlCols) > 0 {
		out.prqlCols = maps.Clone(c.prqlCols)
	}
	c.prqlColsMu.RUnlock()

	for _, u := range updates {
		tbl := c.tables[u.lowerName]
		if tbl == nil {
			continue
		}
		if u.seqKey != 0 {
			out.sysKeys[sysObjKey{kind: KindSequence, name: u.lowerName}] = u.seqKey
		}
		updatedTbl := tbl.clone()
		updatedTbl.SequenceVal = u.val
		out.tables[u.lowerName] = updatedTbl
		for i := range updatedTbl.Indexes {
			out.indexes[strings.ToLower(updatedTbl.Indexes[i].Name)] = indexLookup{
				idx: &updatedTbl.Indexes[i],
				tbl: updatedTbl,
			}
		}
		for i := range updatedTbl.TextIndexes {
			out.textIndexes[strings.ToLower(updatedTbl.TextIndexes[i].Name)] = textIndexLookup{
				idx: &updatedTbl.TextIndexes[i],
				tbl: updatedTbl,
			}
		}
	}
	if len(c.incomingFKs) > 0 {
		out.buildIncomingFKs()
	}
	return out
}
