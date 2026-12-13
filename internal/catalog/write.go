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
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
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
		_ = w.rw.RollbackTo(context.WithoutCancel(ctx), sp)
		_ = w.rw.ReleaseSavepoint(sp)
		restore()
		return err
	}
	if err := w.rw.ReleaseSavepoint(sp); err != nil {
		_ = w.rw.RollbackTo(context.WithoutCancel(ctx), sp)
		_ = w.rw.ReleaseSavepoint(sp)
		restore()
		return err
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

// CreateEnum validates and creates a new enum type in sys_schema.
func (w *WriteCatalog) CreateEnum(ctx context.Context, stmt *prql.CreateEnumStmt) (*EnumDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	if _, exists := w.staged.Enum(stmt.Name); exists {
		return nil, fmt.Errorf("%w: duplicate enum %q", ErrAlreadyExists, stmt.Name)
	}
	if _, exists := w.staged.Type(stmt.Name); exists {
		return nil, fmt.Errorf("%w: enum %q collides with composite type", ErrAlreadyExists, stmt.Name)
	}
	maxID := 0
	for _, e := range w.staged.Enums() {
		if e.ID > maxID {
			maxID = e.ID
		}
	}

	b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	if err := b.AddEnum(EnumDef{
		ID:      maxID + 1,
		Name:    stmt.Name,
		Members: slices.Clone(stmt.Members),
	}); err != nil {
		return nil, err
	}
	built, err := b.Build()
	if err != nil {
		return nil, err
	}
	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		var err error
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.enums[strings.ToLower(stmt.Name)], nil
}

// DropEnum removes an unreferenced enum type from sys_schema.
func (w *WriteCatalog) DropEnum(ctx context.Context, name string, ifExists bool) error {
	if err := w.checkActive(ctx); err != nil {
		return err
	}
	if name == "" {
		return ErrInvalidArgument
	}
	e, ok := w.staged.enums[strings.ToLower(name)]
	if !ok {
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: enum %q", ErrNotFound, name)
	}
	if err := checkEnumDependencies(w.staged, e); err != nil {
		return err
	}

	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{
		skipEnum: e.Name,
		mapTable: func(ct *TableDef) error {
			for i := range ct.Columns {
				if ct.Columns[i].DefaultExprText != "" {
					ct.Columns[i].DefaultExpr = nil
				}
			}
			for i := range ct.Indexes {
				for j := range ct.Indexes[i].Keys {
					if ct.Indexes[i].Keys[j].ExprText != "" {
						ct.Indexes[i].Keys[j].Expr = nil
					}
				}
			}
			return nil
		},
	}); err != nil {
		return err
	}
	built, err := b.Build()
	if err != nil {
		return fmt.Errorf("%w: enum %q is still referenced: %w", ErrDependency, e.Name, err)
	}
	return w.withTxSavepoint(ctx, func() error {
		_, err := w.commitDDL(ctx, built)
		return err
	})
}

func checkEnumDependencies(cat *Catalog, e *EnumDef) error {
	for _, d := range cat.Types() {
		for _, f := range d.Fields {
			if f.Type == prql.TypeEnum && strings.EqualFold(f.TypeName, e.Name) {
				return fmt.Errorf("%w: enum %q is used by composite type %s.%s", ErrDependency, e.Name, d.Name, f.Name)
			}
		}
	}
	for _, tbl := range cat.Tables() {
		for _, col := range tbl.Columns {
			if col.Type == prql.TypeEnum && strings.EqualFold(col.TypeName, e.Name) {
				return fmt.Errorf("%w: enum %q is used by column %s.%s", ErrDependency, e.Name, tbl.Name, col.Name)
			}
			if col.HasDefault {
				defExpr := col.DefaultExpr
				if defExpr == nil && col.DefaultExprText != "" {
					if compiled, err := compileDefaultExpr(cat, col.TypeName, col.DefaultExprText); err == nil {
						defExpr = compiled
					}
				}
				if defExpr != nil && exprReferencesEnum(defExpr, e) {
					return fmt.Errorf("%w: enum %q is used by DEFAULT on %s.%s",
						ErrDependency, e.Name, tbl.Name, col.Name)
				}
			}
			if col.CheckText != "" && checkExprReferencesEnum(cat, tbl, col.CheckText, e) {
				return fmt.Errorf("%w: enum %q is used by CHECK on %s.%s", ErrDependency, e.Name, tbl.Name, col.Name)
			}
		}
		for _, idx := range tbl.Indexes {
			for _, k := range idx.Keys {
				if k.Expr != nil && exprReferencesEnum(k.Expr, e) {
					return fmt.Errorf("%w: enum %q is used by index %q", ErrDependency, e.Name, idx.Name)
				}
			}
		}
	}
	for _, v := range cat.Views() {
		if viewReferencesEnum(cat, v, e) {
			return fmt.Errorf("%w: enum %q is used by view %q", ErrDependency, e.Name, v.Name)
		}
	}
	return nil
}

// CreateType validates and creates a new composite type in sys_schema.
func (w *WriteCatalog) CreateType(ctx context.Context, stmt *prql.CreateTypeStmt) (*CompositeDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	if _, exists := w.staged.Type(stmt.Name); exists {
		return nil, fmt.Errorf("%w: duplicate type %q", ErrAlreadyExists, stmt.Name)
	}
	if _, exists := w.staged.Enum(stmt.Name); exists {
		return nil, fmt.Errorf("%w: type %q collides with enum", ErrAlreadyExists, stmt.Name)
	}
	if len(stmt.Fields) == 0 || len(stmt.Fields) > prql.MaxColumns {
		return nil, fmt.Errorf("%w: type %q field count %d", ErrInvalidSchema, stmt.Name, len(stmt.Fields))
	}

	fields := make([]CompositeFieldDef, len(stmt.Fields))
	for i, f := range stmt.Fields {
		if f.TypeName != "" && strings.EqualFold(f.TypeName, stmt.Name) {
			return nil, fmt.Errorf("%w: composite type %q cannot reference itself", ErrTypeCycle, stmt.Name)
		}
		typ, typeName, enumID, ready, err := resolveTypeRef(w.staged, f.Type, f.TypeName)
		if err != nil {
			return nil, fmt.Errorf("%w: type %q field %q: %w", ErrInvalidSchema, stmt.Name, f.Name, err)
		}
		if !ready {
			return nil, fmt.Errorf("%w: type %q field %q references unknown type %q",
				ErrInvalidSchema, stmt.Name, f.Name, f.TypeName)
		}
		fields[i] = CompositeFieldDef{
			FieldID:  i + 1,
			Name:     f.Name,
			Type:     typ,
			TypeName: typeName,
			EnumID:   enumID,
		}
	}

	b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	if err := b.AddType(CompositeDef{
		Name:   stmt.Name,
		Fields: fields,
	}); err != nil {
		return nil, err
	}
	built, err := b.Build()
	if err != nil {
		return nil, err
	}
	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		var err error
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.types[strings.ToLower(stmt.Name)], nil
}

// DropType removes an unreferenced composite type from sys_schema.
func (w *WriteCatalog) DropType(ctx context.Context, name string, ifExists bool) error {
	if err := w.checkActive(ctx); err != nil {
		return err
	}
	if name == "" {
		return ErrInvalidArgument
	}
	typ, ok := w.staged.Type(name)
	if !ok {
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: type %q", ErrNotFound, name)
	}
	for _, other := range w.staged.Types() {
		if strings.EqualFold(other.Name, typ.Name) {
			continue
		}
		for _, f := range other.Fields {
			if f.Type == prql.TypeComposite && strings.EqualFold(f.TypeName, typ.Name) {
				return fmt.Errorf("%w: type %q is used by composite type %s.%s",
					ErrDependency, typ.Name, other.Name, f.Name)
			}
		}
	}
	for _, tbl := range w.staged.Tables() {
		for _, col := range tbl.Columns {
			if col.Type == prql.TypeComposite && strings.EqualFold(col.TypeName, typ.Name) {
				return fmt.Errorf("%w: type %q is used by column %s.%s",
					ErrDependency, typ.Name, tbl.Name, col.Name)
			}
		}
	}
	for _, v := range w.staged.Views() {
		for _, vc := range v.Columns {
			if vc.Type == prql.TypeComposite && strings.EqualFold(vc.TypeName, typ.Name) {
				return fmt.Errorf("%w: type %q is used by view %q", ErrDependency, typ.Name, v.Name)
			}
		}
	}

	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{skipType: typ.Name}); err != nil {
		return err
	}
	built, err := b.Build()
	if err != nil {
		return fmt.Errorf("%w: type %q is still referenced: %w", ErrDependency, typ.Name, err)
	}
	return w.withTxSavepoint(ctx, func() error {
		_, err := w.commitDDL(ctx, built)
		return err
	})
}

// CreateTable validates and creates a new table and its backing B+Trees in sys_schema.
func (w *WriteCatalog) CreateTable(ctx context.Context, stmt *prql.CreateTableStmt) (*TableDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	if existing, exists := w.staged.Table(stmt.Name); exists {
		if stmt.IfNotExists {
			return existing, nil
		}
		return nil, fmt.Errorf("%w: duplicate table %q", ErrAlreadyExists, stmt.Name)
	}
	if _, isView := w.staged.View(stmt.Name); isView {
		return nil, fmt.Errorf("%w: table %q collides with view", ErrAlreadyExists, stmt.Name)
	}
	if len(stmt.Columns) == 0 || len(stmt.Columns) > prql.MaxColumns {
		return nil, fmt.Errorf("%w: table %q column count %d", ErrInvalidSchema, stmt.Name, len(stmt.Columns))
	}

	tblDef, err := w.prepareNewTableDef(stmt)
	if err != nil {
		return nil, err
	}

	// Dry-run validation with placeholder RootPageIDs BEFORE allocating B+Tree pages.
	if err := w.dryRunCreateTable(tblDef); err != nil {
		return nil, err
	}

	// Allocate Table B+Tree + PK-backing / inline unique Index B+Trees atomically under savepoint.
	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		tblBT, err := btree.CreateTable(ctx, w.rw)
		if err != nil {
			return err
		}
		tblDef.RootPageID = tblBT.Root

		indexes, err := w.createTableBackingIndexes(ctx, &tblDef)
		if err != nil {
			return err
		}

		b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
		if err := b.AddTable(tblDef); err != nil {
			return err
		}
		for _, idx := range indexes {
			if err := b.AddIndex(idx); err != nil {
				return err
			}
		}
		built, err := b.Build()
		if err != nil {
			return err
		}
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.tables[strings.ToLower(tblDef.Name)], nil
}

func (w *WriteCatalog) prepareNewTableDef(stmt *prql.CreateTableStmt) (TableDef, error) {
	cols := make([]ColumnDef, len(stmt.Columns))
	colIdxByName := make(map[string]int, len(stmt.Columns))
	var pkCols []string
	var fks []ForeignKeyDef

	for i, c := range stmt.Columns {
		if c.Name == "" || len(c.Name) > maxIdentBytes {
			return TableDef{}, fmt.Errorf("%w: invalid column name %q in table %q", ErrInvalidSchema, c.Name, stmt.Name)
		}
		ck := strings.ToLower(c.Name)
		if _, dup := colIdxByName[ck]; dup {
			return TableDef{}, fmt.Errorf("%w: duplicate column %q in table %q", ErrInvalidSchema, c.Name, stmt.Name)
		}
		colIdxByName[ck] = i

		colDef, fk, err := w.prepareColumnDef(stmt.Name, uint32(i+1), c)
		if err != nil {
			return TableDef{}, err
		}
		cols[i] = colDef
		if colDef.PrimaryKey {
			pkCols = append(pkCols, colDef.Name)
		}
		if fk != nil {
			fks = append(fks, *fk)
		}
	}

	if len(stmt.PrimaryKeySegments) > 0 {
		pkCols = make([]string, len(stmt.PrimaryKeySegments))
		seenPK := make(map[string]struct{}, len(stmt.PrimaryKeySegments))
		for i, segs := range stmt.PrimaryKeySegments {
			if len(segs) != 1 {
				return TableDef{}, fmt.Errorf("%w: invalid primary key column path in %q", ErrInvalidSchema, stmt.Name)
			}
			idx, ok := colIdxByName[strings.ToLower(segs[0])]
			if !ok {
				return TableDef{}, fmt.Errorf("%w: primary key column %q not found in %q",
					ErrInvalidSchema, segs[0], stmt.Name)
			}
			pkKey := strings.ToLower(cols[idx].Name)
			if _, dup := seenPK[pkKey]; dup {
				return TableDef{}, fmt.Errorf("%w: duplicate primary key column %q", ErrInvalidSchema, segs[0])
			}
			seenPK[pkKey] = struct{}{}
			cols[idx].PrimaryKey = true
			cols[idx].Nullable = false
			pkCols[i] = cols[idx].Name
		}
		for _, c := range cols {
			if c.PrimaryKey {
				if _, ok := seenPK[strings.ToLower(c.Name)]; !ok {
					return TableDef{}, fmt.Errorf("%w: conflicting primary key definitions on %q",
						ErrInvalidSchema, stmt.Name)
				}
			}
		}
	}

	clusteredPK := false
	if len(pkCols) == 1 {
		idx := colIdxByName[strings.ToLower(pkCols[0])]
		clusteredPK = cols[idx].Type == prql.TypeInt
	}

	tbl := TableDef{
		Name:        stmt.Name,
		RootPageID:  page.ID(1), // placeholder for dry-run validation
		ClusteredPK: clusteredPK,
		PKColumns:   pkCols,
		Columns:     cols,
		ForeignKeys: fks,
		maxColumnID: uint32(len(cols)),
	}

	if err := validateTableChecksPurity(w.staged, &tbl); err != nil {
		return TableDef{}, err
	}
	for _, fk := range tbl.ForeignKeys {
		if err := validateForeignKeyDef(w.staged, &tbl, fk); err != nil {
			return TableDef{}, err
		}
	}
	return tbl, nil
}

func (w *WriteCatalog) prepareColumnDef(
	tableName string,
	colID uint32,
	c prql.ColumnDef,
) (ColumnDef, *ForeignKeyDef, error) {
	typ, typeName, enumID, ready, err := resolveTypeRef(w.staged, c.Type, c.TypeName)
	if err != nil || !ready {
		if err == nil {
			err = fmt.Errorf("unknown type %q", c.TypeName)
		}
		return ColumnDef{}, nil, fmt.Errorf("%w: %s.%s: %w", ErrInvalidSchema, tableName, c.Name, err)
	}

	nullable := !c.NotNull && !c.PrimaryKey
	var defText string
	var defExpr prql.Expr
	hasDef := c.Default != nil
	if hasDef {
		defText, err = prql.FormatExpr(c.Default)
		if err != nil {
			return ColumnDef{}, nil, fmt.Errorf("%w: %s.%s default: %w", ErrInvalidSchema, tableName, c.Name, err)
		}
		defExpr, err = compileDefaultExpr(w.staged, typeName, defText)
		if err != nil {
			return ColumnDef{}, nil, fmt.Errorf("%w: %s.%s: %w", ErrInvalidSchema, tableName, c.Name, err)
		}
		if err := validateExprPurity(defExpr, false, true); err != nil {
			return ColumnDef{}, nil, fmt.Errorf("%w: %s.%s default: %w", ErrInvalidSchema, tableName, c.Name, err)
		}
		if !nullable {
			if lit, isLit := defExpr.(*prql.Literal); isLit && (lit.Type == prql.TypeNull || lit.Value == nil) {
				return ColumnDef{}, nil, fmt.Errorf("%w: non-nullable column %s.%s cannot default to null",
					ErrInvalidSchema, tableName, c.Name)
			}
		}
	}

	colDef := ColumnDef{
		ColumnID:        colID,
		Name:            c.Name,
		Type:            typ,
		TypeName:        typeName,
		EnumID:          enumID,
		Nullable:        nullable,
		PrimaryKey:      c.PrimaryKey,
		AutoIncrement:   c.AutoIncrement,
		Unique:          c.Unique,
		DefaultExprText: defText,
		HasDefault:      hasDef,
		DefaultExpr:     defExpr,
		CheckText:       c.CheckText,
	}

	var fk *ForeignKeyDef
	if c.References != nil {
		refTbl := c.References.Table
		if refTbl == "" && len(c.References.TableSegments) > 0 {
			refTbl = strings.Join(c.References.TableSegments, ".")
		}
		refCol := c.References.Column
		if refCol == "" && len(c.References.ColumnSegments) > 0 {
			refCol = strings.Join(c.References.ColumnSegments, ".")
		}
		fk = &ForeignKeyDef{
			Name:             fmt.Sprintf("fk_%s_%s", tableName, c.Name),
			TableName:        tableName,
			ColumnName:       c.Name,
			ReferencedTable:  refTbl,
			ReferencedColumn: refCol,
			OnDelete:         strings.ToLower(c.References.OnDelete),
		}
	}
	return colDef, fk, nil
}

func (w *WriteCatalog) dryRunCreateTable(tblDef TableDef) error {
	b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	if err := b.AddTable(tblDef); err != nil {
		return err
	}
	usedNames := w.usedIndexNames()
	for _, idx := range plannedTableIndexes(&tblDef, usedNames, page.ID(1)) {
		if err := b.AddIndex(idx); err != nil {
			return err
		}
	}
	_, err := b.Build()
	return err
}

func (w *WriteCatalog) createTableBackingIndexes(ctx context.Context, tblDef *TableDef) ([]IndexDef, error) {
	usedNames := w.usedIndexNames()
	planned := plannedTableIndexes(tblDef, usedNames, 0)
	for i := range planned {
		btIdx, err := btree.CreateIndex(ctx, w.rw, planned[i].Unique)
		if err != nil {
			return nil, err
		}
		planned[i].RootPageID = btIdx.Root
	}
	return planned, nil
}

func plannedTableIndexes(tblDef *TableDef, usedNames map[string]struct{}, root page.ID) []IndexDef {
	var out []IndexDef
	if !tblDef.ClusteredPK && len(tblDef.PKColumns) > 0 {
		keys := make([]IndexKeyDef, len(tblDef.PKColumns))
		for i, pk := range tblDef.PKColumns {
			keys[i] = IndexKeyDef{ColumnName: pk, Segments: []string{pk}}
		}
		out = append(out, IndexDef{
			Name:        allocateUniqueIndexName(usedNames, "pk_"+tblDef.Name),
			TableName:   tblDef.Name,
			RootPageID:  root,
			Unique:      true,
			Keys:        keys,
			IsPKBacking: true,
		})
	}
	for _, col := range tblDef.Columns {
		if !col.Unique {
			continue
		}
		if len(tblDef.PKColumns) == 1 && col.PrimaryKey {
			continue
		}
		out = append(out, IndexDef{
			Name:       allocateUniqueIndexName(usedNames, "uidx_"+tblDef.Name+"_"+col.Name),
			TableName:  tblDef.Name,
			RootPageID: root,
			Unique:     true,
			Keys:       []IndexKeyDef{{ColumnName: col.Name, Segments: []string{col.Name}}},
		})
	}
	return out
}

func allocateUniqueIndexName(used map[string]struct{}, base string) string {
	candidate := base
	for suffix := 2; ; suffix++ {
		key := strings.ToLower(candidate)
		if _, dup := used[key]; !dup {
			used[key] = struct{}{}
			return candidate
		}
		candidate = fmt.Sprintf("%s_%d", base, suffix)
	}
}

// AddColumn appends a column with a pre-evaluated InitialDefault to an existing table.
func (w *WriteCatalog) AddColumn(
	ctx context.Context,
	table string,
	colStmt *prql.ColumnDef,
	initialDefault record.Value,
) (*TableDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if table == "" || colStmt == nil {
		return nil, ErrInvalidArgument
	}
	tbl, ok := w.stagedWithSeqs().Table(table)
	if !ok {
		return nil, fmt.Errorf("%w: table %q", ErrNotFound, table)
	}
	if colStmt.Name == "" || len(colStmt.Name) > maxIdentBytes {
		return nil, fmt.Errorf("%w: invalid column name %q", ErrInvalidSchema, colStmt.Name)
	}
	if _, _, dup := tbl.Column(colStmt.Name); dup {
		return nil, fmt.Errorf("%w: column %q already exists in %q", ErrAlreadyExists, colStmt.Name, tbl.Name)
	}
	if len(tbl.Columns)+1 > prql.MaxColumns {
		return nil, fmt.Errorf("%w: table %q exceeds maximum %d columns", ErrInvalidSchema, tbl.Name, prql.MaxColumns)
	}
	if colStmt.PrimaryKey || colStmt.AutoIncrement {
		return nil, fmt.Errorf("%w: cannot add primary_key or autoincrement column %s.%s via AddColumn",
			ErrInvalidSchema, tbl.Name, colStmt.Name)
	}

	nextColID := tbl.maxColumnID + 1
	colDef, fk, err := w.prepareColumnDef(tbl.Name, nextColID, *colStmt)
	if err != nil {
		return nil, err
	}
	if !colDef.Nullable && initialDefault.IsNull() {
		return nil, fmt.Errorf("%w: NOT NULL column %s.%s requires non-null initialDefault",
			ErrInvalidSchema, tbl.Name, colDef.Name)
	}
	colDef.HasInitialDefault = true
	colDef.InitialDefault = initialDefault.Clone()

	updatedTbl := tbl.clone()
	updatedTbl.Columns = append(updatedTbl.Columns, colDef)
	updatedTbl.maxColumnID = nextColID
	if fk != nil {
		updatedTbl.ForeignKeys = append(updatedTbl.ForeignKeys, *fk)
	}
	if err := validateTableChecksPurity(w.staged, updatedTbl); err != nil {
		return nil, err
	}
	if fk != nil {
		if err := validateForeignKeyDef(w.staged, updatedTbl, *fk); err != nil {
			return nil, err
		}
	}

	// Dry-run validation before allocating unique index B+Tree.
	if err := w.dryRunReplaceTable(updatedTbl, colDef.Unique, page.ID(1)); err != nil {
		return nil, err
	}

	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		if colDef.Unique {
			usedNames := w.usedIndexNames()
			idxBT, err := btree.CreateIndex(ctx, w.rw, true)
			if err != nil {
				return err
			}
			updatedTbl.Indexes = append(updatedTbl.Indexes, IndexDef{
				Name:       allocateUniqueIndexName(usedNames, "uidx_"+updatedTbl.Name+"_"+colDef.Name),
				TableName:  updatedTbl.Name,
				RootPageID: idxBT.Root,
				Unique:     true,
				Keys:       []IndexKeyDef{{ColumnName: colDef.Name, Segments: []string{colDef.Name}}},
			})
		}

		var err error
		committed, err = w.rebuildWithReplacedTable(ctx, tbl.Name, updatedTbl)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.tables[strings.ToLower(updatedTbl.Name)], nil
}

func (w *WriteCatalog) usedIndexNames() map[string]struct{} {
	used := make(map[string]struct{}, len(w.staged.indexes)+len(w.staged.textIndexes))
	for k := range w.staged.indexes {
		used[k] = struct{}{}
	}
	for k := range w.staged.textIndexes {
		used[k] = struct{}{}
	}
	return used
}

func (w *WriteCatalog) dryRunReplaceTable(updated *TableDef, addUnique bool, placeholderRoot page.ID) error {
	b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	replaceBuilderTable(b, updated.Name, updated)
	if addUnique {
		col := updated.Columns[len(updated.Columns)-1]
		used := w.usedIndexNames()
		if err := b.AddIndex(IndexDef{
			Name:       allocateUniqueIndexName(used, "uidx_"+updated.Name+"_"+col.Name),
			TableName:  updated.Name,
			RootPageID: placeholderRoot,
			Unique:     true,
			Keys:       []IndexKeyDef{{ColumnName: col.Name, Segments: []string{col.Name}}},
		}); err != nil {
			return err
		}
	}
	_, err := b.Build()
	return err
}

func (w *WriteCatalog) rebuildWithReplacedTable(
	ctx context.Context,
	oldTableName string,
	updated *TableDef,
) (*Catalog, error) {
	b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	replaceBuilderTable(b, oldTableName, updated)
	built, err := b.Build()
	if err != nil {
		return nil, err
	}
	return w.commitDDL(ctx, built)
}

func replaceBuilderTable(b *Builder, oldName string, updated *TableDef) {
	var newIndexes []IndexDef
	for _, idx := range b.indexes {
		if !strings.EqualFold(idx.TableName, oldName) {
			newIndexes = append(newIndexes, idx)
		}
	}
	var newTextIndexes []TextIndexDef
	for _, tidx := range b.textIndexes {
		if !strings.EqualFold(tidx.TableName, oldName) {
			newTextIndexes = append(newTextIndexes, tidx)
		}
	}
	ct := *updated.clone()
	newIndexes = append(newIndexes, ct.Indexes...)
	newTextIndexes = append(newTextIndexes, ct.TextIndexes...)
	ct.Indexes = nil
	ct.TextIndexes = nil
	b.indexes = newIndexes
	b.textIndexes = newTextIndexes

	for i := range b.tables {
		if strings.EqualFold(b.tables[i].Name, oldName) {
			b.tables[i] = ct
			return
		}
	}
}

// DropColumn removes a column and any single-column indexes on it, returning dropped indexes.
func (w *WriteCatalog) DropColumn(
	ctx context.Context,
	table, colName string,
) (droppedCol ColumnDef, droppedIndexes []IndexDef, err error) {
	if err := w.checkActive(ctx); err != nil {
		return ColumnDef{}, nil, err
	}
	if table == "" || colName == "" {
		return ColumnDef{}, nil, ErrInvalidArgument
	}
	tbl, ok := w.stagedWithSeqs().Table(table)
	if !ok {
		return ColumnDef{}, nil, fmt.Errorf("%w: table %q", ErrNotFound, table)
	}
	col, colIdx, ok := tbl.Column(colName)
	if !ok {
		return ColumnDef{}, nil, fmt.Errorf("%w: column %s.%s", ErrNotFound, tbl.Name, colName)
	}
	if len(tbl.Columns) <= 1 {
		return ColumnDef{}, nil, fmt.Errorf(
			"%w: cannot drop the only column %s.%s",
			ErrInvalidSchema,
			tbl.Name,
			col.Name,
		)
	}
	if err := checkDropColumnDependencies(w.staged, tbl, col, colIdx); err != nil {
		return ColumnDef{}, nil, err
	}

	updated := tbl.clone()
	updated.Columns = slices.Delete(updated.Columns, colIdx, colIdx+1)
	// Remove column's own CheckDef (if any).
	updated.Checks = slices.DeleteFunc(updated.Checks, func(c CheckDef) bool {
		return strings.EqualFold(c.ColumnName, col.Name)
	})
	// Partition indexes: drop single-column indexes on col, keep others.
	// Clear cached expression IR on remaining expression indexes so Builder recompiles
	// ColumnRef.Index values against the shifted post-drop column slice.
	var keptIndexes []IndexDef
	for _, idx := range updated.Indexes {
		if isSingleColumnIndexOn(idx, col.Name) {
			droppedIndexes = append(droppedIndexes, idx.clone())
		} else {
			for i := range idx.Keys {
				if idx.Keys[i].ExprText != "" {
					idx.Keys[i].Expr = nil
				}
			}
			keptIndexes = append(keptIndexes, idx)
		}
	}
	updated.Indexes = keptIndexes

	b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	replaceBuilderTable(b, tbl.Name, updated)
	built, err := b.Build()
	if err != nil {
		return ColumnDef{}, nil, fmt.Errorf("%w: cannot drop column %s.%s: %w", ErrDependency, tbl.Name, col.Name, err)
	}
	if err := w.withTxSavepoint(ctx, func() error {
		_, err := w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return ColumnDef{}, nil, err
	}
	return col, droppedIndexes, nil
}

func isSingleColumnIndexOn(idx IndexDef, colName string) bool {
	if idx.IsPKBacking || len(idx.Include) > 0 || len(idx.Keys) != 1 {
		return false
	}
	k := idx.Keys[0]
	if k.Expr != nil || k.ExprText != "" {
		return false
	}
	if len(k.Segments) > 0 {
		return strings.EqualFold(k.Segments[0], colName)
	}
	return strings.EqualFold(k.ColumnName, colName)
}

func checkDropColumnDependencies(cat *Catalog, tbl *TableDef, col ColumnDef, colIdx int) error {
	if col.PrimaryKey || slices.ContainsFunc(tbl.PKColumns, func(pk string) bool {
		return strings.EqualFold(pk, col.Name)
	}) {
		return fmt.Errorf("%w: cannot drop primary key column %s.%s", ErrDependency, tbl.Name, col.Name)
	}
	for _, fk := range tbl.ForeignKeys {
		if strings.EqualFold(fk.ColumnName, col.Name) {
			return fmt.Errorf("%w: column %s.%s is a foreign key", ErrDependency, tbl.Name, col.Name)
		}
	}
	for _, other := range cat.Tables() {
		for _, fk := range other.ForeignKeys {
			if strings.EqualFold(fk.ReferencedTable, tbl.Name) && strings.EqualFold(fk.ReferencedColumn, col.Name) {
				return fmt.Errorf("%w: column %s.%s is referenced by foreign key %s.%s",
					ErrDependency, tbl.Name, col.Name, other.Name, fk.ColumnName)
			}
		}
	}
	for _, otherCol := range tbl.Columns {
		if strings.EqualFold(otherCol.Name, col.Name) || otherCol.CheckText == "" {
			continue
		}
		if checkExprReferencesCol(cat, tbl, otherCol.CheckText, col.Name, colIdx) {
			return fmt.Errorf("%w: column %s.%s is referenced by CHECK on %s",
				ErrDependency, tbl.Name, col.Name, otherCol.Name)
		}
	}
	for _, idx := range tbl.Indexes {
		if isSingleColumnIndexOn(idx, col.Name) {
			continue
		}
		if indexReferencesCol(cat, tbl, idx, col.Name, colIdx) {
			return fmt.Errorf("%w: column %s.%s is used by index %q", ErrDependency, tbl.Name, col.Name, idx.Name)
		}
	}
	for _, tidx := range tbl.TextIndexes {
		if slices.ContainsFunc(tidx.Columns, func(c string) bool { return strings.EqualFold(c, col.Name) }) {
			return fmt.Errorf("%w: column %s.%s is used by text index %q",
				ErrDependency, tbl.Name, col.Name, tidx.Name)
		}
	}
	for _, v := range cat.Views() {
		if slices.ContainsFunc(v.ReferencedObjects, func(r string) bool { return strings.EqualFold(r, tbl.Name) }) {
			for _, vc := range v.Columns {
				if strings.EqualFold(vc.Name, col.Name) {
					return fmt.Errorf("%w: column %s.%s is exposed by view %q",
						ErrDependency, tbl.Name, col.Name, v.Name)
				}
			}
		}
	}
	return nil
}

// RenameTable renames a base table and updates references across the catalog.
func (w *WriteCatalog) RenameTable(ctx context.Context, oldName, newName string) (*TableDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if oldName == "" || newName == "" {
		return nil, ErrInvalidArgument
	}
	if err := checkValidObjectName(newName); err != nil {
		return nil, err
	}
	oldTbl, ok := w.staged.Table(oldName)
	if !ok {
		return nil, fmt.Errorf("%w: table %q", ErrNotFound, oldName)
	}
	if _, isView := w.staged.View(newName); isView {
		return nil, fmt.Errorf("%w: name %q collides with view", ErrAlreadyExists, newName)
	}
	if existing, dup := w.staged.Table(newName); dup && !strings.EqualFold(existing.Name, oldTbl.Name) {
		return nil, fmt.Errorf("%w: table %q already exists", ErrAlreadyExists, newName)
	}
	if oldTbl.Name == newName {
		return oldTbl, nil
	}
	for _, v := range w.staged.Views() {
		if slices.ContainsFunc(v.ReferencedObjects, func(r string) bool { return strings.EqualFold(r, oldTbl.Name) }) {
			return nil, fmt.Errorf("%w: table %q is referenced by view %q", ErrDependency, oldTbl.Name, v.Name)
		}
	}

	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{
		mapTable: func(ct *TableDef) error {
			if strings.EqualFold(ct.Name, oldTbl.Name) {
				if err := rewriteTableForTableRename(ct, oldTbl.Name, newName); err != nil {
					return err
				}
			}
			for i := range ct.ForeignKeys {
				if strings.EqualFold(ct.ForeignKeys[i].ReferencedTable, oldTbl.Name) {
					ct.ForeignKeys[i].ReferencedTable = newName
				}
			}
			return nil
		},
	}); err != nil {
		return nil, err
	}
	built, err := b.Build()
	if err != nil {
		return nil, err
	}
	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		var err error
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.tables[strings.ToLower(newName)], nil
}

// RenameColumn renames a column and rewrites dependent checks, indexes, PKs, and FKs.
func (w *WriteCatalog) RenameColumn(ctx context.Context, table, oldCol, newCol string) (*TableDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if table == "" || oldCol == "" || newCol == "" {
		return nil, ErrInvalidArgument
	}
	tbl, ok := w.staged.Table(table)
	if !ok {
		return nil, fmt.Errorf("%w: table %q", ErrNotFound, table)
	}
	col, colIdx, ok := tbl.Column(oldCol)
	if !ok {
		return nil, fmt.Errorf("%w: column %s.%s", ErrNotFound, tbl.Name, oldCol)
	}
	if _, otherIdx, dup := tbl.Column(newCol); dup && otherIdx != colIdx {
		return nil, fmt.Errorf("%w: column %s.%s already exists", ErrAlreadyExists, tbl.Name, newCol)
	}
	if len(newCol) > maxIdentBytes || strings.ContainsRune(newCol, '`') {
		return nil, fmt.Errorf("%w: invalid column name %q", ErrInvalidSchema, newCol)
	}
	if col.Name == newCol {
		return tbl, nil
	}

	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{
		mapTable: func(ct *TableDef) error {
			if strings.EqualFold(ct.Name, tbl.Name) {
				if err := rewriteTableForColumnRename(ct, col.Name, newCol); err != nil {
					return err
				}
			}
			for i := range ct.ForeignKeys {
				if strings.EqualFold(ct.ForeignKeys[i].ReferencedTable, tbl.Name) &&
					strings.EqualFold(ct.ForeignKeys[i].ReferencedColumn, col.Name) {
					ct.ForeignKeys[i].ReferencedColumn = newCol
				}
			}
			return nil
		},
	}); err != nil {
		return nil, err
	}

	built, err := b.Build()
	if err != nil {
		return nil, w.classifyRenameColumnBuildError(tbl.Name, col.Name, newCol, err)
	}
	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		var err error
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.tables[strings.ToLower(tbl.Name)], nil
}

func (w *WriteCatalog) classifyRenameColumnBuildError(tableName, oldCol, newCol string, buildErr error) error {
	bNoViews := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(bNoViews, w.stagedWithSeqs(), catalogCopyOpts{
		skipAllViews: true,
		mapTable: func(ct *TableDef) error {
			if strings.EqualFold(ct.Name, tableName) {
				if err := rewriteTableForColumnRename(ct, oldCol, newCol); err != nil {
					return err
				}
			}
			for i := range ct.ForeignKeys {
				if strings.EqualFold(ct.ForeignKeys[i].ReferencedTable, tableName) &&
					strings.EqualFold(ct.ForeignKeys[i].ReferencedColumn, oldCol) {
					ct.ForeignKeys[i].ReferencedColumn = newCol
				}
			}
			return nil
		},
	}); err != nil {
		return buildErr
	}
	noViewCat, err := bNoViews.Build()
	if err != nil {
		return buildErr
	}
	for _, v := range w.staged.Views() {
		if !slices.ContainsFunc(v.ReferencedObjects, func(r string) bool {
			return strings.EqualFold(r, tableName)
		}) {
			continue
		}
		ddlSrc := fmt.Sprintf("create view %s = (%s)", prql.FormatIdent(v.Name), v.CanonicalQuery)
		if _, err := prql.Compile(ddlSrc, noViewCat); err != nil {
			return fmt.Errorf("%w: column %s.%s rename breaks dependent view %q: %w",
				ErrDependency, tableName, oldCol, v.Name, buildErr)
		}
	}
	return fmt.Errorf("%w: column %s.%s rename breaks dependent view: %w",
		ErrDependency, tableName, oldCol, buildErr)
}

func rewriteTableForTableRename(ct *TableDef, oldName, newName string) error {
	_, _, hasSameCol := ct.Column(oldName)
	ct.Name = newName
	if !hasSameCol {
		for i := range ct.Columns {
			if ct.Columns[i].CheckText != "" {
				rewritten, err := prql.RenameColumnInExpr(ct.Columns[i].CheckText, oldName, newName)
				if err != nil {
					return fmt.Errorf("%w: rewrite check on %s.%s: %w",
						ErrInvalidSchema, ct.Name, ct.Columns[i].Name, err)
				}
				ct.Columns[i].CheckText = rewritten
			}
		}
		for i := range ct.Checks {
			if ct.Checks[i].ExprText != "" {
				rewritten, err := prql.RenameColumnInExpr(ct.Checks[i].ExprText, oldName, newName)
				if err != nil {
					return fmt.Errorf("%w: rewrite check %q: %w", ErrInvalidSchema, ct.Checks[i].Name, err)
				}
				ct.Checks[i].ExprText = rewritten
			}
		}
	}
	for i := range ct.Indexes {
		ct.Indexes[i].TableName = newName
		for j := range ct.Indexes[i].Keys {
			k := &ct.Indexes[i].Keys[j]
			if k.ExprText != "" {
				if !hasSameCol {
					rewritten, err := prql.RenameColumnInExpr(k.ExprText, oldName, newName)
					if err != nil {
						return fmt.Errorf("%w: rewrite index %q expr: %w",
							ErrInvalidSchema, ct.Indexes[i].Name, err)
					}
					k.ExprText = rewritten
				}
				k.Expr = nil
			}
		}
	}
	for i := range ct.TextIndexes {
		ct.TextIndexes[i].TableName = newName
	}
	for i := range ct.ForeignKeys {
		ct.ForeignKeys[i].TableName = newName
	}
	for i := range ct.Checks {
		ct.Checks[i].TableName = newName
	}
	return nil
}

func rewriteTableForColumnRename(ct *TableDef, oldCol, newCol string) error {
	for i := range ct.Columns {
		if strings.EqualFold(ct.Columns[i].Name, oldCol) {
			ct.Columns[i].Name = newCol
		}
		if ct.Columns[i].CheckText != "" {
			rewritten, err := prql.RenameColumnInExpr(ct.Columns[i].CheckText, oldCol, newCol)
			if err != nil {
				return fmt.Errorf("%w: rewrite check on %s.%s: %w", ErrInvalidSchema, ct.Name, ct.Columns[i].Name, err)
			}
			ct.Columns[i].CheckText = rewritten
		}
	}
	for i := range ct.Checks {
		if strings.EqualFold(ct.Checks[i].ColumnName, oldCol) {
			ct.Checks[i].ColumnName = newCol
		}
		if ct.Checks[i].ExprText != "" {
			rewritten, err := prql.RenameColumnInExpr(ct.Checks[i].ExprText, oldCol, newCol)
			if err != nil {
				return fmt.Errorf("%w: rewrite check %q: %w", ErrInvalidSchema, ct.Checks[i].Name, err)
			}
			ct.Checks[i].ExprText = rewritten
		}
	}
	if strings.EqualFold(ct.SequenceCol, oldCol) {
		ct.SequenceCol = newCol
	}
	for i := range ct.PKColumns {
		if strings.EqualFold(ct.PKColumns[i], oldCol) {
			ct.PKColumns[i] = newCol
		}
	}
	for i := range ct.ForeignKeys {
		if strings.EqualFold(ct.ForeignKeys[i].ColumnName, oldCol) {
			ct.ForeignKeys[i].ColumnName = newCol
		}
	}
	for i := range ct.Indexes {
		idx := &ct.Indexes[i]
		for j := range idx.Keys {
			k := &idx.Keys[j]
			if k.ExprText != "" {
				rewritten, err := prql.RenameColumnInExpr(k.ExprText, oldCol, newCol)
				if err != nil {
					return fmt.Errorf("%w: rewrite index %q expr: %w", ErrInvalidSchema, idx.Name, err)
				}
				k.ExprText = rewritten
				k.Expr = nil
				continue
			}
			if len(k.Segments) > 0 && strings.EqualFold(k.Segments[0], oldCol) {
				k.Segments[0] = newCol
				k.ColumnName = strings.Join(k.Segments, ".")
			} else if strings.EqualFold(k.ColumnName, oldCol) {
				k.ColumnName = newCol
				k.Segments = []string{newCol}
			}
		}
		for j := range idx.Include {
			if strings.EqualFold(idx.Include[j], oldCol) {
				idx.Include[j] = newCol
			}
		}
	}
	for i := range ct.TextIndexes {
		for j := range ct.TextIndexes[i].Columns {
			if strings.EqualFold(ct.TextIndexes[i].Columns[j], oldCol) {
				ct.TextIndexes[i].Columns[j] = newCol
			}
		}
	}
	return nil
}

// DropTable removes a table and its indexes from sys_schema, returning the dropped definition.
func (w *WriteCatalog) DropTable(ctx context.Context, name string, ifExists bool) (*TableDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if name == "" {
		return nil, ErrInvalidArgument
	}
	tbl, ok := w.staged.Table(name)
	if !ok {
		if ifExists {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: table %q", ErrNotFound, name)
	}
	for _, other := range w.staged.Tables() {
		if strings.EqualFold(other.Name, tbl.Name) {
			continue
		}
		for _, fk := range other.ForeignKeys {
			if strings.EqualFold(fk.ReferencedTable, tbl.Name) {
				return nil, fmt.Errorf("%w: table %q is referenced by foreign key on %q",
					ErrDependency, tbl.Name, other.Name)
			}
		}
	}
	for _, v := range w.staged.Views() {
		if slices.ContainsFunc(v.ReferencedObjects, func(r string) bool { return strings.EqualFold(r, tbl.Name) }) {
			return nil, fmt.Errorf("%w: table %q is referenced by view %q", ErrDependency, tbl.Name, v.Name)
		}
	}

	dropped := tbl.clone()
	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{skipTable: tbl.Name}); err != nil {
		return nil, err
	}
	built, err := b.Build()
	if err != nil {
		return nil, err
	}
	if err := w.withTxSavepoint(ctx, func() error {
		_, err := w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return dropped, nil
}

// CreateIndex validates and creates a secondary or unique B+Tree index.
func (w *WriteCatalog) CreateIndex(ctx context.Context, stmt *prql.CreateIndexStmt) (*IndexDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if stmt.IsText {
		return nil, fmt.Errorf("%w: use CreateTextIndex for text index %q", ErrInvalidArgument, stmt.Name)
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	tbl, ok := w.staged.Table(stmt.Table)
	if !ok {
		return nil, fmt.Errorf("%w: table %q", ErrNotFound, stmt.Table)
	}
	if existingIdx, owner, exists := w.staged.Index(stmt.Name); exists {
		if stmt.IfNotExists && strings.EqualFold(owner.Name, tbl.Name) {
			return existingIdx, nil
		}
		return nil, fmt.Errorf("%w: duplicate index %q", ErrAlreadyExists, stmt.Name)
	}
	if _, _, exists := w.staged.TextIndex(stmt.Name); exists {
		return nil, fmt.Errorf("%w: index %q collides with text index", ErrAlreadyExists, stmt.Name)
	}

	keys, err := w.prepareIndexKeys(tbl, stmt)
	if err != nil {
		return nil, err
	}
	if len(stmt.Include) > prql.MaxColumns {
		return nil, fmt.Errorf("%w: too many include columns on index %q", ErrInvalidSchema, stmt.Name)
	}
	seenInc := make(map[string]struct{}, len(stmt.Include))
	include := make([]string, len(stmt.Include))
	for i, inc := range stmt.Include {
		col, _, hasCol := tbl.Column(inc)
		if !hasCol {
			return nil, fmt.Errorf("%w: index %q include column %q not found in %q",
				ErrInvalidSchema, stmt.Name, inc, tbl.Name)
		}
		ik := strings.ToLower(col.Name)
		if _, dup := seenInc[ik]; dup {
			return nil, fmt.Errorf("%w: duplicate include column %q on index %q", ErrInvalidSchema, inc, stmt.Name)
		}
		seenInc[ik] = struct{}{}
		include[i] = col.Name
	}

	// Dry-run validation with placeholder RootPageID before allocating index B+Tree.
	probeIdx := IndexDef{
		Name:       stmt.Name,
		TableName:  tbl.Name,
		RootPageID: page.ID(1),
		Unique:     stmt.Unique,
		Keys:       keys,
		Include:    include,
	}
	bDry := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	if err := bDry.AddIndex(probeIdx); err != nil {
		return nil, err
	}
	if _, err := bDry.Build(); err != nil {
		return nil, err
	}

	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		btIdx, err := btree.CreateIndex(ctx, w.rw, stmt.Unique)
		if err != nil {
			return err
		}
		probeIdx.RootPageID = btIdx.Root

		b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
		if err := b.AddIndex(probeIdx); err != nil {
			return err
		}
		built, err := b.Build()
		if err != nil {
			return err
		}
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.indexes[strings.ToLower(stmt.Name)].idx, nil
}

func (w *WriteCatalog) prepareIndexKeys(tbl *TableDef, stmt *prql.CreateIndexStmt) ([]IndexKeyDef, error) {
	rawKeys := stmt.Keys
	if len(rawKeys) == 0 && len(stmt.Columns) > 0 {
		rawKeys = make([]prql.IndexKey, len(stmt.Columns))
		for i, colName := range stmt.Columns {
			rawKeys[i] = prql.IndexKey{Column: colName, Segments: []string{colName}}
		}
	}
	if len(rawKeys) == 0 || len(rawKeys) > prql.MaxIndexKeys {
		return nil, fmt.Errorf("%w: index %q key count %d", ErrInvalidSchema, stmt.Name, len(rawKeys))
	}

	keys := make([]IndexKeyDef, len(rawKeys))
	for i, k := range rawKeys {
		if k.Expr != nil || k.ExprText != "" {
			expr := k.Expr
			exprText := k.ExprText
			if expr != nil {
				if err := validateExprPurity(expr, true, false); err != nil {
					return nil, fmt.Errorf("%w: index %q expression key: %w", ErrInvalidSchema, stmt.Name, err)
				}
				if exprText == "" {
					var err error
					exprText, err = prql.FormatExpr(expr)
					if err != nil {
						return nil, fmt.Errorf("%w: index %q expression key: %w", ErrInvalidSchema, stmt.Name, err)
					}
				}
			}
			compiled, normText, err := compileIndexKeyExpr(w.staged, tbl, exprText)
			if err != nil {
				return nil, fmt.Errorf("%w: index %q key %q: %w", ErrInvalidSchema, stmt.Name, exprText, err)
			}
			if err := validateExprPurity(compiled, true, false); err != nil {
				return nil, fmt.Errorf("%w: index %q expression key: %w", ErrInvalidSchema, stmt.Name, err)
			}
			typ := exprResultType(compiled)
			if typ != prql.TypeUnknown {
				recType, ok := prqlTypeToRecordType(typ)
				if !ok || !recType.KeyOrderable() {
					return nil, fmt.Errorf("%w: index %q expression key returns non-orderable type %s",
						ErrInvalidSchema, stmt.Name, typ)
				}
			}
			keys[i] = IndexKeyDef{
				Expr:     compiled,
				ExprText: normText,
			}
			continue
		}

		segs, err := validateIndexColumnPath(w.staged, tbl, k.Column, k.Segments)
		if err != nil {
			return nil, fmt.Errorf("%w: index %q: %w", ErrInvalidSchema, stmt.Name, err)
		}
		keys[i] = IndexKeyDef{
			ColumnName: strings.Join(segs, "."),
			Segments:   segs,
		}
	}
	return keys, nil
}

// CreateTextIndex validates and registers a full-text index with the supplied root page ID.
func (w *WriteCatalog) CreateTextIndex(
	ctx context.Context,
	stmt *prql.CreateIndexStmt,
	rootPageID page.ID,
) (*TextIndexDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if !stmt.IsText || stmt.Unique || len(stmt.Include) > 0 {
		return nil, fmt.Errorf("%w: invalid text index options on %q", ErrInvalidSchema, stmt.Name)
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	tbl, ok := w.staged.Table(stmt.Table)
	if !ok {
		return nil, fmt.Errorf("%w: table %q", ErrNotFound, stmt.Table)
	}
	if existingTIdx, owner, exists := w.staged.TextIndex(stmt.Name); exists {
		if stmt.IfNotExists && strings.EqualFold(owner.Name, tbl.Name) {
			return existingTIdx, nil
		}
		return nil, fmt.Errorf("%w: duplicate text index %q", ErrAlreadyExists, stmt.Name)
	}
	if _, _, exists := w.staged.Index(stmt.Name); exists {
		return nil, fmt.Errorf("%w: text index %q collides with index", ErrAlreadyExists, stmt.Name)
	}
	if rootPageID != page.SuperblockPageID &&
		(rootPageID == w.schemaRoot || uint32(rootPageID) >= w.rw.TotalPages()) {
		return nil, fmt.Errorf("%w: invalid root page %d for text index %q", ErrInvalidSchema, rootPageID, stmt.Name)
	}

	cols := slices.Clone(stmt.Columns)
	if len(cols) == 0 && len(stmt.Keys) > 0 {
		cols = make([]string, len(stmt.Keys))
		for i, k := range stmt.Keys {
			if k.Expr != nil || k.ExprText != "" {
				return nil, fmt.Errorf("%w: text index %q cannot use expression keys", ErrInvalidSchema, stmt.Name)
			}
			if k.Column != "" {
				cols[i] = k.Column
			} else {
				cols[i] = strings.Join(k.Segments, ".")
			}
		}
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("%w: text index %q requires at least one column", ErrInvalidSchema, stmt.Name)
	}
	seenCols := make(map[string]struct{}, len(cols))
	for i, cName := range cols {
		col, _, hasCol := tbl.Column(cName)
		if !hasCol {
			return nil, fmt.Errorf("%w: text index %q column %q not found in %q",
				ErrInvalidSchema, stmt.Name, cName, tbl.Name)
		}
		if col.Type != prql.TypeText {
			return nil, fmt.Errorf("%w: text index %q column %q has type %s, want text",
				ErrInvalidSchema, stmt.Name, cName, col.Type)
		}
		ck := strings.ToLower(col.Name)
		if _, dup := seenCols[ck]; dup {
			return nil, fmt.Errorf("%w: duplicate column %q on text index %q", ErrInvalidSchema, col.Name, stmt.Name)
		}
		seenCols[ck] = struct{}{}
		cols[i] = col.Name
	}

	tokenizer := stmt.Tokenizer
	if tokenizer == "" {
		tokenizer = "words"
	}

	b := BuilderFromCatalog(w.stagedWithSeqs(), w.nextDDLEpoch())
	if err := b.AddTextIndex(TextIndexDef{
		Name:       stmt.Name,
		TableName:  tbl.Name,
		RootPageID: rootPageID,
		Columns:    cols,
		Tokenizer:  tokenizer,
	}); err != nil {
		return nil, err
	}
	built, err := b.Build()
	if err != nil {
		return nil, err
	}
	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		var err error
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.textIndexes[strings.ToLower(stmt.Name)].idx, nil
}

// DropIndex removes a secondary or full-text index from sys_schema and returns its definition.
func (w *WriteCatalog) DropIndex(
	ctx context.Context,
	name string,
	ifExists bool,
) (droppedIdx *IndexDef, droppedText *TextIndexDef, err error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, nil, err
	}
	if name == "" {
		return nil, nil, ErrInvalidArgument
	}
	if idx, owner, ok := w.staged.Index(name); ok {
		if idx.IsPKBacking {
			return nil, nil, fmt.Errorf("%w: cannot drop PK backing index %q directly; drop table %q instead",
				ErrDependency, idx.Name, owner.Name)
		}
		if err := checkDropIndexFKDependency(w.staged, owner, idx); err != nil {
			return nil, nil, err
		}
		dropped := idx.clone()
		b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
		if err := copyCatalogToBuilderWithoutIndex(b, w.stagedWithSeqs(), owner.Name, idx.Name, false); err != nil {
			return nil, nil, err
		}
		built, err := b.Build()
		if err != nil {
			return nil, nil, err
		}
		if err := w.withTxSavepoint(ctx, func() error {
			_, err := w.commitDDL(ctx, built)
			return err
		}); err != nil {
			return nil, nil, err
		}
		return &dropped, nil, nil
	}
	if tidx, owner, ok := w.staged.TextIndex(name); ok {
		dropped := tidx.clone()
		b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
		if err := copyCatalogToBuilderWithoutIndex(b, w.stagedWithSeqs(), owner.Name, tidx.Name, true); err != nil {
			return nil, nil, err
		}
		built, err := b.Build()
		if err != nil {
			return nil, nil, err
		}
		if err := w.withTxSavepoint(ctx, func() error {
			_, err := w.commitDDL(ctx, built)
			return err
		}); err != nil {
			return nil, nil, err
		}
		return nil, &dropped, nil
	}
	if ifExists {
		return nil, nil, nil
	}
	return nil, nil, fmt.Errorf("%w: index %q", ErrNotFound, name)
}

func checkDropIndexFKDependency(cat *Catalog, owner *TableDef, dropped *IndexDef) error {
	if !dropped.Unique || len(dropped.Keys) != 1 || dropped.Keys[0].Expr != nil || dropped.Keys[0].ExprText != "" {
		return nil
	}
	targetCol := dropped.Keys[0].ColumnName
	if len(dropped.Keys[0].Segments) == 1 {
		targetCol = dropped.Keys[0].Segments[0]
	} else if len(dropped.Keys[0].Segments) > 1 {
		return nil
	}
	// Check whether any FK references (owner.Name, targetCol) and would lose uniqueness.
	hasFK := false
	for _, tbl := range cat.Tables() {
		for _, fk := range tbl.ForeignKeys {
			if strings.EqualFold(fk.ReferencedTable, owner.Name) &&
				strings.EqualFold(fk.ReferencedColumn, targetCol) {
				hasFK = true
				break
			}
		}
		if hasFK {
			break
		}
	}
	if !hasFK {
		return nil
	}
	if len(owner.PKColumns) == 1 && strings.EqualFold(owner.PKColumns[0], targetCol) {
		return nil
	}
	for _, idx := range owner.Indexes {
		if strings.EqualFold(idx.Name, dropped.Name) || !idx.Unique || len(idx.Keys) != 1 {
			continue
		}
		k := idx.Keys[0]
		if k.Expr == nil && k.ExprText == "" && len(k.Segments) == 1 && strings.EqualFold(k.Segments[0], targetCol) {
			return nil
		}
	}
	return fmt.Errorf("%w: index %q enforces uniqueness for a foreign key on %s.%s",
		ErrDependency, dropped.Name, owner.Name, targetCol)
}

func copyCatalogToBuilderWithoutIndex(
	b *Builder,
	cat *Catalog,
	ownerName, idxName string,
	isText bool,
) error {
	return copyCatalogToBuilder(b, cat, catalogCopyOpts{
		mapTable: func(ct *TableDef) error {
			if !strings.EqualFold(ct.Name, ownerName) {
				return nil
			}
			if isText {
				ct.TextIndexes = slices.DeleteFunc(ct.TextIndexes, func(ti TextIndexDef) bool {
					return strings.EqualFold(ti.Name, idxName)
				})
				return nil
			}
			var droppedIdx *IndexDef
			ct.Indexes = slices.DeleteFunc(ct.Indexes, func(idx IndexDef) bool {
				if strings.EqualFold(idx.Name, idxName) {
					cp := idx
					droppedIdx = &cp
					return true
				}
				return false
			})
			if droppedIdx != nil && droppedIdx.Unique && len(droppedIdx.Keys) == 1 &&
				droppedIdx.Keys[0].Expr == nil && len(droppedIdx.Keys[0].Segments) == 1 {
				colName := droppedIdx.Keys[0].Segments[0]
				stillUnique := false
				for _, rem := range ct.Indexes {
					if rem.Unique && len(rem.Keys) == 1 && rem.Keys[0].Expr == nil &&
						len(rem.Keys[0].Segments) == 1 && strings.EqualFold(rem.Keys[0].Segments[0], colName) {
						stillUnique = true
						break
					}
				}
				if !stillUnique {
					for i := range ct.Columns {
						if strings.EqualFold(ct.Columns[i].Name, colName) {
							ct.Columns[i].Unique = false
						}
					}
				}
			}
			return nil
		},
	})
}

// CreateView validates and creates or replaces a persistent PRQL view.
func (w *WriteCatalog) CreateView(ctx context.Context, stmt *prql.CreateViewStmt) (*ViewDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if stmt.OrReplace && stmt.IfNotExists {
		return nil, fmt.Errorf("%w: or_replace and if_not_exists are mutually exclusive", ErrInvalidSchema)
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	if _, isTbl := w.staged.Table(stmt.Name); isTbl {
		return nil, fmt.Errorf("%w: view %q collides with table", ErrAlreadyExists, stmt.Name)
	}
	if existing, exists := w.staged.View(stmt.Name); exists {
		if stmt.IfNotExists {
			return existing, nil
		}
		if !stmt.OrReplace {
			return nil, fmt.Errorf("%w: duplicate view %q", ErrAlreadyExists, stmt.Name)
		}
	}
	if stmt.CanonicalQuery == "" {
		return nil, fmt.Errorf("%w: view %q requires CanonicalQuery", ErrInvalidSchema, stmt.Name)
	}

	// Compile against a view provider excluding stmt.Name so direct self-cycles fail immediately.
	compileProvider := catalogWithoutView(w.staged, stmt.Name)
	ddlSrc := fmt.Sprintf("create view %s = (%s)", prql.FormatIdent(stmt.Name), stmt.CanonicalQuery)
	stmts, err := prql.Compile(ddlSrc, compileProvider)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid view %q: %w", ErrInvalidSchema, stmt.Name, err)
	}
	if len(stmts) != 1 {
		return nil, fmt.Errorf("%w: view %q compiled to %d statements", ErrInvalidSchema, stmt.Name, len(stmts))
	}
	cv, ok := stmts[0].(*prql.CreateViewStmt)
	if !ok || cv.Pipeline == nil {
		return nil, fmt.Errorf("%w: view %q did not lower to CreateViewStmt", ErrInvalidSchema, stmt.Name)
	}
	refs := collectPipelineRefs(cv.Pipeline)
	if hasViewCycle(w.staged, stmt.Name, refs) {
		return nil, fmt.Errorf("%w: cyclic view definition involving %q", ErrInvalidSchema, stmt.Name)
	}

	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	newView := ViewDef{
		Name:           cv.Name,
		CanonicalQuery: cv.CanonicalQuery,
	}
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{
		replaceView: &newView,
	}); err != nil {
		return nil, err
	}
	built, err := b.Build()
	if err != nil {
		return nil, err
	}
	var committed *Catalog
	if err := w.withTxSavepoint(ctx, func() error {
		var err error
		committed, err = w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return committed.views[strings.ToLower(stmt.Name)], nil
}

// DropView removes an unreferenced view from sys_schema.
func (w *WriteCatalog) DropView(ctx context.Context, name string, ifExists bool) error {
	if err := w.checkActive(ctx); err != nil {
		return err
	}
	if name == "" {
		return ErrInvalidArgument
	}
	v, ok := w.staged.View(name)
	if !ok {
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: view %q", ErrNotFound, name)
	}
	for _, other := range w.staged.Views() {
		if strings.EqualFold(other.Name, v.Name) {
			continue
		}
		if slices.ContainsFunc(other.ReferencedObjects, func(r string) bool { return strings.EqualFold(r, v.Name) }) {
			return fmt.Errorf("%w: view %q is referenced by view %q", ErrDependency, v.Name, other.Name)
		}
	}

	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{skipView: v.Name}); err != nil {
		return err
	}
	built, err := b.Build()
	if err != nil {
		return err
	}
	return w.withTxSavepoint(ctx, func() error {
		_, err := w.commitDDL(ctx, built)
		return err
	})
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

// HasDirtySequences reports whether any table has an unflushed staged sequence watermark.
func (w *WriteCatalog) HasDirtySequences() bool {
	if w == nil || len(w.seqs) == 0 {
		return false
	}
	for _, entry := range w.seqs {
		if entry.dirty {
			return true
		}
	}
	return false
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
	return out
}

// -----------------------------------------------------------------------------
// Validation, Purity & Dependency Helpers
// -----------------------------------------------------------------------------

type catalogCopyOpts struct {
	skipEnum     string
	skipType     string
	skipTable    string
	skipView     string
	skipAllViews bool
	replaceView  *ViewDef
	mapTable     func(*TableDef) error
}

func copyCatalogToBuilder(b *Builder, cat *Catalog, opts catalogCopyOpts) error {
	for _, e := range cat.Enums() {
		if opts.skipEnum != "" && strings.EqualFold(e.Name, opts.skipEnum) {
			continue
		}
		if err := b.AddEnum(*e); err != nil {
			return err
		}
	}
	for _, d := range cat.Types() {
		if opts.skipType != "" && strings.EqualFold(d.Name, opts.skipType) {
			continue
		}
		if err := b.AddType(*d); err != nil {
			return err
		}
	}
	for _, tbl := range cat.Tables() {
		if opts.skipTable != "" && strings.EqualFold(tbl.Name, opts.skipTable) {
			continue
		}
		ct := tbl.clone()
		if opts.mapTable != nil {
			if err := opts.mapTable(ct); err != nil {
				return err
			}
		}
		if err := b.AddTable(*ct); err != nil {
			return err
		}
	}
	replaced := false
	if !opts.skipAllViews {
		for _, v := range cat.Views() {
			if opts.skipView != "" && strings.EqualFold(v.Name, opts.skipView) {
				continue
			}
			if opts.replaceView != nil && strings.EqualFold(v.Name, opts.replaceView.Name) {
				if err := b.AddView(*opts.replaceView); err != nil {
					return err
				}
				replaced = true
				continue
			}
			if err := b.AddView(*v); err != nil {
				return err
			}
		}
	}
	if opts.replaceView != nil && !replaced {
		if err := b.AddView(*opts.replaceView); err != nil {
			return err
		}
	}
	return nil
}

type probeSchemaProvider struct {
	base        *Catalog
	overrideTbl *TableDef
	omitView    string
}

func (p *probeSchemaProvider) Schema(name string) ([]prql.Column, error) {
	if p.overrideTbl != nil && strings.EqualFold(name, p.overrideTbl.Name) {
		return p.base.tablePRQLColumns(p.overrideTbl), nil
	}
	if p.omitView != "" && strings.EqualFold(name, p.omitView) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return p.base.Schema(name)
}

func (p *probeSchemaProvider) UniqueConstraints(table string) ([][]string, bool) {
	return p.base.UniqueConstraints(table)
}

func (p *probeSchemaProvider) Enum(name string) (prql.EnumType, bool) {
	return p.base.Enum(name)
}

func (p *probeSchemaProvider) Composite(name string) ([]prql.Column, bool) {
	return p.base.Composite(name)
}

func catalogWithoutView(cat *Catalog, viewName string) prql.SchemaProvider {
	return &probeSchemaProvider{base: cat, omitView: viewName}
}

func hasViewCycle(cat *Catalog, newViewName string, newRefs []string) bool {
	visited := make(map[string]bool)
	var dfs func(name string) bool
	dfs = func(name string) bool {
		k := strings.ToLower(name)
		if strings.EqualFold(name, newViewName) {
			return true
		}
		if visited[k] {
			return false
		}
		visited[k] = true
		v, ok := cat.View(name)
		if !ok {
			return false
		}
		return slices.ContainsFunc(v.ReferencedObjects, dfs)
	}
	return slices.ContainsFunc(newRefs, dfs)
}

func validateForeignKeyDef(cat *Catalog, srcTbl *TableDef, fk ForeignKeyDef) error {
	switch fk.OnDelete {
	case "", "cascade", "restrict", "set null", "no action":
	default:
		return fmt.Errorf("%w: invalid ON DELETE action %q on %s.%s",
			ErrInvalidSchema, fk.OnDelete, srcTbl.Name, fk.ColumnName)
	}
	srcCol, _, ok := srcTbl.Column(fk.ColumnName)
	if !ok {
		return fmt.Errorf("%w: foreign key column %s.%s not found", ErrInvalidSchema, srcTbl.Name, fk.ColumnName)
	}
	if fk.OnDelete == "set null" && !srcCol.Nullable {
		return fmt.Errorf("%w: ON DELETE SET NULL on non-nullable column %s.%s",
			ErrInvalidSchema, srcTbl.Name, fk.ColumnName)
	}

	var refTbl *TableDef
	if strings.EqualFold(fk.ReferencedTable, srcTbl.Name) {
		refTbl = srcTbl
	} else {
		var exists bool
		refTbl, exists = cat.Table(fk.ReferencedTable)
		if !exists {
			return fmt.Errorf("%w: foreign key %s.%s references unknown table %q",
				ErrInvalidSchema, srcTbl.Name, fk.ColumnName, fk.ReferencedTable)
		}
	}
	refCol, _, ok := refTbl.Column(fk.ReferencedColumn)
	if !ok {
		return fmt.Errorf("%w: foreign key %s.%s references unknown column %s.%s",
			ErrInvalidSchema, srcTbl.Name, fk.ColumnName, refTbl.Name, fk.ReferencedColumn)
	}
	if srcCol.Type != refCol.Type || !strings.EqualFold(srcCol.TypeName, refCol.TypeName) {
		return fmt.Errorf("%w: foreign key %s.%s (%s) type mismatches %s.%s (%s)",
			ErrInvalidSchema, srcTbl.Name, srcCol.Name, srcCol.TypeName, refTbl.Name, refCol.Name, refCol.TypeName)
	}
	if !isUniqueSingleColumn(refTbl, refCol.Name) {
		return fmt.Errorf("%w: foreign key %s.%s target %s.%s must be primary key or unique",
			ErrInvalidSchema, srcTbl.Name, srcCol.Name, refTbl.Name, refCol.Name)
	}
	return nil
}

func isUniqueSingleColumn(tbl *TableDef, colName string) bool {
	if len(tbl.PKColumns) == 1 && strings.EqualFold(tbl.PKColumns[0], colName) {
		return true
	}
	col, _, ok := tbl.Column(colName)
	if !ok {
		return false
	}
	if col.Unique {
		return true
	}
	for _, idx := range tbl.Indexes {
		if !idx.Unique || len(idx.Keys) != 1 {
			continue
		}
		k := idx.Keys[0]
		if k.Expr == nil && k.ExprText == "" && len(k.Segments) == 1 && strings.EqualFold(k.Segments[0], colName) {
			return true
		}
	}
	return false
}

func validateTableChecksPurity(cat *Catalog, tbl *TableDef) error {
	probe := &probeSchemaProvider{base: cat, overrideTbl: tbl}
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		if col.CheckText == "" {
			continue
		}
		norm, err := validateProbeCheckExpr(probe, cat, tbl, i)
		if err != nil {
			return fmt.Errorf("%w: %s.%s check: %w", ErrInvalidSchema, tbl.Name, col.Name, err)
		}
		col.CheckText = norm
		if col.CheckName == "" {
			col.CheckName = fmt.Sprintf("chk_%s_%s", tbl.Name, col.Name)
		}
	}
	return nil
}

func validateProbeCheckExpr(
	probe prql.SchemaProvider,
	cat *Catalog,
	tbl *TableDef,
	targetIdx int,
) (string, error) {
	col := tbl.Columns[targetIdx]
	// 1. Validate & normalize via create table probe.
	var b strings.Builder
	b.WriteString("create table __chk_probe { ")
	for i, c := range tbl.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		typeName := c.TypeName
		if typeName == "" {
			typeName = c.Type.String()
		}
		b.WriteString(prql.FormatIdent(c.Name))
		b.WriteString(" = ")
		b.WriteString(prql.FormatIdent(typeName))
		if i == targetIdx {
			b.WriteString(" check (")
			b.WriteString(col.CheckText)
			b.WriteByte(')')
		}
	}
	b.WriteString(" }")
	stmts, err := prql.Compile(b.String(), cat)
	if err != nil {
		return "", fmt.Errorf("invalid check expression %q: %w", col.CheckText, err)
	}
	if len(stmts) != 1 {
		return "", fmt.Errorf("invalid check expression %q", col.CheckText)
	}
	ct, ok := stmts[0].(*prql.CreateTableStmt)
	if !ok || targetIdx >= len(ct.Columns) {
		return "", fmt.Errorf("invalid check expression %q", col.CheckText)
	}
	norm := ct.Columns[targetIdx].CheckText

	// 2. Compile as a filter predicate against probe to enforce purity (no aggregates/windows/subqueries/params).
	filterSrc := fmt.Sprintf("from %s | filter (%s)", prql.FormatIdent(tbl.Name), norm)
	pl, err := prql.CompileQuery(filterSrc, probe)
	if err != nil {
		return "", fmt.Errorf("invalid check expression %q: %w", col.CheckText, err)
	}
	if len(pl.Transforms) != 1 {
		return "", fmt.Errorf("invalid check expression %q", col.CheckText)
	}
	flt, ok := pl.Transforms[0].(*prql.Filter)
	if !ok || flt.Predicate == nil {
		return "", fmt.Errorf("invalid check expression %q", col.CheckText)
	}
	if err := validateExprPurity(flt.Predicate, true, true); err != nil {
		return "", err
	}
	return norm, nil
}

var disallowedPureExprFuncs = map[string]struct{}{
	"std.min":            {},
	"std.max":            {},
	"std.sum":            {},
	"std.average":        {},
	"std.stddev":         {},
	"std.all":            {},
	"std.any":            {},
	"std.concat_array":   {},
	"std.count":          {},
	"std.count_distinct": {},
	"std.lag":            {},
	"std.lead":           {},
	"std.first":          {},
	"std.last":           {},
	"std.rank":           {},
	"std.rank_dense":     {},
	"std.row_number":     {},
	"std.from":           {},
	"std.select":         {},
	"std.filter":         {},
	"std.derive":         {},
	"std.sort":           {},
	"std.take":           {},
	"std.join":           {},
	"std.aggregate":      {},
	"std.group":          {},
	"std.window":         {},
	"std.append":         {},
	"std.remove":         {},
	"std.intersect":      {},
	"std.loop":           {},
	"std.search":         {},
	"std.from_text":      {},
	"std.from_csv":       {},
}

func validateExprPurity(expr prql.Expr, allowColumns, allowNonDet bool) error {
	var err error
	walkExpr(expr, func(node prql.Expr) bool {
		switch ex := node.(type) {
		case *prql.Param:
			err = errors.New("expression cannot contain bound parameters")
			return false
		case *prql.RowRef, *prql.ExcludedRef:
			err = errors.New("expression cannot reference whole rows")
			return false
		case *prql.ColumnRef:
			if !allowColumns {
				err = errors.New("expression cannot reference columns")
				return false
			}
		case *prql.Call:
			if _, bad := disallowedPureExprFuncs[ex.Func]; bad {
				err = fmt.Errorf("expression cannot contain aggregate, window, or transform function %q", ex.Func)
				return false
			}
			if !allowNonDet && ex.Func == "std.date.now" {
				err = errors.New("expression must be deterministic (cannot use date.now)")
				return false
			}
		}
		return true
	})
	return err
}

func walkExpr(expr prql.Expr, visit func(prql.Expr) bool) {
	if expr == nil || !visit(expr) {
		return
	}
	switch ex := expr.(type) {
	case *prql.Unary:
		walkExpr(ex.Expr, visit)
	case *prql.Binary:
		walkExpr(ex.Left, visit)
		walkExpr(ex.Right, visit)
	case *prql.IsNull:
		walkExpr(ex.Expr, visit)
	case *prql.Call:
		for _, a := range ex.Args {
			walkExpr(a.Value, visit)
		}
	case *prql.FString:
		for _, p := range ex.Parts {
			walkExpr(p.Expr, visit)
		}
	case *prql.Array:
		for _, it := range ex.Items {
			walkExpr(it, visit)
		}
	case *prql.Tuple:
		for _, f := range ex.Fields {
			walkExpr(f.Value, visit)
		}
	case *prql.Range:
		walkExpr(ex.Start, visit)
		walkExpr(ex.End, visit)
	case *prql.Case:
		for _, br := range ex.Branches {
			walkExpr(br.Condition, visit)
			walkExpr(br.Value, visit)
		}
	}
}

func exprResultType(expr prql.Expr) prql.Type {
	switch ex := expr.(type) {
	case *prql.Literal:
		return ex.Type
	case *prql.BlobLit:
		return ex.Type
	case *prql.ColumnRef:
		return ex.Type
	case *prql.ExcludedRef:
		return ex.Type
	case *prql.Param:
		return ex.Type
	case *prql.Unary:
		return ex.Type
	case *prql.Binary:
		return ex.Type
	case *prql.IsNull:
		return prql.TypeBool
	case *prql.Call:
		return ex.Type
	case *prql.FString:
		return ex.Type
	case *prql.Array:
		return ex.Type
	case *prql.Tuple:
		return ex.Type
	case *prql.Range:
		return ex.Type
	case *prql.RowRef:
		return ex.Type
	case *prql.EnumRef:
		return ex.Type
	case *prql.Case:
		return ex.Type
	default:
		return prql.TypeUnknown
	}
}

func exprReferencesEnum(expr prql.Expr, e *EnumDef) bool {
	found := false
	walkExpr(expr, func(node prql.Expr) bool {
		if er, ok := node.(*prql.EnumRef); ok {
			if er.EnumID == e.ID || strings.EqualFold(er.TypeName, e.Name) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func checkExprReferencesEnum(cat *Catalog, tbl *TableDef, checkText string, e *EnumDef) bool {
	filterSrc := fmt.Sprintf("from %s | filter (%s)", prql.FormatIdent(tbl.Name), checkText)
	pl, err := prql.CompileQuery(filterSrc, cat)
	if err != nil || len(pl.Transforms) != 1 {
		return false
	}
	flt, ok := pl.Transforms[0].(*prql.Filter)
	if !ok {
		return false
	}
	return exprReferencesEnum(flt.Predicate, e)
}

func viewReferencesEnum(cat *Catalog, v *ViewDef, e *EnumDef) bool {
	for _, col := range v.Columns {
		if col.Type == prql.TypeEnum && (col.EnumID == e.ID || strings.EqualFold(col.TypeName, e.Name)) {
			return true
		}
	}
	pl, err := prql.CompileQuery(v.CanonicalQuery, cat)
	if err != nil {
		return false
	}
	return pipelineReferencesEnum(pl, e)
}

func pipelineReferencesEnum(pl *prql.Pipeline, e *EnumDef) bool {
	if pl == nil {
		return false
	}
	if pipelineReferencesEnum(pl.Subquery, e) {
		return true
	}
	if pl.Relation != nil {
		for _, row := range pl.Relation.Rows {
			if slices.ContainsFunc(row, func(cell prql.Expr) bool { return exprReferencesEnum(cell, e) }) {
				return true
			}
		}
	}
	for _, tr := range pl.Transforms {
		switch x := tr.(type) {
		case *prql.Filter:
			if exprReferencesEnum(x.Predicate, e) {
				return true
			}
		case *prql.Select:
			if slices.ContainsFunc(x.Fields, func(f prql.Expr) bool { return exprReferencesEnum(f, e) }) {
				return true
			}
		case *prql.Derive:
			if slices.ContainsFunc(x.Assignments, func(a prql.Assignment) bool {
				return exprReferencesEnum(a.Value, e)
			}) {
				return true
			}
		case *prql.Aggregate:
			if slices.ContainsFunc(x.Assignments, func(a prql.Assignment) bool {
				return exprReferencesEnum(a.Value, e)
			}) {
				return true
			}
		case *prql.Group:
			if slices.ContainsFunc(x.Keys, func(a prql.Assignment) bool {
				return exprReferencesEnum(a.Value, e)
			}) {
				return true
			}
			if x.Body != nil && transformReferencesEnum(x.Body, e) {
				return true
			}
		case *prql.Window:
			if slices.ContainsFunc(x.Assignments, func(a prql.Assignment) bool {
				return exprReferencesEnum(a.Value, e)
			}) || slices.ContainsFunc(x.Order, func(sf prql.SortField) bool {
				return exprReferencesEnum(sf.Expr, e)
			}) {
				return true
			}
		case *prql.Sort:
			if slices.ContainsFunc(x.Fields, func(sf prql.SortField) bool {
				return exprReferencesEnum(sf.Expr, e)
			}) {
				return true
			}
		case *prql.SearchTransform:
			if exprReferencesEnum(x.Query, e) {
				return true
			}
		case *prql.Join:
			if exprReferencesEnum(x.On, e) || pipelineReferencesEnum(x.Relation, e) {
				return true
			}
		case *prql.SetOp:
			if pipelineReferencesEnum(x.Relation, e) {
				return true
			}
		}
	}
	return false
}

func transformReferencesEnum(tr prql.Transform, e *EnumDef) bool {
	switch x := tr.(type) {
	case *prql.Aggregate:
		return slices.ContainsFunc(x.Assignments, func(a prql.Assignment) bool {
			return exprReferencesEnum(a.Value, e)
		})
	case *prql.Window:
		return slices.ContainsFunc(x.Assignments, func(a prql.Assignment) bool {
			return exprReferencesEnum(a.Value, e)
		})
	default:
		return false
	}
}

func checkExprReferencesCol(cat *Catalog, tbl *TableDef, checkText, colName string, colIdx int) bool {
	filterSrc := fmt.Sprintf("from %s | filter (%s)", prql.FormatIdent(tbl.Name), checkText)
	pl, err := prql.CompileQuery(filterSrc, cat)
	if err != nil || len(pl.Transforms) != 1 {
		return false
	}
	flt, ok := pl.Transforms[0].(*prql.Filter)
	if !ok {
		return false
	}
	return exprReferencesCol(flt.Predicate, colName, colIdx)
}

func indexReferencesCol(cat *Catalog, tbl *TableDef, idx IndexDef, colName string, colIdx int) bool {
	for _, inc := range idx.Include {
		if strings.EqualFold(inc, colName) {
			return true
		}
	}
	for _, k := range idx.Keys {
		if k.Expr != nil {
			if exprReferencesCol(k.Expr, colName, colIdx) {
				return true
			}
			continue
		}
		if k.ExprText != "" {
			if compiled, _, err := compileIndexKeyExpr(cat, tbl, k.ExprText); err == nil {
				if exprReferencesCol(compiled, colName, colIdx) {
					return true
				}
			}
			continue
		}
		if len(k.Segments) > 0 && strings.EqualFold(k.Segments[0], colName) {
			return true
		}
		if strings.EqualFold(k.ColumnName, colName) {
			return true
		}
	}
	return false
}

func exprReferencesCol(expr prql.Expr, colName string, colIdx int) bool {
	found := false
	walkExpr(expr, func(node prql.Expr) bool {
		if cr, ok := node.(*prql.ColumnRef); ok {
			if cr.Index == colIdx ||
				(len(cr.Segments) > 0 && strings.EqualFold(cr.Segments[0], colName)) ||
				strings.EqualFold(cr.Name, colName) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}
