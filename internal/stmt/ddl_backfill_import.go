package stmt

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/csvread"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func renameAlterDDL(st *execState, s *prql.AlterTableStmt) error {
	if s.Rename == nil {
		return ErrInvalidArgument
	}
	if s.Rename.Column == "" {
		_, err := st.sctx.WCat.RenameTable(st.ctx, s.Table, s.Rename.To)
		return err
	}
	_, err := st.sctx.WCat.RenameColumn(st.ctx, s.Table, s.Rename.Column, s.Rename.To)
	return err
}

func restartSequenceDDL(st *execState, s *prql.AlterTableStmt) error {
	if s.Restart == nil || s.Restart.Value < 1 {
		return fmt.Errorf("%w: restart value must be >= 1", ErrInvalidArgument)
	}
	return st.sctx.WCat.SetSequenceWatermark(st.ctx, s.Table, s.Restart.Column, s.Restart.Value-1)
}

func addColumnDDL(st *execState, s *prql.AlterTableStmt) error {
	if s.Add == nil {
		return ErrInvalidArgument
	}
	cat := st.sctx.WCat.Current()
	tbl, ok := cat.Table(s.Table)
	if !ok {
		return fmt.Errorf("%w: table %q", catalog.ErrNotFound, s.Table)
	}

	targetType, targetTypeName := resolvePRQLColumnType(cat, s.Add)
	nullable := !s.Add.NotNull && !s.Add.PrimaryKey

	var initialDefault record.Value
	if s.Add.Default == nil {
		if !nullable {
			return fmt.Errorf(
				"%w: non-nullable column %s.%s requires non-null default",
				ErrNotNullViolation,
				tbl.Name,
				s.Add.Name,
			)
		}
		initialDefault = record.NullValue()
	} else {
		if exprReferencesColumns(s.Add.Default) {
			return fmt.Errorf(
				"%w: default expression on %s.%s cannot reference columns",
				ErrInvalidArgument,
				tbl.Name,
				s.Add.Name,
			)
		}
		ectx := &exec.EvalContext{
			Row:    exec.SliceRowView(nil),
			Params: st.sctx.Params,
			Now:    st.now,
			HasNow: true,
			Mem:    st.mem,
		}
		var err error
		initialDefault, err = evalAssignExpr(st, cat, s.Add.Default, targetType, targetTypeName, nullable, ectx)
		if err != nil {
			return err
		}
	}

	if err := validateInitialDefaultSize(st, cat, targetType, targetTypeName, initialDefault); err != nil {
		return err
	}

	updatedTbl, err := st.sctx.WCat.AddColumn(st.ctx, s.Table, s.Add, initialDefault)
	if err != nil {
		return err
	}

	tblBT := btree.Table{Root: updatedTbl.RootPageID, MaxValueBytes: st.maxValueBytes}
	cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
	if err != nil {
		return err
	}
	hasRows, err := cur.First(st.ctx)
	_ = cur.Close()
	if err != nil {
		return err
	}
	if !hasRows {
		return nil
	}

	if s.Add.CheckText != "" {
		if err := validateAddColumnChecks(st, updatedTbl, tblBT, initialDefault); err != nil {
			return err
		}
	}
	if s.Add.References != nil && !initialDefault.IsNull() {
		if err := validateAddColumnFK(st, updatedTbl, initialDefault); err != nil {
			return err
		}
	}
	if s.Add.Unique {
		if err := backfillAddColumnUniqueIndex(st, updatedTbl, tblBT, initialDefault); err != nil {
			return err
		}
	}
	return nil
}

func resolvePRQLColumnType(cat *catalog.Catalog, col *prql.ColumnDef) (prql.Type, string) {
	if col.TypeName != "" {
		if _, ok := cat.Enum(col.TypeName); ok {
			return prql.TypeEnum, col.TypeName
		}
		if _, ok := cat.Type(col.TypeName); ok {
			return prql.TypeComposite, col.TypeName
		}
	}
	return col.Type, col.TypeName
}

func exprReferencesColumns(expr prql.Expr) bool {
	found := false
	var walk func(prql.Expr)
	walk = func(node prql.Expr) {
		if node == nil || found {
			return
		}
		switch ex := node.(type) {
		case *prql.ColumnRef, *prql.RowRef, *prql.ExcludedRef:
			found = true
		case *prql.Unary:
			walk(ex.Expr)
		case *prql.IsNull:
			walk(ex.Expr)
		case *prql.Binary:
			walk(ex.Left)
			walk(ex.Right)
		case *prql.Call:
			for _, a := range ex.Args {
				walk(a.Value)
			}
		case *prql.FString:
			for _, p := range ex.Parts {
				walk(p.Expr)
			}
		case *prql.Array:
			for _, it := range ex.Items {
				walk(it)
			}
		case *prql.Tuple:
			for _, f := range ex.Fields {
				walk(f.Value)
			}
		case *prql.Range:
			walk(ex.Start)
			walk(ex.End)
		case *prql.Case:
			for _, br := range ex.Branches {
				walk(br.Condition)
				walk(br.Value)
			}
		}
	}
	walk(expr)
	return found
}

func validateInitialDefaultSize(
	st *execState,
	cat *catalog.Catalog,
	targetType prql.Type,
	targetTypeName string,
	val record.Value,
) error {
	if val.IsNull() {
		return nil
	}
	rawLen := valueRawSize(val)
	if rawLen > uint64(st.maxValueBytes) {
		return fmt.Errorf(
			"%w: initial default (%d bytes) exceeds MaxValueBytes (%d)",
			record.ErrValueTooLarge,
			rawLen,
			st.maxValueBytes,
		)
	}
	spec, err := buildSingleColSpec(cat, targetType, targetTypeName)
	if err != nil {
		return err
	}
	singleSchema, err := record.NewSchema([]record.ColumnSpec{spec})
	if err != nil {
		return err
	}
	if _, err := record.EncodeRow(nil, singleSchema, []record.Value{val}); err != nil {
		return err
	}
	return nil
}

func valueRawSize(val record.Value) uint64 {
	switch val.Type() {
	case record.TypeText:
		return uint64(len(val.Text()))
	case record.TypeBlob, record.TypeJSON:
		return uint64(len(val.Bytes()))
	case record.TypeStruct:
		var sum uint64
		for _, f := range val.StructFields() {
			sum += valueRawSize(f)
		}
		return sum
	default:
		return 0
	}
}

func buildSingleColSpec(
	cat *catalog.Catalog,
	targetType prql.Type,
	targetTypeName string,
) (record.ColumnSpec, error) {
	rt, ok := prqlTypeToRecordType(targetType)
	if !ok {
		return record.ColumnSpec{}, fmt.Errorf("%w: unsupported column type %s", record.ErrTypeMismatch, targetType)
	}
	spec := record.ColumnSpec{Name: "default_val", Type: rt, Nullable: true}
	switch rt {
	case record.TypeEnum:
		if et, ok := cat.Enum(targetTypeName); ok {
			spec.EnumID = et.ID
		}
	case record.TypeStruct:
		comp, ok := cat.Type(targetTypeName)
		if !ok {
			return record.ColumnSpec{}, fmt.Errorf(
				"%w: unknown composite type %q",
				catalog.ErrInvalidSchema,
				targetTypeName,
			)
		}
		fields := make([]record.ColumnSpec, len(comp.Fields))
		for i, cf := range comp.Fields {
			fs, err := buildSingleColSpec(cat, cf.Type, cf.TypeName)
			if err != nil {
				return record.ColumnSpec{}, err
			}
			fs.Name = cf.Name
			fields[i] = fs
		}
		ss, err := record.NewSchema(fields)
		if err != nil {
			return record.ColumnSpec{}, err
		}
		spec.StructSchema = ss
	}
	return spec, nil
}

func validateAddColumnChecks(
	st *execState,
	updatedTbl *catalog.TableDef,
	tblBT btree.Table,
	initialDefault record.Value,
) error {
	cat := st.sctx.WCat.Current()
	newColIdx := len(updatedTbl.Columns) - 1
	newCol := updatedTbl.Columns[newColIdx]
	tablePRQL := tablePRQLColumns(cat, updatedTbl)

	compiled, err := st.getTableChecks(cat, updatedTbl)
	if err != nil {
		return err
	}
	refsOtherCols := compiled.needAll
	if !refsOtherCols {
		for i := range newColIdx {
			if i < len(compiled.neededCols) && compiled.neededCols[i] {
				refsOtherCols = true
				break
			}
		}
	}

	if !refsOtherCols {
		synth := make([]record.Value, len(updatedTbl.Columns))
		for i := range synth {
			synth[i] = record.NullValue()
		}
		synth[newColIdx] = initialDefault
		return evaluateNamedCheckPreds(st, compiled.checks, tablePRQL, synth, newCol.CheckName)
	}

	schema := updatedTbl.RecordSchema()
	valsBuf := make([]record.Value, 0, schema.NumColumns())
	var nextKey int64
	seekFromNext := false
	for {
		batch, lastKey, hitBatch, err := readTableRowBatch(st, tblBT, nextKey, seekFromNext, ddlRowBatchLimit)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, item := range batch {
			vals, derr := record.DecodeRow(item.rowBytes, schema, valsBuf[:0])
			if derr != nil {
				return derr
			}
			valsBuf = vals
			if err := validateTableChecks(st, cat, updatedTbl, tablePRQL, vals); err != nil {
				return err
			}
		}
		if !hitBatch || lastKey == math.MaxInt64 {
			return nil
		}
		nextKey = lastKey + 1
		seekFromNext = true
	}
}

func evaluateNamedCheckPreds(
	st *execState,
	checks []compiledCheck,
	tablePRQL []prql.Column,
	vals []record.Value,
	targetName string,
) error {
	ectx := &exec.EvalContext{
		Row:              exec.SliceRowView(vals),
		Now:              st.now,
		HasNow:           true,
		Schema:           tablePRQL,
		Mem:              st.mem,
		DisallowVolatile: true,
	}
	for _, chk := range checks {
		if targetName != "" && !strings.EqualFold(chk.name, targetName) {
			continue
		}
		v, err := chk.eval.EvalRow(ectx)
		if err != nil {
			return err
		}
		if v.IsNull() {
			continue
		}
		if v.Type() != record.TypeBool {
			return fmt.Errorf("%w: check %q evaluated to %s, want bool", ErrCheckViolation, chk.name, v.Type())
		}
		if !v.Bool() {
			return fmt.Errorf("%w: %s", ErrCheckViolation, chk.name)
		}
	}
	return nil
}

func validateAddColumnFK(st *execState, updatedTbl *catalog.TableDef, initialDefault record.Value) error {
	newCol := updatedTbl.Columns[len(updatedTbl.Columns)-1]
	cat := st.sctx.WCat.Current()
	for _, fk := range updatedTbl.ForeignKeys {
		if !strings.EqualFold(fk.ColumnName, newCol.Name) {
			continue
		}
		exists, err := parentRowExists(st, cat, fk, initialDefault)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf(
				"%w: %s.%s references missing %s.%s",
				ErrForeignKeyViolation,
				updatedTbl.Name,
				fk.ColumnName,
				fk.ReferencedTable,
				fk.ReferencedColumn,
			)
		}
	}
	return nil
}

func backfillAddColumnUniqueIndex(
	st *execState,
	updatedTbl *catalog.TableDef,
	tblBT btree.Table,
	initialDefault record.Value,
) error {
	if len(updatedTbl.Indexes) == 0 {
		return nil
	}
	newCol := updatedTbl.Columns[len(updatedTbl.Columns)-1]
	newIdx := &updatedTbl.Indexes[len(updatedTbl.Indexes)-1]
	kBytes, err := encodeSingleKeyBytes(newCol, initialDefault)
	if err != nil {
		return wrapIndexKeySizeErr(err, newCol.Type == prql.TypeText)
	}

	if !initialDefault.IsNull() {
		cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
		if err != nil {
			return err
		}
		ok, err := cur.First(st.ctx)
		if err != nil {
			_ = cur.Close()
			return err
		}
		if !ok {
			_ = cur.Close()
			return nil
		}
		firstRK := cur.Key()
		hasSecond, err := cur.Next(st.ctx)
		_ = cur.Close()
		if err != nil {
			return err
		}
		if hasSecond {
			return fmt.Errorf(
				"%w: duplicate non-null default on unique column %s.%s",
				ErrUniqueViolation,
				updatedTbl.Name,
				newCol.Name,
			)
		}
		idxBT := btree.Index{Root: newIdx.RootPageID, Unique: true, MaxValueBytes: st.maxValueBytes}
		return wrapDuplicateErr(idxBT.Insert(st.ctx, st.sctx.RW, kBytes, false, firstRK, nil))
	}

	loader, err := btree.NewIndexBulkLoader(st.ctx, st.sctx.RW, true, btree.BulkLoadOptions{
		Root:          newIdx.RootPageID,
		MaxValueBytes: st.maxValueBytes,
	})
	if err != nil {
		return err
	}
	defer func() { _ = loader.Close() }()

	var nextKey int64
	seekFromNext := false
	keys := make([]int64, 0, ddlRowBatchLimit)
	for {
		keys = keys[:0]
		cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
		if err != nil {
			return err
		}
		var ok bool
		if seekFromNext {
			ok, err = cur.Seek(st.ctx, nextKey)
		} else {
			ok, err = cur.First(st.ctx)
		}
		if err != nil {
			_ = cur.Close()
			return err
		}
		if !ok {
			_ = cur.Close()
			break
		}
		var lastKey int64
		hitBatch := false
		for ok {
			lastKey = cur.Key()
			keys = append(keys, lastKey)
			ok, err = cur.Next(st.ctx)
			if err != nil {
				_ = cur.Close()
				return err
			}
			if ok && len(keys) >= ddlRowBatchLimit {
				hitBatch = true
				break
			}
		}
		_ = cur.Close()

		for _, rk := range keys {
			if err := loader.Add(st.ctx, kBytes, true, rk, nil); err != nil {
				return wrapDuplicateErr(err)
			}
		}
		if !hitBatch || lastKey == math.MaxInt64 {
			break
		}
		nextKey = lastKey + 1
		seekFromNext = true
	}
	_, err = loader.Finish(st.ctx)
	return wrapDuplicateErr(err)
}

type tableRowBatchItem struct {
	rowKey   int64
	rowBytes []byte
}

func readTableRowBatch(
	st *execState,
	tblBT btree.Table,
	nextKey int64,
	seekFromNext bool,
	limit int,
) (batch []tableRowBatchItem, lastKey int64, hitBatch bool, err error) {
	cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
	if err != nil {
		return nil, 0, false, err
	}
	var ok bool
	if seekFromNext {
		ok, err = cur.Seek(st.ctx, nextKey)
	} else {
		ok, err = cur.First(st.ctx)
	}
	if err != nil {
		_ = cur.Close()
		return nil, 0, false, err
	}
	if !ok {
		_ = cur.Close()
		return nil, 0, false, nil
	}

	batch = make([]tableRowBatchItem, 0, limit)
	for ok {
		lastKey = cur.Key()
		raw, verr := cur.Value(st.ctx)
		if verr != nil {
			_ = cur.Close()
			return nil, 0, false, verr
		}
		batch = append(batch, tableRowBatchItem{
			rowKey:   lastKey,
			rowBytes: slices.Clone(raw),
		})
		ok, err = cur.Next(st.ctx)
		if err != nil {
			_ = cur.Close()
			return nil, 0, false, err
		}
		if ok && len(batch) >= limit {
			hitBatch = true
			break
		}
	}
	_ = cur.Close()
	return batch, lastKey, hitBatch, nil
}

type indexBackfillEntry struct {
	key     []byte
	hasNull bool
	rowKey  int64
	include []byte
}

func backfillIndex(st *execState, cat *catalog.Catalog, tbl *catalog.TableDef, idx *catalog.IndexDef) error {
	tblBT := btree.Table{Root: tbl.RootPageID, MaxValueBytes: st.maxValueBytes}
	cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
	if err != nil {
		return err
	}
	hasRows, err := cur.First(st.ctx)
	_ = cur.Close()
	if err != nil || !hasRows {
		return err
	}

	tablePRQL := tablePRQLColumns(cat, tbl)
	schema := tbl.RecordSchema()
	hasTextKey := indexHasTextKey(cat, tbl, idx)
	valsBuf := make([]record.Value, 0, schema.NumColumns())

	var entries []indexBackfillEntry
	var reserved int64
	defer func() {
		if reserved > 0 {
			st.mem.Release(reserved)
		}
	}()

	var nextKey int64
	seekFromNext := false
	for {
		batch, lastKey, hitBatch, err := readTableRowBatch(st, tblBT, nextKey, seekFromNext, ddlRowBatchLimit)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, item := range batch {
			vals, derr := record.DecodeRow(item.rowBytes, schema, valsBuf[:0])
			if derr != nil {
				return derr
			}
			valsBuf = vals

			kBytes, hasNull, incBytes, kerr := extractIndexKeyAndInclude(st, cat, tbl, tablePRQL, idx, vals)
			if kerr != nil {
				return wrapIndexKeySizeErr(kerr, hasTextKey)
			}
			need := int64(len(kBytes) + len(incBytes) + indexBackfillEntryOverhead)
			if rerr := st.mem.Reserve(need); rerr != nil {
				if errors.Is(rerr, exec.ErrMemoryLimitExceeded) {
					if reserved > 0 {
						st.mem.Release(reserved)
						reserved = 0
					}
					clear(entries)
					return backfillIndexStreaming(st, cat, tbl, tablePRQL, tblBT, idx, hasTextKey)
				}
				return rerr
			}
			reserved += need
			entries = append(entries, indexBackfillEntry{
				key:     kBytes,
				hasNull: hasNull,
				rowKey:  item.rowKey,
				include: incBytes,
			})
		}
		if !hitBatch || lastKey == math.MaxInt64 {
			break
		}
		nextKey = lastKey + 1
		seekFromNext = true
	}

	if len(entries) == 0 {
		return nil
	}

	slices.SortFunc(entries, func(a, b indexBackfillEntry) int {
		if c := bytes.Compare(a.key, b.key); c != 0 {
			return c
		}
		return cmp.Compare(a.rowKey, b.rowKey)
	})
	if idx.Unique {
		for i := 1; i < len(entries); i++ {
			if !entries[i-1].hasNull && !entries[i].hasNull && bytes.Equal(entries[i-1].key, entries[i].key) {
				return fmt.Errorf("%w: %w", ErrUniqueViolation, btree.ErrDuplicateKey)
			}
		}
	}

	loader, err := btree.NewIndexBulkLoader(st.ctx, st.sctx.RW, idx.Unique, btree.BulkLoadOptions{
		Root:          idx.RootPageID,
		MaxValueBytes: st.maxValueBytes,
	})
	if err != nil {
		return err
	}
	defer func() { _ = loader.Close() }()

	for _, e := range entries {
		if err := loader.Add(st.ctx, e.key, e.hasNull, e.rowKey, e.include); err != nil {
			return wrapDuplicateErr(err)
		}
	}
	_, err = loader.Finish(st.ctx)
	return wrapDuplicateErr(err)
}

func backfillIndexStreaming(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []prql.Column,
	tblBT btree.Table,
	idx *catalog.IndexDef,
	hasTextKey bool,
) error {
	schema := tbl.RecordSchema()
	valsBuf := make([]record.Value, 0, schema.NumColumns())
	idxBT := btree.Index{Root: idx.RootPageID, Unique: idx.Unique, MaxValueBytes: st.maxValueBytes}

	var nextKey int64
	seekFromNext := false
	for {
		batch, lastKey, hitBatch, err := readTableRowBatch(st, tblBT, nextKey, seekFromNext, ddlRowBatchLimit)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, item := range batch {
			vals, derr := record.DecodeRow(item.rowBytes, schema, valsBuf[:0])
			if derr != nil {
				return derr
			}
			valsBuf = vals

			kBytes, hasNull, incBytes, kerr := extractIndexKeyAndInclude(st, cat, tbl, tablePRQL, idx, vals)
			if kerr != nil {
				return wrapIndexKeySizeErr(kerr, hasTextKey)
			}
			if err := idxBT.Insert(st.ctx, st.sctx.RW, kBytes, hasNull, item.rowKey, incBytes); err != nil {
				return wrapDuplicateErr(err)
			}
		}
		if !hitBatch || lastKey == math.MaxInt64 {
			return nil
		}
		nextKey = lastKey + 1
		seekFromNext = true
	}
}

func indexHasTextKey(cat *catalog.Catalog, tbl *catalog.TableDef, idx *catalog.IndexDef) bool {
	for _, k := range idx.Keys {
		if k.Expr != nil {
			et := indexKeyExprType(k.Expr)
			if et == prql.TypeText || et == prql.TypeUnknown {
				return true
			}
			continue
		}
		segs := k.Segments
		if len(segs) == 0 && k.ColumnName != "" {
			segs = []string{k.ColumnName}
		}
		if len(segs) == 0 {
			continue
		}
		col, _, ok := tbl.Column(segs[0])
		if !ok {
			continue
		}
		if len(segs) == 1 {
			if col.Type == prql.TypeText {
				return true
			}
			continue
		}
		if leafCompositeFieldType(cat, col, segs[1:]) == prql.TypeText {
			return true
		}
	}
	return false
}

func indexKeyExprType(e prql.Expr) prql.Type {
	switch ex := e.(type) {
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
		return prql.TypeText
	case *prql.Array:
		return ex.Type
	case *prql.Tuple:
		return ex.Type
	case *prql.Range:
		return ex.Type
	case *prql.Case:
		return ex.Type
	case *prql.RowRef:
		return ex.Type
	case *prql.EnumRef:
		return ex.Type
	default:
		return prql.TypeUnknown
	}
}

func leafCompositeFieldType(cat *catalog.Catalog, col catalog.ColumnDef, path []string) prql.Type {
	if cat == nil {
		return prql.TypeUnknown
	}
	curType := col.Type
	curTypeName := col.TypeName
	for _, seg := range path {
		if curType != prql.TypeComposite || curTypeName == "" {
			return prql.TypeUnknown
		}
		comp, ok := cat.Type(curTypeName)
		if !ok {
			return prql.TypeUnknown
		}
		found := false
		for _, f := range comp.Fields {
			if strings.EqualFold(f.Name, seg) {
				curType = f.Type
				curTypeName = f.TypeName
				found = true
				break
			}
		}
		if !found {
			return prql.TypeUnknown
		}
	}
	return curType
}

func wrapIndexKeySizeErr(err error, hasTextKey bool) error {
	if errors.Is(err, record.ErrIndexKeyTooLarge) && hasTextKey {
		return fmt.Errorf("%w: consider using create text index for full-text indexing", err)
	}
	return err
}

type vfsReadCloser struct {
	f vfs.File
	r *io.SectionReader
}

func (v *vfsReadCloser) Read(p []byte) (int, error) { return v.r.Read(p) }
func (v *vfsReadCloser) Close() error               { return v.f.Close() }

func importTableDDL(st *execState, s *prql.ImportTableStmt) error {
	if s.Name == "" {
		return ErrInvalidArgument
	}
	cat := st.sctx.WCat.Current()
	if _, exists := cat.Table(s.Name); exists {
		if s.IfNotExists {
			return nil
		}
		return fmt.Errorf("%w: duplicate table %q", catalog.ErrAlreadyExists, s.Name)
	}
	if _, isView := cat.View(s.Name); isView {
		return fmt.Errorf("%w: table %q collides with view", catalog.ErrAlreadyExists, s.Name)
	}

	var openFn func() (io.ReadCloser, error)
	if s.Source.FromFile {
		if st.sctx.FS == nil {
			return fmt.Errorf("%w: from_csv requires FS on StmtContext", ErrInvalidArgument)
		}
		path := s.Source.Text
		fs := st.sctx.FS
		openFn = func() (io.ReadCloser, error) {
			f, err := fs.Open(path, vfs.OpenOptions{ReadOnly: true})
			if err != nil {
				return nil, err
			}
			sz, err := f.Size()
			if err != nil {
				_ = f.Close()
				return nil, err
			}
			return &vfsReadCloser{f: f, r: io.NewSectionReader(f, 0, sz)}, nil
		}
	} else {
		text := s.Source.Text
		openFn = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(text)), nil
		}
	}

	var (
		tbl        *catalog.TableDef
		recSchema  *record.Schema
		csvCols    []csvread.Column
		plainVals  []record.Value
		encScratch []byte
		tb         *btree.TableBulkLoader
		rowKey     int64
	)
	defer func() {
		if tb != nil {
			_ = tb.Close()
		}
	}()

	opts := csvread.Options{
		Separator: s.Source.Separator,
		NoHeader:  s.Source.NoHeader,
	}
	err := csvread.InferAndStream(
		st.ctx,
		openFn,
		opts,
		func(cols []csvread.Column) error {
			colDefs := make([]prql.ColumnDef, len(cols))
			for i, c := range cols {
				if !utf8.ValidString(c.Name) {
					return record.ErrInvalidUTF8
				}
				pt := csvKindToPRQLType(c.Kind)
				colDefs[i] = prql.ColumnDef{
					Name:     c.Name,
					Type:     pt,
					TypeName: pt.String(),
				}
			}
			created, cerr := st.sctx.WCat.CreateTable(st.ctx, &prql.CreateTableStmt{
				Name:        s.Name,
				Columns:     colDefs,
				IfNotExists: s.IfNotExists,
			})
			if cerr != nil {
				return cerr
			}
			tbl = created
			recSchema = created.RecordSchema()
			csvCols = cols
			plainVals = make([]record.Value, len(cols))
			return nil
		},
		func(row []any) error {
			if tb == nil {
				var lerr error
				tb, lerr = btree.NewTableBulkLoader(st.ctx, st.sctx.RW, btree.BulkLoadOptions{
					Root:          tbl.RootPageID,
					MaxValueBytes: st.maxValueBytes,
				})
				if lerr != nil {
					return lerr
				}
			}
			for i := range csvCols {
				v, verr := csvAnyToRecordValue(row[i], st.maxValueBytes)
				if verr != nil {
					return verr
				}
				plainVals[i] = v
			}
			rowBytes, _, eerr := record.EncodeRowWithTOASTTo(
				st.ctx, st.sctx.RW, recSchema, plainVals, record.DefaultInlineTargetBytes, encScratch[:0],
			)
			if eerr != nil {
				return eerr
			}
			encScratch = retainScratch(encScratch, rowBytes)
			rowKey++
			return tb.Add(st.ctx, rowKey, rowBytes)
		},
	)
	if err != nil {
		return err
	}
	if tb != nil {
		if _, err := tb.Finish(st.ctx); err != nil {
			return err
		}
		tb = nil
	}
	if rowKey > 0 && tbl != nil {
		if err := st.sctx.WCat.ObserveExplicitVal(st.ctx, tbl.Name, rowKey); err != nil {
			return err
		}
	}
	return nil
}

func csvKindToPRQLType(k csvread.Kind) prql.Type {
	switch k {
	case csvread.KindInt:
		return prql.TypeInt
	case csvread.KindFloat:
		return prql.TypeFloat
	case csvread.KindBool:
		return prql.TypeBool
	default:
		return prql.TypeText
	}
}

func csvAnyToRecordValue(v any, maxValueBytes uint32) (record.Value, error) {
	if v == nil {
		return record.NullValue(), nil
	}
	switch x := v.(type) {
	case int64:
		return record.IntValue(x), nil
	case float64:
		return record.FloatValue(x), nil
	case bool:
		return record.BoolValue(x), nil
	case string:
		if !utf8.ValidString(x) {
			return record.Value{}, record.ErrInvalidUTF8
		}
		if uint64(len(x)) > uint64(maxValueBytes) {
			return record.Value{}, record.ErrValueTooLarge
		}
		return record.TextValue(x), nil
	default:
		return record.Value{}, fmt.Errorf("%w: unexpected csv value type %T", ErrInvalidArgument, v)
	}
}
