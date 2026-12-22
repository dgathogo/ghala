package catalog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

const sysRowFormatVersion uint8 = 1

// SysRowKind identifies the kind of an entry stored in the sys_schema clustered B+Tree.
type SysRowKind uint8

const (
	KindEnum      SysRowKind = 1
	KindType      SysRowKind = 2
	KindTable     SysRowKind = 3
	KindIndex     SysRowKind = 4
	KindTextIndex SysRowKind = 5
	KindView      SysRowKind = 6
	KindSequence  SysRowKind = 7
	KindTableMeta SysRowKind = 8
)

type sysEnumRow struct {
	name         string
	enumID       uint32
	canonicalDDL string
}

type sysTypeRow struct {
	name         string
	canonicalDDL string
}

type sysTableRow struct {
	name         string
	canonicalDDL string
}

type sysIndexRow struct {
	name         string
	tableName    string
	rootPageID   page.ID
	unique       bool
	isPKBacking  bool
	canonicalDDL string
}

type sysTextIndexRow struct {
	name         string
	tableName    string
	rootPageID   page.ID
	tokenizer    string
	canonicalDDL string
}

type sysViewRow struct {
	name         string
	canonicalDDL string
}

type sysSequenceRow struct {
	tableName   string
	sequenceCol string
	sequenceVal int64
}

type sysColumnMeta struct {
	columnName          string
	columnID            uint32
	hasInitialDefault   bool
	initialDefaultBytes []byte
	checkName           string
}

type sysTableMeta struct {
	tableName   string
	rootPageID  page.ID
	clusteredPK bool
	maxColumnID uint32
	cols        []sysColumnMeta
}

type sysRow struct {
	kind SysRowKind
	enum sysEnumRow
	typ  sysTypeRow
	tbl  sysTableRow
	idx  sysIndexRow
	tidx sysTextIndexRow
	view sysViewRow
	seq  sysSequenceRow
	meta sysTableMeta
}

func (r sysRow) objectName() string {
	switch r.kind {
	case KindEnum:
		return r.enum.name
	case KindType:
		return r.typ.name
	case KindTable:
		return r.tbl.name
	case KindIndex:
		return r.idx.name
	case KindTextIndex:
		return r.tidx.name
	case KindView:
		return r.view.name
	case KindSequence:
		return r.seq.tableName
	case KindTableMeta:
		return r.meta.tableName
	default:
		return ""
	}
}

type binReader struct {
	buf []byte
	off int
}

func (r *binReader) remaining() int {
	return len(r.buf) - r.off
}

func (r *binReader) readU8() (uint8, error) {
	if r.remaining() < 1 {
		return 0, ErrCorruptCatalog
	}
	v := r.buf[r.off]
	r.off++
	return v, nil
}

func (r *binReader) readBool() (bool, error) {
	v, err := r.readU8()
	if err != nil {
		return false, err
	}
	switch v {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, ErrCorruptCatalog
	}
}

func (r *binReader) readU16() (uint16, error) {
	if r.remaining() < 2 {
		return 0, ErrCorruptCatalog
	}
	v := binary.LittleEndian.Uint16(r.buf[r.off : r.off+2])
	r.off += 2
	return v, nil
}

func (r *binReader) readU32() (uint32, error) {
	if r.remaining() < 4 {
		return 0, ErrCorruptCatalog
	}
	v := binary.LittleEndian.Uint32(r.buf[r.off : r.off+4])
	r.off += 4
	return v, nil
}

func (r *binReader) readU64() (uint64, error) {
	if r.remaining() < 8 {
		return 0, ErrCorruptCatalog
	}
	v := binary.LittleEndian.Uint64(r.buf[r.off : r.off+8])
	r.off += 8
	return v, nil
}

func (r *binReader) readBytes() ([]byte, error) {
	n, err := r.readU32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()) {
		return nil, ErrCorruptCatalog
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	copy(out, r.buf[r.off:r.off+int(n)])
	r.off += int(n)
	return out, nil
}

func (r *binReader) readString() (string, error) {
	n, err := r.readU32()
	if err != nil {
		return "", err
	}
	if uint64(n) > uint64(r.remaining()) {
		return "", ErrCorruptCatalog
	}
	raw := r.buf[r.off : r.off+int(n)]
	if !utf8.Valid(raw) {
		return "", ErrCorruptCatalog
	}
	r.off += int(n)
	return string(raw), nil
}

func appendBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 1)
	}
	return append(dst, 0)
}

func appendStr(dst []byte, s string) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func appendBlob(dst, b []byte) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(b)))
	return append(dst, b...)
}

func encodeSysRow(row sysRow) []byte {
	dst := make([]byte, 0, 128)
	dst = append(dst, sysRowFormatVersion, byte(row.kind), 0, 0)
	switch row.kind {
	case KindEnum:
		dst = appendStr(dst, row.enum.name)
		dst = binary.LittleEndian.AppendUint32(dst, row.enum.enumID)
		dst = appendStr(dst, row.enum.canonicalDDL)
	case KindType:
		dst = appendStr(dst, row.typ.name)
		dst = appendStr(dst, row.typ.canonicalDDL)
	case KindTable:
		dst = appendStr(dst, row.tbl.name)
		dst = appendStr(dst, row.tbl.canonicalDDL)
	case KindIndex:
		dst = appendStr(dst, row.idx.name)
		dst = appendStr(dst, row.idx.tableName)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(row.idx.rootPageID))
		dst = appendBool(dst, row.idx.unique)
		dst = appendBool(dst, row.idx.isPKBacking)
		dst = appendStr(dst, row.idx.canonicalDDL)
	case KindTextIndex:
		dst = appendStr(dst, row.tidx.name)
		dst = appendStr(dst, row.tidx.tableName)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(row.tidx.rootPageID))
		dst = appendStr(dst, row.tidx.tokenizer)
		dst = appendStr(dst, row.tidx.canonicalDDL)
	case KindView:
		dst = appendStr(dst, row.view.name)
		dst = appendStr(dst, row.view.canonicalDDL)
	case KindSequence:
		dst = appendStr(dst, row.seq.tableName)
		dst = appendStr(dst, row.seq.sequenceCol)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(row.seq.sequenceVal))
	case KindTableMeta:
		dst = appendStr(dst, row.meta.tableName)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(row.meta.rootPageID))
		dst = appendBool(dst, row.meta.clusteredPK)
		dst = binary.LittleEndian.AppendUint32(dst, row.meta.maxColumnID)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(row.meta.cols)))
		for _, c := range row.meta.cols {
			dst = appendStr(dst, c.columnName)
			dst = binary.LittleEndian.AppendUint32(dst, c.columnID)
			dst = appendBool(dst, c.hasInitialDefault)
			dst = appendBlob(dst, c.initialDefaultBytes)
			dst = appendStr(dst, c.checkName)
		}
	}
	return dst
}

func decodeSysRow(raw []byte) (sysRow, error) {
	r := binReader{buf: raw}
	ver, err := r.readU8()
	if err != nil || ver != sysRowFormatVersion {
		return sysRow{}, ErrCorruptCatalog
	}
	kindByte, err := r.readU8()
	if err != nil {
		return sysRow{}, ErrCorruptCatalog
	}
	flags, err := r.readU16()
	if err != nil || flags != 0 {
		return sysRow{}, ErrCorruptCatalog
	}
	row := sysRow{kind: SysRowKind(kindByte)}
	switch row.kind {
	case KindEnum:
		if err := decodeEnumRow(&r, &row.enum); err != nil {
			return sysRow{}, err
		}
	case KindType:
		if row.typ.name, err = r.readString(); err != nil {
			return sysRow{}, err
		}
		if row.typ.canonicalDDL, err = r.readString(); err != nil {
			return sysRow{}, err
		}
	case KindTable:
		if row.tbl.name, err = r.readString(); err != nil {
			return sysRow{}, err
		}
		if row.tbl.canonicalDDL, err = r.readString(); err != nil {
			return sysRow{}, err
		}
	case KindIndex:
		if err := decodeIndexRow(&r, &row.idx); err != nil {
			return sysRow{}, err
		}
	case KindTextIndex:
		if err := decodeTextIndexRow(&r, &row.tidx); err != nil {
			return sysRow{}, err
		}
	case KindView:
		if row.view.name, err = r.readString(); err != nil {
			return sysRow{}, err
		}
		if row.view.canonicalDDL, err = r.readString(); err != nil {
			return sysRow{}, err
		}
	case KindSequence:
		if err := decodeSequenceRow(&r, &row.seq); err != nil {
			return sysRow{}, err
		}
	case KindTableMeta:
		if err := decodeTableMetaRow(&r, &row.meta); err != nil {
			return sysRow{}, err
		}
	default:
		return sysRow{}, ErrCorruptCatalog
	}
	if r.remaining() != 0 {
		return sysRow{}, ErrCorruptCatalog
	}
	return row, nil
}

func decodeEnumRow(r *binReader, out *sysEnumRow) error {
	var err error
	if out.name, err = r.readString(); err != nil {
		return err
	}
	id, err := r.readU32()
	if err != nil || id == 0 || id > math.MaxInt32 {
		return ErrCorruptCatalog
	}
	out.enumID = id
	if out.canonicalDDL, err = r.readString(); err != nil {
		return err
	}
	return nil
}

func decodeIndexRow(r *binReader, out *sysIndexRow) error {
	var err error
	if out.name, err = r.readString(); err != nil {
		return err
	}
	if out.tableName, err = r.readString(); err != nil {
		return err
	}
	root, err := r.readU32()
	if err != nil || root == 0 {
		return ErrCorruptCatalog
	}
	out.rootPageID = page.ID(root)
	if out.unique, err = r.readBool(); err != nil {
		return err
	}
	if out.isPKBacking, err = r.readBool(); err != nil {
		return err
	}
	if out.canonicalDDL, err = r.readString(); err != nil {
		return err
	}
	return nil
}

func decodeTextIndexRow(r *binReader, out *sysTextIndexRow) error {
	var err error
	if out.name, err = r.readString(); err != nil {
		return err
	}
	if out.tableName, err = r.readString(); err != nil {
		return err
	}
	root, err := r.readU32()
	if err != nil {
		return err
	}
	out.rootPageID = page.ID(root)
	if out.tokenizer, err = r.readString(); err != nil {
		return err
	}
	if out.canonicalDDL, err = r.readString(); err != nil {
		return err
	}
	return nil
}

func decodeSequenceRow(r *binReader, out *sysSequenceRow) error {
	var err error
	if out.tableName, err = r.readString(); err != nil {
		return err
	}
	if out.sequenceCol, err = r.readString(); err != nil {
		return err
	}
	v, err := r.readU64()
	if err != nil || v > math.MaxInt64 {
		return ErrCorruptCatalog
	}
	out.sequenceVal = int64(v)
	return nil
}

func decodeTableMetaRow(r *binReader, out *sysTableMeta) error {
	var err error
	if out.tableName, err = r.readString(); err != nil {
		return err
	}
	root, err := r.readU32()
	if err != nil || root == 0 {
		return ErrCorruptCatalog
	}
	out.rootPageID = page.ID(root)
	if out.clusteredPK, err = r.readBool(); err != nil {
		return err
	}
	if out.maxColumnID, err = r.readU32(); err != nil {
		return err
	}
	colCount, err := r.readU16()
	if err != nil || colCount == 0 || int(colCount) > prql.MaxColumns {
		return ErrCorruptCatalog
	}
	cols := make([]sysColumnMeta, colCount)
	for i := range int(colCount) {
		c := &cols[i]
		if c.columnName, err = r.readString(); err != nil {
			return err
		}
		if c.columnID, err = r.readU32(); err != nil || c.columnID == 0 || c.columnID > out.maxColumnID {
			return ErrCorruptCatalog
		}
		if c.hasInitialDefault, err = r.readBool(); err != nil {
			return err
		}
		if c.initialDefaultBytes, err = r.readBytes(); err != nil {
			return err
		}
		if !c.hasInitialDefault && len(c.initialDefaultBytes) != 0 {
			return ErrCorruptCatalog
		}
		if c.checkName, err = r.readString(); err != nil {
			return err
		}
	}
	out.cols = cols
	return nil
}

func wrapCatalogErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrCorruptCatalog) {
		return err
	}
	if isStructuralCorruptionErr(err) {
		return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
	}
	return err
}

func isStructuralCorruptionErr(err error) bool {
	return errors.Is(err, btree.ErrCorruptTree) ||
		errors.Is(err, btree.ErrDepthExceeded) ||
		errors.Is(err, page.ErrCorruptPage) ||
		errors.Is(err, page.ErrCorruptSuperblock) ||
		errors.Is(err, page.ErrCorruptWAL) ||
		errors.Is(err, page.ErrInvalidPageKind) ||
		errors.Is(err, page.ErrInvalidPageID) ||
		errors.Is(err, page.ErrInvalidMagic) ||
		errors.Is(err, pager.ErrInvalidPageID) ||
		errors.Is(err, pager.ErrCorruptFreeList) ||
		errors.Is(err, record.ErrCorruptRecord) ||
		errors.Is(err, record.ErrCorruptToast) ||
		errors.Is(err, record.ErrCorruptKey)
}

func oneColDefaultSchema(cat *Catalog, col ColumnDef) (*record.Schema, error) {
	spec, err := cat.BuildSingleColSpec(col.Name, col.Type, col.TypeName, col.Nullable)
	if err != nil {
		return nil, err
	}
	if col.EnumID != 0 {
		spec.EnumID = col.EnumID
	}
	return record.NewSchema([]record.ColumnSpec{spec})
}

func encodeInitialDefault(cat *Catalog, col ColumnDef) ([]byte, error) {
	s, err := oneColDefaultSchema(cat, col)
	if err != nil {
		return nil, err
	}
	return record.EncodeRow(nil, s, []record.Value{col.InitialDefault})
}

func decodeInitialDefault(cat *Catalog, col ColumnDef, raw []byte) (record.Value, error) {
	s, err := oneColDefaultSchema(cat, col)
	if err != nil {
		return record.Value{}, err
	}
	vals, err := record.DecodeRow(raw, s, nil)
	if err != nil || len(vals) != 1 {
		if err == nil {
			err = ErrCorruptCatalog
		}
		return record.Value{}, err
	}
	return vals[0], nil
}

func encodeCatalogRows(cat *Catalog) ([]sysRow, error) {
	var rows []sysRow
	for _, e := range cat.Enums() {
		rows = append(rows, sysRow{
			kind: KindEnum,
			enum: sysEnumRow{
				name:         e.Name,
				enumID:       uint32(e.ID),
				canonicalDDL: e.canonicalDDL,
			},
		})
	}
	for _, d := range cat.Types() {
		rows = append(rows, sysRow{
			kind: KindType,
			typ: sysTypeRow{
				name:         d.Name,
				canonicalDDL: d.canonicalDDL,
			},
		})
	}
	for _, tbl := range cat.Tables() {
		rows = append(rows, sysRow{
			kind: KindTable,
			tbl: sysTableRow{
				name:         tbl.Name,
				canonicalDDL: tbl.canonicalDDL,
			},
		})
		metaCols := make([]sysColumnMeta, len(tbl.Columns))
		for i, col := range tbl.Columns {
			var defBytes []byte
			if col.HasInitialDefault {
				var err error
				defBytes, err = encodeInitialDefault(cat, col)
				if err != nil {
					return nil, err
				}
			}
			metaCols[i] = sysColumnMeta{
				columnName:          col.Name,
				columnID:            col.ColumnID,
				hasInitialDefault:   col.HasInitialDefault,
				initialDefaultBytes: defBytes,
				checkName:           col.CheckName,
			}
		}
		rows = append(rows, sysRow{
			kind: KindTableMeta,
			meta: sysTableMeta{
				tableName:   tbl.Name,
				rootPageID:  tbl.RootPageID,
				clusteredPK: tbl.ClusteredPK,
				maxColumnID: tbl.maxColumnID,
				cols:        metaCols,
			},
		})
		rows = append(rows, sysRow{
			kind: KindSequence,
			seq: sysSequenceRow{
				tableName:   tbl.Name,
				sequenceCol: tbl.SequenceCol,
				sequenceVal: tbl.SequenceVal,
			},
		})
		for _, idx := range tbl.Indexes {
			ddl, err := FormatIndexDDL(&idx)
			if err != nil {
				return nil, err
			}
			rows = append(rows, sysRow{
				kind: KindIndex,
				idx: sysIndexRow{
					name:         idx.Name,
					tableName:    tbl.Name,
					rootPageID:   idx.RootPageID,
					unique:       idx.Unique,
					isPKBacking:  idx.IsPKBacking,
					canonicalDDL: ddl,
				},
			})
		}
		for _, tidx := range tbl.TextIndexes {
			ddl, err := FormatTextIndexDDL(&tidx)
			if err != nil {
				return nil, err
			}
			rows = append(rows, sysRow{
				kind: KindTextIndex,
				tidx: sysTextIndexRow{
					name:         tidx.Name,
					tableName:    tbl.Name,
					rootPageID:   tidx.RootPageID,
					tokenizer:    tidx.Tokenizer,
					canonicalDDL: ddl,
				},
			})
		}
	}
	for _, v := range cat.Views() {
		rows = append(rows, sysRow{
			kind: KindView,
			view: sysViewRow{
				name:         v.Name,
				canonicalDDL: v.canonicalDDL,
			},
		})
	}
	return rows, nil
}

// FormatIndexDDL renders canonical `create [unique] index` DDL for a persistent secondary index
// (returns "" when idx is nil or IsPKBacking).
func FormatIndexDDL(idx *IndexDef) (string, error) {
	if idx == nil || idx.IsPKBacking {
		return "", nil
	}
	keys := make([]ir.IndexKey, len(idx.Keys))
	for i, k := range idx.Keys {
		keys[i] = ir.IndexKey{
			Column:   k.ColumnName,
			Segments: slices.Clone(k.Segments),
			Expr:     k.Expr,
			ExprText: k.ExprText,
		}
	}
	return ir.FormatCanonicalDDL(&ir.CreateIndexStmt{
		Name:          idx.Name,
		Table:         idx.TableName,
		TableSegments: []string{idx.TableName},
		Keys:          keys,
		Include:       slices.Clone(idx.Include),
		Unique:        idx.Unique,
	})
}

// FormatTextIndexDDL renders canonical `create text index` DDL for a full-text index.
func FormatTextIndexDDL(tidx *TextIndexDef) (string, error) {
	if tidx == nil {
		return "", nil
	}
	keys := make([]ir.IndexKey, len(tidx.Columns))
	for i, c := range tidx.Columns {
		keys[i] = ir.IndexKey{Column: c, Segments: []string{c}}
	}
	return ir.FormatCanonicalDDL(&ir.CreateIndexStmt{
		Name:          tidx.Name,
		Table:         tidx.TableName,
		TableSegments: []string{tidx.TableName},
		Keys:          keys,
		IsText:        true,
		Tokenizer:     tidx.Tokenizer,
	})
}

// FormatTableWithDeferredFKs renders a `create table` DDL omitting columns in deferCols
// alongside matching `alter table <table> add <col_def>` statements for breaking FK cycles.
func FormatTableWithDeferredFKs(
	cat *Catalog,
	tbl *TableDef,
	deferCols map[string]bool,
) (createDDL string, addDDLs []string, err error) {
	if cat == nil || tbl == nil {
		return "", nil, ErrInvalidArgument
	}
	if len(deferCols) == 0 {
		return tbl.canonicalDDL, nil, nil
	}
	stmts, err := prql.Compile(tbl.canonicalDDL, cat)
	if err != nil {
		return "", nil, err
	}
	if len(stmts) != 1 {
		return "", nil, fmt.Errorf("%w: unexpected DDL statement count %d", ErrCorruptCatalog, len(stmts))
	}
	ct, ok := stmts[0].(*ir.CreateTableStmt)
	if !ok {
		return "", nil, fmt.Errorf("%w: expected CreateTableStmt, got %T", ErrCorruptCatalog, stmts[0])
	}

	normDefer := make(map[string]bool, len(deferCols))
	for k, v := range deferCols {
		if v {
			normDefer[strings.ToLower(k)] = true
		}
	}
	if len(normDefer) == 0 {
		return tbl.canonicalDDL, nil, nil
	}
	for _, segs := range ct.PrimaryKeySegments {
		if len(segs) > 0 && normDefer[strings.ToLower(segs[0])] {
			return "", nil, fmt.Errorf("%w: cannot defer primary key column %q", ErrInvalidSchema, segs[0])
		}
	}

	var kept []ir.ColumnDef
	var deferred []ir.ColumnDef
	for _, c := range ct.Columns {
		if normDefer[strings.ToLower(c.Name)] {
			if c.PrimaryKey {
				return "", nil, fmt.Errorf("%w: cannot defer primary key column %q", ErrInvalidSchema, c.Name)
			}
			deferred = append(deferred, c)
		} else {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return "", nil, fmt.Errorf("%w: cannot defer all columns of table %q", ErrInvalidSchema, ct.Name)
	}
	createDDL, err = ir.FormatCanonicalDDL(&ir.CreateTableStmt{
		Name:               ct.Name,
		Columns:            kept,
		PrimaryKeySegments: ct.PrimaryKeySegments,
	})
	if err != nil {
		return "", nil, err
	}
	// Verify kept CHECK constraints still compile without deferred columns.
	if _, cerr := prql.Compile(createDDL, cat); cerr != nil {
		return "", nil, fmt.Errorf("%w: kept table %q DDL invalid after deferring columns: %w",
			ErrInvalidSchema, ct.Name, cerr)
	}
	allPRQLCols := cat.TablePRQLColumns(tbl)
	prqlColByLower := make(map[string]ir.Column, len(allPRQLCols))
	for _, pc := range allPRQLCols {
		prqlColByLower[strings.ToLower(pc.Name)] = pc
	}
	prqlColsSoFar := make([]ir.Column, 0, len(allPRQLCols))
	for _, c := range kept {
		if pc, found := prqlColByLower[strings.ToLower(c.Name)]; found {
			prqlColsSoFar = append(prqlColsSoFar, pc)
		}
	}
	tblIdent := ir.FormatIdent(ct.Name)
	for _, dc := range deferred {
		if pc, found := prqlColByLower[strings.ToLower(dc.Name)]; found {
			prqlColsSoFar = append(prqlColsSoFar, pc)
		}
		if dc.CheckText != "" {
			if _, cerr := prql.CompileTableExpr(dc.CheckText, ct.Name, prqlColsSoFar, cat); cerr != nil {
				return "", nil, fmt.Errorf(
					"%w: deferred column %s.%s check invalid before later deferred columns: %w",
					ErrInvalidSchema, ct.Name, dc.Name, cerr,
				)
			}
		}
		wrapDDL, werr := ir.FormatCanonicalDDL(&ir.CreateTableStmt{
			Name:    "_t",
			Columns: []ir.ColumnDef{dc},
		})
		if werr != nil {
			return "", nil, werr
		}
		colDef := strings.TrimPrefix(wrapDDL, "create table _t { ")
		colDef = strings.TrimSuffix(colDef, " }")
		addDDLs = append(addDDLs, "alter table "+tblIdent+" add "+colDef)
	}
	return createDDL, addDDLs, nil
}

func encodeSysRowForTest(row sysRow) []byte {
	return encodeSysRow(row)
}
