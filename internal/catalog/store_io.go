package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
)

type scannedSysRows struct {
	enums       []sysEnumRow
	types       []sysTypeRow
	tables      []sysTableRow
	metas       map[string]sysTableMeta
	indexes     []sysIndexRow
	textIndexes []sysTextIndexRow
	views       []sysViewRow
	seqs        []sysSequenceRow
	sysKeys     map[sysObjKey]int64
	maxSysKey   int64
}

func scanSysSchema(ctx context.Context, r pager.PageReader, root page.ID) (*scannedSysRows, error) {
	sysTbl := btree.Table{Root: root}
	cur, err := sysTbl.OpenCursor(ctx, r)
	if err != nil {
		return nil, wrapCatalogErr(ctx, err)
	}
	defer func() { _ = cur.Close() }()

	res := &scannedSysRows{
		metas:   make(map[string]sysTableMeta),
		sysKeys: make(map[sysObjKey]int64),
	}

	ok, err := cur.First(ctx)
	if err != nil {
		return nil, wrapCatalogErr(ctx, err)
	}
	for ok {
		key := cur.Key()
		if key > res.maxSysKey {
			res.maxSysKey = key
		}
		val, err := cur.Value(ctx)
		if err != nil {
			return nil, wrapCatalogErr(ctx, err)
		}
		row, err := decodeSysRow(val)
		if err != nil {
			return nil, err
		}
		name := row.objectName()
		if name == "" {
			return nil, ErrCorruptCatalog
		}
		objKey := sysObjKey{kind: row.kind, name: strings.ToLower(name)}
		if _, dup := res.sysKeys[objKey]; dup {
			return nil, ErrCorruptCatalog
		}
		res.sysKeys[objKey] = key

		switch row.kind {
		case KindEnum:
			res.enums = append(res.enums, row.enum)
		case KindType:
			res.types = append(res.types, row.typ)
		case KindTable:
			res.tables = append(res.tables, row.tbl)
		case KindTableMeta:
			res.metas[strings.ToLower(row.meta.tableName)] = row.meta
		case KindIndex:
			res.indexes = append(res.indexes, row.idx)
		case KindTextIndex:
			res.textIndexes = append(res.textIndexes, row.tidx)
		case KindView:
			res.views = append(res.views, row.view)
		case KindSequence:
			res.seqs = append(res.seqs, row.seq)
		}

		ok, err = cur.Next(ctx)
		if err != nil {
			return nil, wrapCatalogErr(ctx, err)
		}
	}
	if err := cur.Close(); err != nil {
		return nil, wrapCatalogErr(ctx, err)
	}
	return res, nil
}

// LoadCatalogFromReader reloads an immutable *Catalog from r's MVCC snapshot.
func LoadCatalogFromReader(ctx context.Context, r pager.PageReader) (*Catalog, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if r == nil {
		return nil, ErrInvalidArgument
	}
	sb := r.Superblock()
	if sb.SchemaRootPageID == page.SuperblockPageID {
		return NewEmptyCatalog(sb.SchemaEpoch, 0), nil
	}
	totalPages := r.TotalPages()
	if uint32(sb.SchemaRootPageID) >= totalPages {
		return nil, ErrCorruptCatalog
	}

	scanned, err := scanSysSchema(ctx, r, sb.SchemaRootPageID)
	if err != nil {
		return nil, err
	}

	b := NewBuilder(sb.SchemaEpoch, sb.SchemaRootPageID)
	cat := NewEmptyCatalog(sb.SchemaEpoch, sb.SchemaRootPageID)

	seenRoots := make(map[page.ID]struct{}, len(scanned.tables)+len(scanned.indexes)+len(scanned.textIndexes))
	if err := replayEnums(cat, b, scanned.enums); err != nil {
		return nil, err
	}
	if err := replayComposites(cat, b, scanned.types); err != nil {
		return nil, err
	}
	if err := replayTables(
		cat, b, scanned.tables, scanned.metas, sb.SchemaRootPageID, totalPages, seenRoots,
	); err != nil {
		return nil, err
	}
	if err := replaySequences(b, scanned.seqs); err != nil {
		return nil, err
	}
	if err := replayIndexes(cat, b, scanned.indexes, sb.SchemaRootPageID, totalPages, seenRoots); err != nil {
		return nil, err
	}
	if err := replayTextIndexes(cat, b, scanned.textIndexes, sb.SchemaRootPageID, totalPages, seenRoots); err != nil {
		return nil, err
	}
	if err := replayViews(cat, b, scanned.views); err != nil {
		return nil, err
	}

	built, err := b.Build()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
	}
	built.sysKeys = scanned.sysKeys
	built.maxSysKey = scanned.maxSysKey
	return built, nil
}

func replayEnums(cat *Catalog, b *Builder, rows []sysEnumRow) error {
	for _, r := range rows {
		stmts, err := prql.Compile(r.canonicalDDL, cat)
		if err != nil {
			return fmt.Errorf("%w: enum %q DDL compile failed: %w", ErrCorruptCatalog, r.name, err)
		}
		if len(stmts) != 1 {
			return fmt.Errorf("%w: enum %q DDL produced %d statements", ErrCorruptCatalog, r.name, len(stmts))
		}
		ce, ok := stmts[0].(*ir.CreateEnumStmt)
		if !ok || !strings.EqualFold(ce.Name, r.name) {
			return ErrCorruptCatalog
		}
		def := EnumDef{
			ID:      int(r.enumID),
			Name:    ce.Name,
			Members: ce.Members,
		}
		if err := b.AddEnum(def); err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
		}
	}
	return b.buildEnums(cat)
}

func replayComposites(cat *Catalog, b *Builder, rows []sysTypeRow) error {
	pending := slices.Clone(rows)
	for len(pending) > 0 {
		progressed := false
		var nextPending []sysTypeRow
		for _, r := range pending {
			stmts, err := prql.Compile(r.canonicalDDL, cat)
			if err != nil {
				return fmt.Errorf("%w: type %q DDL compile failed: %w", ErrCorruptCatalog, r.name, err)
			}
			if len(stmts) != 1 {
				return fmt.Errorf("%w: type %q DDL produced %d statements", ErrCorruptCatalog, r.name, len(stmts))
			}
			ct, ok := stmts[0].(*ir.CreateTypeStmt)
			if !ok || !strings.EqualFold(ct.Name, r.name) {
				return ErrCorruptCatalog
			}
			fields := make([]CompositeFieldDef, len(ct.Fields))
			for i, f := range ct.Fields {
				fields[i] = CompositeFieldDef{
					FieldID:  i + 1,
					Name:     f.Name,
					Type:     f.Type,
					TypeName: f.TypeName,
				}
			}
			resolved, ready, err := resolveCompositeDef(cat, CompositeDef{
				Name:   ct.Name,
				Fields: fields,
			})
			if err != nil {
				return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
			}
			if !ready {
				nextPending = append(nextPending, r)
				continue
			}
			key := strings.ToLower(resolved.Name)
			if _, dup := cat.types[key]; dup {
				return ErrCorruptCatalog
			}
			cat.types[key] = resolved
			cat.typeOrder = append(cat.typeOrder, key)
			if err := b.AddType(*resolved); err != nil {
				return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
			}
			progressed = true
		}
		if !progressed {
			return ErrCorruptCatalog
		}
		pending = nextPending
	}
	return nil
}

func validateDataPageID(id, schemaRoot page.ID, totalPages uint32) bool {
	return id != page.SuperblockPageID && id != schemaRoot && uint32(id) < totalPages
}

func replayTables(
	cat *Catalog,
	b *Builder,
	rows []sysTableRow,
	metas map[string]sysTableMeta,
	schemaRoot page.ID,
	totalPages uint32,
	seenRoots map[page.ID]struct{},
) error {
	if len(rows) != len(metas) {
		return ErrCorruptCatalog
	}
	for _, r := range rows {
		meta, ok := metas[strings.ToLower(r.name)]
		if !ok || !validateDataPageID(meta.rootPageID, schemaRoot, totalPages) {
			return ErrCorruptCatalog
		}
		if _, dup := seenRoots[meta.rootPageID]; dup {
			return fmt.Errorf("%w: duplicate root page ID %d", ErrCorruptCatalog, meta.rootPageID)
		}
		seenRoots[meta.rootPageID] = struct{}{}
		stmts, err := prql.Compile(r.canonicalDDL, cat)
		if err != nil {
			return fmt.Errorf("%w: table %q DDL compile failed: %w", ErrCorruptCatalog, r.name, err)
		}
		if len(stmts) != 1 {
			return ErrCorruptCatalog
		}
		ct, ok := stmts[0].(*ir.CreateTableStmt)
		if !ok || !strings.EqualFold(ct.Name, r.name) || len(ct.Columns) != len(meta.cols) {
			return ErrCorruptCatalog
		}

		tbl, err := assembleTableFromDDLAndMeta(cat, ct, meta)
		if err != nil {
			return err
		}
		if err := b.AddTable(tbl); err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
		}
		builtTbl, err := buildValidatedTable(cat, tbl)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
		}
		cat.tables[strings.ToLower(builtTbl.Name)] = builtTbl
		cat.tableOrder = append(cat.tableOrder, strings.ToLower(builtTbl.Name))
	}
	return nil
}

func assembleTableFromDDLAndMeta(
	cat *Catalog,
	ct *ir.CreateTableStmt,
	meta sysTableMeta,
) (TableDef, error) {
	cols := make([]ColumnDef, len(ct.Columns))
	var fks []ForeignKeyDef
	var checks []CheckDef
	var pkCols []string

	pkSet := make(map[string]bool, len(ct.PrimaryKeySegments))
	for _, segs := range ct.PrimaryKeySegments {
		if len(segs) == 1 {
			pkSet[strings.ToLower(segs[0])] = true
		}
	}

	for i, c := range ct.Columns {
		mc := meta.cols[i]
		if c.Name != mc.columnName {
			return TableDef{}, ErrCorruptCatalog
		}
		typ, typeName, enumID, ready, err := resolveTypeRef(cat, c.Type, c.TypeName)
		if err != nil || !ready {
			return TableDef{}, ErrCorruptCatalog
		}
		var defExprText string
		hasDef := c.Default != nil
		if hasDef {
			defExprText, err = ir.FormatExpr(c.Default)
			if err != nil {
				return TableDef{}, ErrCorruptCatalog
			}
		}
		isPK := c.PrimaryKey || pkSet[strings.ToLower(c.Name)]
		colDef := ColumnDef{
			ColumnID:        mc.columnID,
			Name:            c.Name,
			Type:            typ,
			TypeName:        typeName,
			EnumID:          enumID,
			Nullable:        !c.NotNull && !isPK,
			PrimaryKey:      isPK,
			AutoIncrement:   c.AutoIncrement,
			Unique:          c.Unique,
			DefaultExprText: defExprText,
			HasDefault:      hasDef,
			DefaultExpr:     c.Default,
			CheckText:       c.CheckText,
			CheckName:       mc.checkName,
		}
		if mc.hasInitialDefault {
			val, err := decodeInitialDefault(cat, colDef, mc.initialDefaultBytes)
			if err != nil {
				return TableDef{}, fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
			}
			colDef.HasInitialDefault = true
			colDef.InitialDefault = val
		}
		cols[i] = colDef
		if c.PrimaryKey {
			pkCols = append(pkCols, c.Name)
		}
		if c.References != nil {
			fks = append(fks, ForeignKeyDef{
				Name:             fmt.Sprintf("fk_%s_%s", ct.Name, c.Name),
				TableName:        ct.Name,
				ColumnName:       c.Name,
				ReferencedTable:  c.References.Table,
				ReferencedColumn: c.References.Column,
				OnDelete:         strings.ToLower(c.References.OnDelete),
			})
		}
		if c.CheckText != "" {
			chkName := mc.checkName
			if chkName == "" {
				chkName = fmt.Sprintf("chk_%s_%s", ct.Name, c.Name)
			}
			checks = append(checks, CheckDef{
				Name:       chkName,
				TableName:  ct.Name,
				ColumnName: c.Name,
				ExprText:   c.CheckText,
			})
		}
	}

	if len(ct.PrimaryKeySegments) > 0 {
		pkCols = make([]string, len(ct.PrimaryKeySegments))
		for i, segs := range ct.PrimaryKeySegments {
			pkCols[i] = strings.Join(segs, ".")
		}
	}
	expectedClustered := len(pkCols) == 1 && func() bool {
		for _, c := range cols {
			if strings.EqualFold(c.Name, pkCols[0]) {
				return c.Type == ir.TypeInt
			}
		}
		return false
	}()
	if expectedClustered != meta.clusteredPK {
		return TableDef{}, ErrCorruptCatalog
	}

	return TableDef{
		Name:        ct.Name,
		RootPageID:  meta.rootPageID,
		ClusteredPK: meta.clusteredPK,
		PKColumns:   pkCols,
		Columns:     cols,
		ForeignKeys: fks,
		Checks:      checks,
		maxColumnID: meta.maxColumnID,
	}, nil
}

func replaySequences(b *Builder, seqs []sysSequenceRow) error {
	idxByName := make(map[string]int, len(b.tables))
	for i := range b.tables {
		idxByName[strings.ToLower(b.tables[i].Name)] = i
	}
	for _, s := range seqs {
		ti, ok := idxByName[strings.ToLower(s.tableName)]
		if !ok {
			return ErrCorruptCatalog
		}
		tbl := &b.tables[ti]
		if s.sequenceCol != "" {
			found := false
			for _, col := range tbl.Columns {
				if strings.EqualFold(col.Name, s.sequenceCol) && col.AutoIncrement {
					found = true
					break
				}
			}
			if !found {
				return ErrCorruptCatalog
			}
		}
		tbl.SequenceCol = s.sequenceCol
		tbl.SequenceVal = s.sequenceVal
	}
	return nil
}

func replayIndexes(
	cat *Catalog,
	b *Builder,
	rows []sysIndexRow,
	schemaRoot page.ID,
	totalPages uint32,
	seenRoots map[page.ID]struct{},
) error {
	for _, r := range rows {
		if !validateDataPageID(r.rootPageID, schemaRoot, totalPages) {
			return ErrCorruptCatalog
		}
		if _, dup := seenRoots[r.rootPageID]; dup {
			return fmt.Errorf("%w: duplicate root page ID %d", ErrCorruptCatalog, r.rootPageID)
		}
		seenRoots[r.rootPageID] = struct{}{}
		tbl, ok := cat.Table(r.tableName)
		if !ok {
			return ErrCorruptCatalog
		}
		if r.isPKBacking {
			if !r.unique || tbl.ClusteredPK || len(tbl.PKColumns) == 0 || r.canonicalDDL != "" {
				return ErrCorruptCatalog
			}
			keys := make([]IndexKeyDef, len(tbl.PKColumns))
			for i, pk := range tbl.PKColumns {
				keys[i] = IndexKeyDef{ColumnName: pk, Segments: []string{pk}}
			}
			if err := b.AddIndex(IndexDef{
				Name:        r.name,
				TableName:   tbl.Name,
				RootPageID:  r.rootPageID,
				Unique:      true,
				Keys:        keys,
				IsPKBacking: true,
			}); err != nil {
				return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
			}
			continue
		}

		stmts, err := prql.Compile(r.canonicalDDL, cat)
		if err != nil {
			return fmt.Errorf("%w: index %q DDL compile failed: %w", ErrCorruptCatalog, r.name, err)
		}
		if len(stmts) != 1 {
			return ErrCorruptCatalog
		}
		ci, ok := stmts[0].(*ir.CreateIndexStmt)
		if !ok || ci.IsText || !strings.EqualFold(ci.Name, r.name) ||
			!strings.EqualFold(ci.Table, tbl.Name) || ci.Unique != r.unique {
			return ErrCorruptCatalog
		}
		keys := make([]IndexKeyDef, len(ci.Keys))
		for i, k := range ci.Keys {
			colName := k.Column
			if colName == "" && len(k.Segments) > 0 {
				colName = strings.Join(k.Segments, ".")
			}
			keys[i] = IndexKeyDef{
				ColumnName: colName,
				Segments:   slices.Clone(k.Segments),
				ExprText:   k.ExprText,
				Expr:       k.Expr,
			}
		}
		if err := b.AddIndex(IndexDef{
			Name:        ci.Name,
			TableName:   tbl.Name,
			RootPageID:  r.rootPageID,
			Unique:      ci.Unique,
			Keys:        keys,
			Include:     slices.Clone(ci.Include),
			IsPKBacking: false,
		}); err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
		}
	}
	return nil
}

func replayTextIndexes(
	cat *Catalog,
	b *Builder,
	rows []sysTextIndexRow,
	schemaRoot page.ID,
	totalPages uint32,
	seenRoots map[page.ID]struct{},
) error {
	for _, r := range rows {
		if r.rootPageID != page.SuperblockPageID {
			if !validateDataPageID(r.rootPageID, schemaRoot, totalPages) {
				return ErrCorruptCatalog
			}
			if _, dup := seenRoots[r.rootPageID]; dup {
				return fmt.Errorf("%w: duplicate root page ID %d", ErrCorruptCatalog, r.rootPageID)
			}
			seenRoots[r.rootPageID] = struct{}{}
		}
		tbl, ok := cat.Table(r.tableName)
		if !ok {
			return ErrCorruptCatalog
		}
		stmts, err := prql.Compile(r.canonicalDDL, cat)
		if err != nil {
			return fmt.Errorf("%w: text index %q DDL compile failed: %w", ErrCorruptCatalog, r.name, err)
		}
		if len(stmts) != 1 {
			return ErrCorruptCatalog
		}
		ci, ok := stmts[0].(*ir.CreateIndexStmt)
		if !ok || !ci.IsText || !strings.EqualFold(ci.Name, r.name) ||
			!strings.EqualFold(ci.Table, tbl.Name) || ci.Tokenizer != r.tokenizer {
			return ErrCorruptCatalog
		}
		cols := make([]string, len(ci.Keys))
		for i, k := range ci.Keys {
			if k.Column != "" {
				cols[i] = k.Column
			} else {
				cols[i] = strings.Join(k.Segments, ".")
			}
		}
		if err := b.AddTextIndex(TextIndexDef{
			Name:       ci.Name,
			TableName:  tbl.Name,
			RootPageID: r.rootPageID,
			Columns:    cols,
			Tokenizer:  ci.Tokenizer,
		}); err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
		}
	}
	return nil
}

func replayViews(cat *Catalog, b *Builder, rows []sysViewRow) error {
	pending := slices.Clone(rows)
	for len(pending) > 0 {
		progressed := false
		var nextPending []sysViewRow
		for _, r := range pending {
			stmts, err := prql.Compile(r.canonicalDDL, cat)
			if err != nil {
				nextPending = append(nextPending, r)
				continue
			}
			if len(stmts) != 1 {
				return ErrCorruptCatalog
			}
			cv, ok := stmts[0].(*ir.CreateViewStmt)
			if !ok || cv.Pipeline == nil || !strings.EqualFold(cv.Name, r.name) {
				return ErrCorruptCatalog
			}
			viewDef := ViewDef{
				Name:              cv.Name,
				CanonicalQuery:    cv.CanonicalQuery,
				Columns:           clonePRQLColumns(cv.Pipeline.Columns),
				ReferencedObjects: collectPipelineRefs(cv.Pipeline),
			}
			if err := b.AddView(viewDef); err != nil {
				return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
			}
			key := strings.ToLower(viewDef.Name)
			cat.views[key] = viewDef.clone()
			cat.viewOrder = append(cat.viewOrder, key)
			progressed = true
		}
		if !progressed {
			return ErrCorruptCatalog
		}
		pending = nextPending
	}
	return nil
}

var sysSavepointSeq atomic.Uint64

func writeCatalogToSysSchema(ctx context.Context, rw pager.PageReadWriter, cat *Catalog) (*Catalog, error) {
	rows, err := encodeCatalogRows(cat)
	if err != nil {
		return nil, err
	}

	sp := fmt.Sprintf("__ghala_sys_%d", sysSavepointSeq.Add(1))
	if err := rw.Savepoint(ctx, sp); err != nil {
		return nil, err
	}
	committed, err := writeCatalogRowsToSysSchema(ctx, rw, cat, rows)
	if err != nil {
		rbErr := rw.RollbackTo(withoutCancelCtx(ctx), sp)
		var relErr error
		if rbErr == nil {
			relErr = rw.ReleaseSavepoint(sp)
		}
		return nil, errors.Join(err, rbErr, relErr)
	}
	if err := rw.ReleaseSavepoint(sp); err != nil {
		rbErr := rw.RollbackTo(withoutCancelCtx(ctx), sp)
		var relErr error
		if rbErr == nil {
			relErr = rw.ReleaseSavepoint(sp)
		}
		return nil, errors.Join(err, rbErr, relErr)
	}
	return committed, nil
}

func writeCatalogRowsToSysSchema(
	ctx context.Context,
	rw pager.PageReadWriter,
	cat *Catalog,
	rows []sysRow,
) (*Catalog, error) {
	sb := rw.Superblock()
	sysRoot := sb.SchemaRootPageID
	var existingKeys []int64
	if sysRoot == page.SuperblockPageID {
		sysTbl, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return nil, err
		}
		sysRoot = sysTbl.Root
	} else {
		cur, err := (btree.Table{Root: sysRoot}).OpenCursor(ctx, rw)
		if err != nil {
			return nil, err
		}
		ok, err := cur.First(ctx)
		for err == nil && ok {
			existingKeys = append(existingKeys, cur.Key())
			ok, err = cur.Next(ctx)
		}
		_ = cur.Close()
		if err != nil {
			return nil, err
		}
	}

	sysTbl := btree.Table{Root: sysRoot}
	newSysKeys := make(map[sysObjKey]int64, len(rows))
	var maxKey int64
	for i, row := range rows {
		k := int64(i + 1)
		if err := sysTbl.Put(ctx, rw, k, encodeSysRow(row)); err != nil {
			return nil, err
		}
		newSysKeys[sysObjKey{kind: row.kind, name: strings.ToLower(row.objectName())}] = k
		maxKey = k
	}
	for _, oldK := range existingKeys {
		if oldK > maxKey {
			if _, err := sysTbl.Delete(ctx, rw, oldK); err != nil {
				return nil, err
			}
		}
	}

	if err := rw.SetSchemaMeta(ctx, sysRoot, cat.Epoch()); err != nil {
		return nil, err
	}
	return cat.withRootAndKeys(sysRoot, newSysKeys, maxKey), nil
}
