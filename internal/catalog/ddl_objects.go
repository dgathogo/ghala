package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
)

// CreateEnum validates and creates a new enum type in sys_schema.
func (w *WriteCatalog) CreateEnum(ctx context.Context, stmt *ir.CreateEnumStmt) (*EnumDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	if isBuiltinPrimitiveTypeName(stmt.Name) {
		return nil, fmt.Errorf("%w: enum name %q shadows a built-in type", ErrInvalidSchema, stmt.Name)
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
	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	if err := copyCatalogToBuilder(b, w.stagedWithSeqs(), catalogCopyOpts{
		skipEnum: e.Name,
		mapTable: func(ct *TableDef) error {
			for i := range ct.Columns {
				if ct.Columns[i].HasDefault {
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

// CreateType validates and creates a new composite type in sys_schema.
func (w *WriteCatalog) CreateType(ctx context.Context, stmt *ir.CreateTypeStmt) (*CompositeDef, error) {
	if err := w.checkActive(ctx); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, ErrInvalidArgument
	}
	if err := checkValidObjectName(stmt.Name); err != nil {
		return nil, err
	}
	if isBuiltinPrimitiveTypeName(stmt.Name) {
		return nil, fmt.Errorf("%w: type name %q shadows a built-in type", ErrInvalidSchema, stmt.Name)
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
			if errors.Is(err, ErrInvalidSchema) {
				return nil, fmt.Errorf("type %q field %q: %w", stmt.Name, f.Name, err)
			}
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

// CreateIndex validates and creates a secondary or unique B+Tree index.
func (w *WriteCatalog) CreateIndex(ctx context.Context, stmt *ir.CreateIndexStmt) (*IndexDef, error) {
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

	if len(stmt.Keys) == 0 || len(stmt.Keys) > prql.MaxIndexKeys {
		return nil, fmt.Errorf("%w: index %q key count %d", ErrInvalidSchema, stmt.Name, len(stmt.Keys))
	}
	keys := make([]IndexKeyDef, len(stmt.Keys))
	for i, k := range stmt.Keys {
		keys[i] = IndexKeyDef{
			ColumnName: k.Column,
			Segments:   slices.Clone(k.Segments),
			ExprText:   k.ExprText,
			Expr:       k.Expr,
		}
		if keys[i].Expr != nil {
			if keys[i].ExprText == "" {
				var ferr error
				keys[i].ExprText, ferr = ir.FormatExpr(keys[i].Expr)
				if ferr != nil {
					return nil, fmt.Errorf("%w: index %q expression key: %w", ErrInvalidSchema, stmt.Name, ferr)
				}
			}
			keys[i].Expr = nil
		}
	}
	if len(stmt.Include) > prql.MaxColumns {
		return nil, fmt.Errorf("%w: too many include columns on index %q", ErrInvalidSchema, stmt.Name)
	}
	probeIdx := IndexDef{
		Name:      stmt.Name,
		TableName: tbl.Name,
		Unique:    stmt.Unique,
		Keys:      keys,
		Include:   slices.Clone(stmt.Include),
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

// CreateTextIndex validates and registers a full-text index with the supplied root page ID.
func (w *WriteCatalog) CreateTextIndex(
	ctx context.Context,
	stmt *ir.CreateIndexStmt,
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

	cols := make([]string, len(stmt.Keys))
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
		if col.Type != ir.TypeText {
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
func (w *WriteCatalog) CreateView(ctx context.Context, stmt *ir.CreateViewStmt) (*ViewDef, error) {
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

	b := NewBuilder(w.nextDDLEpoch(), w.staged.SchemaRootPageID())
	newView := ViewDef{
		Name:           stmt.Name,
		CanonicalQuery: stmt.CanonicalQuery,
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
