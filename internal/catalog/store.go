package catalog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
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
	return fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
}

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

	if err := replayEnums(cat, b, scanned.enums); err != nil {
		return nil, err
	}
	if err := replayComposites(cat, b, scanned.types); err != nil {
		return nil, err
	}
	if err := replayTables(cat, b, scanned.tables, scanned.metas, sb.SchemaRootPageID, totalPages); err != nil {
		return nil, err
	}
	if err := replaySequences(b, scanned.seqs); err != nil {
		return nil, err
	}
	if err := replayIndexes(cat, b, scanned.indexes, sb.SchemaRootPageID, totalPages); err != nil {
		return nil, err
	}
	if err := replayTextIndexes(cat, b, scanned.textIndexes, sb.SchemaRootPageID, totalPages); err != nil {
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
		ce, ok := stmts[0].(*prql.CreateEnumStmt)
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
			ct, ok := stmts[0].(*prql.CreateTypeStmt)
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
) error {
	if len(rows) != len(metas) {
		return ErrCorruptCatalog
	}
	for _, r := range rows {
		meta, ok := metas[strings.ToLower(r.name)]
		if !ok || !validateDataPageID(meta.rootPageID, schemaRoot, totalPages) {
			return ErrCorruptCatalog
		}
		stmts, err := prql.Compile(r.canonicalDDL, cat)
		if err != nil {
			return fmt.Errorf("%w: table %q DDL compile failed: %w", ErrCorruptCatalog, r.name, err)
		}
		if len(stmts) != 1 {
			return ErrCorruptCatalog
		}
		ct, ok := stmts[0].(*prql.CreateTableStmt)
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
	ct *prql.CreateTableStmt,
	meta sysTableMeta,
) (TableDef, error) {
	cols := make([]ColumnDef, len(ct.Columns))
	var fks []ForeignKeyDef
	var checks []CheckDef
	var pkCols []string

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
			defExprText, err = prql.FormatExpr(c.Default)
			if err != nil {
				return TableDef{}, ErrCorruptCatalog
			}
		}
		colDef := ColumnDef{
			ColumnID:        mc.columnID,
			Name:            c.Name,
			Type:            typ,
			TypeName:        typeName,
			EnumID:          enumID,
			Nullable:        !c.NotNull && !c.PrimaryKey,
			PrimaryKey:      c.PrimaryKey,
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
				return c.Type == prql.TypeInt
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
) error {
	for _, r := range rows {
		if !validateDataPageID(r.rootPageID, schemaRoot, totalPages) {
			return ErrCorruptCatalog
		}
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
		ci, ok := stmts[0].(*prql.CreateIndexStmt)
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
) error {
	for _, r := range rows {
		if r.rootPageID != page.SuperblockPageID && !validateDataPageID(r.rootPageID, schemaRoot, totalPages) {
			return ErrCorruptCatalog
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
		ci, ok := stmts[0].(*prql.CreateIndexStmt)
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
			cv, ok := stmts[0].(*prql.CreateViewStmt)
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

func oneColDefaultSchema(cat *Catalog, col ColumnDef) (*record.Schema, error) {
	recType, ok := prqlTypeToRecordType(col.Type)
	if !ok {
		return nil, fmt.Errorf("unsupported column type %s", col.Type)
	}
	var structSchema *record.Schema
	if recType == record.TypeStruct {
		var err error
		structSchema, err = buildStructSchema(cat, col.TypeName, make(map[string]bool))
		if err != nil {
			return nil, err
		}
	}
	return record.NewSchema([]record.ColumnSpec{{
		Name:         col.Name,
		Type:         recType,
		Nullable:     col.Nullable,
		StructSchema: structSchema,
		EnumID:       col.EnumID,
	}})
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
	keys := make([]prql.IndexKey, len(idx.Keys))
	for i, k := range idx.Keys {
		keys[i] = prql.IndexKey{
			Column:   k.ColumnName,
			Segments: slices.Clone(k.Segments),
			Expr:     k.Expr,
			ExprText: k.ExprText,
		}
	}
	return prql.FormatCanonicalDDL(&prql.CreateIndexStmt{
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
	keys := make([]prql.IndexKey, len(tidx.Columns))
	for i, c := range tidx.Columns {
		keys[i] = prql.IndexKey{Column: c, Segments: []string{c}}
	}
	return prql.FormatCanonicalDDL(&prql.CreateIndexStmt{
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
	ct, ok := stmts[0].(*prql.CreateTableStmt)
	if !ok {
		return "", nil, fmt.Errorf("%w: expected CreateTableStmt, got %T", ErrCorruptCatalog, stmts[0])
	}

	var kept []prql.ColumnDef
	var deferred []prql.ColumnDef
	for _, c := range ct.Columns {
		if deferCols[strings.ToLower(c.Name)] {
			deferred = append(deferred, c)
		} else {
			kept = append(kept, c)
		}
	}
	createDDL, err = prql.FormatCanonicalDDL(&prql.CreateTableStmt{
		Name:               ct.Name,
		Columns:            kept,
		PrimaryKeySegments: ct.PrimaryKeySegments,
	})
	if err != nil {
		return "", nil, err
	}
	tblIdent := prql.FormatIdent(ct.Name)
	for _, dc := range deferred {
		wrapDDL, werr := prql.FormatCanonicalDDL(&prql.CreateTableStmt{
			Name:    "_t",
			Columns: []prql.ColumnDef{dc},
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
		_ = rw.RollbackTo(context.WithoutCancel(ctx), sp)
		_ = rw.ReleaseSavepoint(sp)
		return nil, err
	}
	if err := rw.ReleaseSavepoint(sp); err != nil {
		_ = rw.RollbackTo(context.WithoutCancel(ctx), sp)
		_ = rw.ReleaseSavepoint(sp)
		return nil, err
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

func encodeSysRowForTest(row sysRow) []byte {
	return encodeSysRow(row)
}
