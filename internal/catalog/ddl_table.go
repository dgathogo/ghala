package catalog

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// CreateTable validates and creates a new table and its backing B+Trees in sys_schema.
func (w *WriteCatalog) CreateTable(ctx context.Context, stmt *ir.CreateTableStmt) (*TableDef, error) {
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

func (w *WriteCatalog) prepareNewTableDef(stmt *ir.CreateTableStmt) (TableDef, error) {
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
			if lit, isLit := cols[idx].DefaultExpr.(*ir.Literal); isLit &&
				(lit.Type == ir.TypeNull || lit.Value == nil) {
				return TableDef{}, fmt.Errorf("%w: non-nullable column %s.%s cannot default to null",
					ErrInvalidSchema, stmt.Name, cols[idx].Name)
			}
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
		clusteredPK = cols[idx].Type == ir.TypeInt
	}

	tbl := TableDef{
		Name:        stmt.Name,
		RootPageID:  page.ID(1), // placeholder until B+Tree allocation inside savepoint
		ClusteredPK: clusteredPK,
		PKColumns:   pkCols,
		Columns:     cols,
		ForeignKeys: fks,
		maxColumnID: uint32(len(cols)),
	}

	if err := validateTableChecksPurity(w.staged, &tbl); err != nil {
		return TableDef{}, err
	}
	for i := range tbl.ForeignKeys {
		if err := validateForeignKeyDef(w.staged, &tbl, &tbl.ForeignKeys[i], false); err != nil {
			return TableDef{}, err
		}
	}
	return tbl, nil
}

func (w *WriteCatalog) prepareColumnDef(
	tableName string,
	colID uint32,
	c ir.ColumnDef,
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
	var defExpr ir.Expr
	hasDef := c.Default != nil
	if hasDef {
		defText, err = ir.FormatExpr(c.Default)
		if err != nil {
			return ColumnDef{}, nil, fmt.Errorf("%w: %s.%s default: %w", ErrInvalidSchema, tableName, c.Name, err)
		}
		defExpr, err = compileDefaultExpr(w.staged, typ, typeName, defText)
		if err != nil {
			return ColumnDef{}, nil, fmt.Errorf("%w: %s.%s: %w", ErrInvalidSchema, tableName, c.Name, err)
		}
		if err := validateExprPurity(defExpr, false, true); err != nil {
			return ColumnDef{}, nil, fmt.Errorf("%w: %s.%s default: %w", ErrInvalidSchema, tableName, c.Name, err)
		}
		if !nullable {
			if lit, isLit := defExpr.(*ir.Literal); isLit && (lit.Type == ir.TypeNull || lit.Value == nil) {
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
	var hash string
	capWithSuffix := func(tail string) string {
		cand := base + tail
		if len(cand) <= maxIdentBytes {
			return cand
		}
		if hash == "" {
			h := fnv.New32a()
			_, _ = h.Write([]byte(base))
			hash = fmt.Sprintf("%08x", h.Sum32())
		}
		fullTail := "_" + hash + tail
		return truncateUTF8(base, maxIdentBytes-len(fullTail)) + fullTail
	}
	candidate := capWithSuffix("")
	for suffix := 2; ; suffix++ {
		key := strings.ToLower(candidate)
		if _, dup := used[key]; !dup {
			used[key] = struct{}{}
			return candidate
		}
		candidate = capWithSuffix(fmt.Sprintf("_%d", suffix))
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// AddColumn appends a column with a pre-evaluated InitialDefault to an existing table.
func (w *WriteCatalog) AddColumn(
	ctx context.Context,
	table string,
	colStmt *ir.ColumnDef,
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
		lastFK := &updatedTbl.ForeignKeys[len(updatedTbl.ForeignKeys)-1]
		if err := validateForeignKeyDef(w.staged, updatedTbl, lastFK, false); err != nil {
			return nil, err
		}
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
	for _, v := range w.staged.Views() {
		if slices.ContainsFunc(v.ReferencedObjects, func(r string) bool { return strings.EqualFold(r, tbl.Name) }) {
			for _, vc := range v.Columns {
				if strings.EqualFold(vc.Name, col.Name) {
					return ColumnDef{}, nil, fmt.Errorf("%w: column %s.%s is exposed by view %q",
						ErrDependency, tbl.Name, col.Name, v.Name)
				}
			}
		}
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
		ddlSrc := fmt.Sprintf("create view %s = (%s)", ir.FormatIdent(v.Name), v.CanonicalQuery)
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
	dropped := tbl.clone()
	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{skipTable: tbl.Name}); err != nil {
		return nil, err
	}
	built, err := b.Build()
	if err != nil {
		return nil, fmt.Errorf("%w: table %q is still referenced: %w", ErrDependency, tbl.Name, err)
	}
	if err := w.withTxSavepoint(ctx, func() error {
		_, err := w.commitDDL(ctx, built)
		return err
	}); err != nil {
		return nil, err
	}
	return dropped, nil
}
