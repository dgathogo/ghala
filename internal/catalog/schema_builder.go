package catalog

import (
	"fmt"
	"math"
	"strings"

	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// Builder constructs and validates an immutable *Catalog snapshot.
type Builder struct {
	epoch      uint64
	schemaRoot page.ID

	enums       []EnumDef
	types       []CompositeDef
	tables      []TableDef
	indexes     []IndexDef
	textIndexes []TextIndexDef
	views       []ViewDef
}

// NewBuilder returns a new Catalog builder at epoch and schemaRoot.
func NewBuilder(epoch uint64, schemaRoot page.ID) *Builder {
	return &Builder{epoch: epoch, schemaRoot: schemaRoot}
}

// BuilderFromCatalog returns a Builder pre-populated with all definitions from cat at newEpoch.
func BuilderFromCatalog(cat *Catalog, newEpoch uint64) *Builder {
	if cat == nil {
		return NewBuilder(newEpoch, 0)
	}
	b := NewBuilder(newEpoch, cat.SchemaRootPageID())
	for _, e := range cat.Enums() {
		b.enums = append(b.enums, *e.clone())
	}
	for _, d := range cat.Types() {
		b.types = append(b.types, *d.clone())
	}
	for _, tbl := range cat.Tables() {
		ct := *tbl.clone()
		b.indexes = append(b.indexes, ct.Indexes...)
		b.textIndexes = append(b.textIndexes, ct.TextIndexes...)
		ct.Indexes = nil
		ct.TextIndexes = nil
		b.tables = append(b.tables, ct)
	}
	for _, v := range cat.Views() {
		b.views = append(b.views, *v.clone())
	}
	return b
}

const (
	maxIdentBytes              = 128
	maxCompositeExpandedFields = 4096
)

func isBuiltinPrimitiveTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "bool", "int", "float", "text", "blob", "date", "time", "timestamp", "uuid", "json",
		"array", "range", "func", "relation", "transform":
		return true
	default:
		return false
	}
}

func checkValidObjectName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty object name", ErrInvalidSchema)
	}
	if len(name) > maxIdentBytes {
		return fmt.Errorf("%w: identifier %q exceeds %d bytes", ErrInvalidSchema, name, maxIdentBytes)
	}
	if strings.HasPrefix(strings.ToLower(name), "information_schema.") {
		return fmt.Errorf("%w: reserved schema prefix in %q", ErrInvalidSchema, name)
	}
	return nil
}

// AddEnum registers an EnumDef on the builder.
func (b *Builder) AddEnum(e EnumDef) error {
	if b == nil {
		return ErrInvalidArgument
	}
	if err := checkValidObjectName(e.Name); err != nil {
		return err
	}
	b.enums = append(b.enums, *e.clone())
	return nil
}

// AddType registers a CompositeDef on the builder.
func (b *Builder) AddType(t CompositeDef) error {
	if b == nil {
		return ErrInvalidArgument
	}
	if err := checkValidObjectName(t.Name); err != nil {
		return err
	}
	b.types = append(b.types, *t.clone())
	return nil
}

// AddTable registers a TableDef on the builder.
func (b *Builder) AddTable(t TableDef) error {
	if b == nil {
		return ErrInvalidArgument
	}
	if err := checkValidObjectName(t.Name); err != nil {
		return err
	}
	ct := *t.clone()
	if len(ct.Indexes) > 0 {
		b.indexes = append(b.indexes, ct.Indexes...)
		ct.Indexes = nil
	}
	if len(ct.TextIndexes) > 0 {
		b.textIndexes = append(b.textIndexes, ct.TextIndexes...)
		ct.TextIndexes = nil
	}
	b.tables = append(b.tables, ct)
	return nil
}

// AddIndex registers an IndexDef on its owning table.
func (b *Builder) AddIndex(idx IndexDef) error {
	if b == nil {
		return ErrInvalidArgument
	}
	if err := checkValidObjectName(idx.Name); err != nil {
		return err
	}
	b.indexes = append(b.indexes, idx.clone())
	return nil
}

// AddTextIndex registers a TextIndexDef on its owning table.
func (b *Builder) AddTextIndex(idx TextIndexDef) error {
	if b == nil {
		return ErrInvalidArgument
	}
	if err := checkValidObjectName(idx.Name); err != nil {
		return err
	}
	b.textIndexes = append(b.textIndexes, idx.clone())
	return nil
}

// AddView registers a ViewDef on the builder.
func (b *Builder) AddView(v ViewDef) error {
	if b == nil {
		return ErrInvalidArgument
	}
	if err := checkValidObjectName(v.Name); err != nil {
		return err
	}
	b.views = append(b.views, *v.clone())
	return nil
}

// SetSchemaRoot overrides the schema root page ID on the builder (e.g., 0 when rebuilding a fresh catalog).
func (b *Builder) SetSchemaRoot(root page.ID) {
	if b != nil {
		b.schemaRoot = root
	}
}

// UpdateTable updates the RootPageID and SequenceVal for table name in the builder.
func (b *Builder) UpdateTable(name string, root page.ID, seqVal int64) bool {
	if b == nil {
		return false
	}
	for i := range b.tables {
		if strings.EqualFold(b.tables[i].Name, name) {
			b.tables[i].RootPageID = root
			b.tables[i].SequenceVal = seqVal
			return true
		}
	}
	return false
}

// UpdateIndexRoot updates the RootPageID for index name on table in the builder.
func (b *Builder) UpdateIndexRoot(table, name string, root page.ID) bool {
	if b == nil {
		return false
	}
	for i := range b.indexes {
		if strings.EqualFold(b.indexes[i].TableName, table) && strings.EqualFold(b.indexes[i].Name, name) {
			b.indexes[i].RootPageID = root
			return true
		}
	}
	return false
}

// UpdateTextIndexRoot updates the RootPageID for full-text index name on table in the builder.
func (b *Builder) UpdateTextIndexRoot(table, name string, root page.ID) bool {
	if b == nil {
		return false
	}
	for i := range b.textIndexes {
		if strings.EqualFold(b.textIndexes[i].TableName, table) && strings.EqualFold(b.textIndexes[i].Name, name) {
			b.textIndexes[i].RootPageID = root
			return true
		}
	}
	return false
}

// Build validates all cross-object references, compiles RecordSchemas, and returns an immutable *Catalog.
func (b *Builder) Build() (*Catalog, error) {
	if b == nil {
		return nil, ErrInvalidArgument
	}
	cat := NewEmptyCatalog(b.epoch, b.schemaRoot)

	if err := b.buildEnums(cat); err != nil {
		return nil, err
	}
	if err := b.buildComposites(cat); err != nil {
		return nil, err
	}
	if err := b.buildTables(cat); err != nil {
		return nil, err
	}
	if err := b.buildIndexes(cat); err != nil {
		return nil, err
	}
	if err := b.buildTextIndexes(cat); err != nil {
		return nil, err
	}
	if err := validatePKBackingIndexes(cat); err != nil {
		return nil, err
	}
	if err := b.validateForeignKeys(cat); err != nil {
		return nil, err
	}
	if err := b.buildViews(cat); err != nil {
		return nil, err
	}
	cat.buildIncomingFKs()
	return cat, nil
}

func (b *Builder) buildEnums(cat *Catalog) error {
	usedIDs := make(map[int]struct{}, len(b.enums))
	maxID := 0
	for _, e := range b.enums {
		if e.ID > maxID {
			maxID = e.ID
		}
	}
	for _, e := range b.enums {
		if err := checkValidObjectName(e.Name); err != nil {
			return err
		}
		if isBuiltinPrimitiveTypeName(e.Name) {
			return fmt.Errorf("%w: enum name %q shadows a built-in type", ErrInvalidSchema, e.Name)
		}
		key := strings.ToLower(e.Name)
		if _, dup := cat.enums[key]; dup {
			return fmt.Errorf("%w: duplicate enum %q", ErrAlreadyExists, e.Name)
		}
		if len(e.Members) == 0 || len(e.Members) > prql.MaxEnumMembers {
			return fmt.Errorf("%w: enum %q member count %d", ErrInvalidSchema, e.Name, len(e.Members))
		}
		seenMembers := make(map[string]struct{}, len(e.Members))
		for _, m := range e.Members {
			if m.Name == "" || len(m.Name) > maxIdentBytes {
				return fmt.Errorf("%w: invalid member name %q in enum %q", ErrInvalidSchema, m.Name, e.Name)
			}
			mk := strings.ToLower(m.Name)
			if _, dup := seenMembers[mk]; dup {
				return fmt.Errorf("%w: duplicate member %q in enum %q", ErrInvalidSchema, m.Name, e.Name)
			}
			seenMembers[mk] = struct{}{}
			if m.Value < math.MinInt16 || m.Value > math.MaxInt16 {
				return fmt.Errorf("%w: enum %q member %q value %d out of int16 range",
					ErrInvalidSchema, e.Name, m.Name, m.Value)
			}
		}
		id := e.ID
		if id == 0 {
			maxID++
			id = maxID
		} else if id < 0 {
			return fmt.Errorf("%w: enum %q invalid ID %d", ErrInvalidSchema, e.Name, id)
		}
		if _, dup := usedIDs[id]; dup {
			return fmt.Errorf("%w: duplicate enum ID %d", ErrInvalidSchema, id)
		}
		usedIDs[id] = struct{}{}

		cloned := e.clone()
		cloned.ID = id
		ddl, err := ir.FormatCanonicalDDL(&ir.CreateEnumStmt{
			Name:    cloned.Name,
			Members: cloned.Members,
		})
		if err != nil {
			return fmt.Errorf("%w: enum %q: %w", ErrInvalidSchema, cloned.Name, err)
		}
		cloned.canonicalDDL = ddl
		cat.enums[key] = cloned
		cat.enumOrder = append(cat.enumOrder, key)
	}
	return nil
}

func (b *Builder) buildComposites(cat *Catalog) error {
	pending := make([]CompositeDef, 0, len(b.types))
	seen := make(map[string]struct{}, len(b.types))
	for _, d := range b.types {
		if err := checkValidObjectName(d.Name); err != nil {
			return err
		}
		if isBuiltinPrimitiveTypeName(d.Name) {
			return fmt.Errorf("%w: type name %q shadows a built-in type", ErrInvalidSchema, d.Name)
		}
		key := strings.ToLower(d.Name)
		if _, isEnum := cat.enums[key]; isEnum {
			return fmt.Errorf("%w: type %q collides with enum", ErrAlreadyExists, d.Name)
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("%w: duplicate type %q", ErrAlreadyExists, d.Name)
		}
		if len(d.Fields) == 0 || len(d.Fields) > prql.MaxColumns {
			return fmt.Errorf("%w: type %q field count %d", ErrInvalidSchema, d.Name, len(d.Fields))
		}
		seen[key] = struct{}{}
		pending = append(pending, *d.clone())
	}

	// Resolve in topological passes so nested composites resolve regardless of input order.
	heights := make(map[string]int, len(pending))
	for len(pending) > 0 {
		progressed := false
		var nextPending []CompositeDef
		for _, d := range pending {
			resolved, ready, err := resolveCompositeDef(cat, d)
			if err != nil {
				return err
			}
			if !ready {
				nextPending = append(nextPending, d)
				continue
			}
			maxSub := 0
			for _, f := range resolved.Fields {
				if f.Type == ir.TypeComposite && f.TypeName != "" {
					if h := heights[strings.ToLower(f.TypeName)]; h > maxSub {
						maxSub = h
					}
				}
			}
			h := maxSub + 1
			if h > record.MaxStructDepth {
				return fmt.Errorf(
					"%w: composite type %q exceeds max nesting depth %d",
					ErrInvalidSchema, resolved.Name, record.MaxStructDepth,
				)
			}
			key := strings.ToLower(resolved.Name)
			heights[key] = h
			cat.types[key] = resolved
			cat.typeOrder = append(cat.typeOrder, key)
			progressed = true
		}
		if !progressed {
			return fmt.Errorf("%w: cyclic or unresolved composite type %q", ErrTypeCycle, pending[0].Name)
		}
		pending = nextPending
	}
	return nil
}

func resolveCompositeDef(cat *Catalog, d CompositeDef) (*CompositeDef, bool, error) {
	seenFields := make(map[string]struct{}, len(d.Fields))
	seenIDs := make(map[int]struct{}, len(d.Fields))
	fields := make([]CompositeFieldDef, len(d.Fields))
	irFields := make([]ir.TypeField, len(d.Fields))

	for i, f := range d.Fields {
		if f.Name == "" || len(f.Name) > maxIdentBytes {
			return nil, false, fmt.Errorf("%w: invalid field name %q in type %q", ErrInvalidSchema, f.Name, d.Name)
		}
		fk := strings.ToLower(f.Name)
		if _, dup := seenFields[fk]; dup {
			return nil, false, fmt.Errorf("%w: duplicate field %q in type %q", ErrInvalidSchema, f.Name, d.Name)
		}
		seenFields[fk] = struct{}{}

		fid := f.FieldID
		if fid == 0 {
			fid = i + 1
		} else if fid < 0 {
			return nil, false, fmt.Errorf("%w: invalid FieldID %d in type %q", ErrInvalidSchema, fid, d.Name)
		}
		if _, dup := seenIDs[fid]; dup {
			return nil, false, fmt.Errorf("%w: duplicate FieldID %d in type %q", ErrInvalidSchema, fid, d.Name)
		}
		seenIDs[fid] = struct{}{}

		typ, typeName, enumID, ready, err := resolveTypeRef(cat, f.Type, f.TypeName)
		if err != nil {
			return nil, false, fmt.Errorf("%w: type %q field %q: %w", ErrInvalidSchema, d.Name, f.Name, err)
		}
		if !ready {
			return nil, false, nil
		}

		fields[i] = CompositeFieldDef{
			FieldID:  fid,
			Name:     f.Name,
			Type:     typ,
			TypeName: typeName,
			EnumID:   enumID,
		}
		irFields[i] = ir.TypeField{
			Name:     f.Name,
			Type:     typ,
			TypeName: typeName,
		}
	}

	ddl, err := ir.FormatCanonicalDDL(&ir.CreateTypeStmt{
		Name:   d.Name,
		Fields: irFields,
	})
	if err != nil {
		return nil, false, fmt.Errorf("%w: type %q: %w", ErrInvalidSchema, d.Name, err)
	}
	return &CompositeDef{
		Name:         d.Name,
		Fields:       fields,
		canonicalDDL: ddl,
	}, true, nil
}

func resolveTypeRef(
	cat *Catalog,
	typ ir.Type,
	typeName string,
) (resolvedType ir.Type, resolvedName string, enumID int, ready bool, err error) {
	if typeName != "" {
		if et, ok := cat.Enum(typeName); ok {
			if typ != ir.TypeUnknown && typ != ir.TypeEnum {
				return ir.TypeUnknown, "", 0, false, fmt.Errorf(
					"%w: type %q is an enum, not %s",
					ErrInvalidSchema, typeName, typ,
				)
			}
			e := cat.enums[strings.ToLower(typeName)]
			return ir.TypeEnum, e.Name, et.ID, true, nil
		}
		if comp, ok := cat.Type(typeName); ok {
			if typ != ir.TypeUnknown && typ != ir.TypeComposite {
				return ir.TypeUnknown, "", 0, false, fmt.Errorf(
					"%w: type %q is a composite, not %s",
					ErrInvalidSchema, typeName, typ,
				)
			}
			return ir.TypeComposite, comp.Name, 0, true, nil
		}
		if typ == ir.TypeUnknown || typ == ir.TypeEnum || typ == ir.TypeComposite {
			// May be a forward-referenced composite during topological sort.
			return typ, typeName, 0, false, nil
		}
	}
	if typ == ir.TypeEnum || typ == ir.TypeComposite {
		return ir.TypeUnknown, "", 0, false, fmt.Errorf("type %s requires a declared TypeName", typ)
	}
	if _, ok := prqlTypeToRecordType(typ); !ok {
		return ir.TypeUnknown, "", 0, false, fmt.Errorf("unsupported column type %s (%q)", typ, typeName)
	}
	if typeName == "" {
		typeName = typ.String()
	}
	return typ, typeName, 0, true, nil
}

func (b *Builder) buildTables(cat *Catalog) error {
	for _, t := range b.tables {
		if err := checkValidObjectName(t.Name); err != nil {
			return err
		}
		key := strings.ToLower(t.Name)
		if _, dup := cat.tables[key]; dup {
			return fmt.Errorf("%w: duplicate table %q", ErrAlreadyExists, t.Name)
		}
		if t.RootPageID == page.SuperblockPageID {
			return fmt.Errorf("%w: table %q requires non-zero RootPageID", ErrInvalidSchema, t.Name)
		}
		if len(t.Columns) == 0 || len(t.Columns) > prql.MaxColumns {
			return fmt.Errorf("%w: table %q column count %d", ErrInvalidSchema, t.Name, len(t.Columns))
		}
		tbl, err := buildValidatedTable(cat, t)
		if err != nil {
			return err
		}
		cat.tables[key] = tbl
		cat.tableOrder = append(cat.tableOrder, key)
	}
	return nil
}

func buildValidatedTable(cat *Catalog, t TableDef) (*TableDef, error) {
	tbl := t.clone()
	seenCols := make(map[string]int, len(tbl.Columns))
	seenIDs := make(map[uint32]struct{}, len(tbl.Columns))
	allZeroIDs := true
	for _, col := range tbl.Columns {
		if col.ColumnID != 0 {
			allZeroIDs = false
			break
		}
	}

	var autoIncCol string
	var maxColID uint32
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		if col.Name == "" || len(col.Name) > maxIdentBytes {
			return nil, fmt.Errorf("%w: invalid column name %q in table %q", ErrInvalidSchema, col.Name, tbl.Name)
		}
		ck := strings.ToLower(col.Name)
		if _, dup := seenCols[ck]; dup {
			return nil, fmt.Errorf("%w: duplicate column %q in table %q", ErrInvalidSchema, col.Name, tbl.Name)
		}
		seenCols[ck] = i

		if allZeroIDs {
			col.ColumnID = uint32(i + 1)
		} else if col.ColumnID == 0 {
			return nil, fmt.Errorf("%w: missing ColumnID on %s.%s", ErrInvalidSchema, tbl.Name, col.Name)
		}
		if _, dup := seenIDs[col.ColumnID]; dup {
			return nil, fmt.Errorf("%w: duplicate ColumnID %d on table %q", ErrInvalidSchema, col.ColumnID, tbl.Name)
		}
		seenIDs[col.ColumnID] = struct{}{}
		if col.ColumnID > maxColID {
			maxColID = col.ColumnID
		}

		typ, typeName, enumID, ready, err := resolveTypeRef(cat, col.Type, col.TypeName)
		if err != nil || !ready {
			if err == nil {
				err = fmt.Errorf("unknown type %q", col.TypeName)
			}
			return nil, fmt.Errorf("%w: %s.%s: %w", ErrInvalidSchema, tbl.Name, col.Name, err)
		}
		col.Type = typ
		col.TypeName = typeName
		col.EnumID = enumID
		if col.PrimaryKey {
			col.Nullable = false
		}
	}
	if tbl.maxColumnID < maxColID {
		tbl.maxColumnID = maxColID
	}

	if err := syncTablePK(tbl, seenCols); err != nil {
		return nil, err
	}
	// Validate Nullable-dependent InitialDefault and AutoIncrement after PKColumns promotion.
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		if col.HasInitialDefault && !col.Nullable && col.InitialDefault.IsNull() {
			return nil, fmt.Errorf("%w: non-nullable column %s.%s cannot have NULL InitialDefault",
				ErrInvalidSchema, tbl.Name, col.Name)
		}
		if col.AutoIncrement {
			if !col.PrimaryKey || col.Type != ir.TypeInt {
				return nil, fmt.Errorf("%w: autoincrement %s.%s must be int primary_key",
					ErrInvalidSchema, tbl.Name, col.Name)
			}
			if autoIncCol != "" {
				return nil, fmt.Errorf("%w: table %q has multiple autoincrement columns", ErrInvalidSchema, tbl.Name)
			}
			autoIncCol = col.Name
		}
	}
	if err := syncTableSequence(tbl, seenCols, autoIncCol); err != nil {
		return nil, err
	}
	if err := syncAndValidateTableChecks(cat, tbl, seenCols); err != nil {
		return nil, err
	}

	rs, err := buildTableRecordSchema(cat, tbl)
	if err != nil {
		return nil, fmt.Errorf("%w: table %q record schema: %w", ErrInvalidSchema, tbl.Name, err)
	}
	tbl.recordSchema = rs

	ddl, err := formatTableCanonicalDDL(cat, tbl)
	if err != nil {
		return nil, fmt.Errorf("%w: table %q canonical DDL: %w", ErrInvalidSchema, tbl.Name, err)
	}
	tbl.canonicalDDL = ddl
	return tbl, nil
}

func syncAndValidateTableChecks(cat *Catalog, tbl *TableDef, seenCols map[string]int) error {
	chkByCol := make(map[string]CheckDef, len(tbl.Checks))
	for _, chk := range tbl.Checks {
		colIdx, ok := seenCols[strings.ToLower(chk.ColumnName)]
		if !ok {
			return fmt.Errorf("%w: check %q references unknown column %q in %q",
				ErrInvalidSchema, chk.Name, chk.ColumnName, tbl.Name)
		}
		col := &tbl.Columns[colIdx]
		ck := strings.ToLower(col.Name)
		if _, dup := chkByCol[ck]; dup {
			return fmt.Errorf("%w: duplicate check constraint on %s.%s", ErrInvalidSchema, tbl.Name, col.Name)
		}
		chkByCol[ck] = chk
		if col.CheckText == "" {
			col.CheckText = chk.ExprText
		} else if chk.ExprText != "" && col.CheckText != chk.ExprText {
			return fmt.Errorf("%w: conflicting check expression on %s.%s", ErrInvalidSchema, tbl.Name, col.Name)
		}
		if col.CheckName == "" && chk.Name != "" {
			col.CheckName = chk.Name
		}
	}

	var synced []CheckDef
	var prqlCols []ir.Column
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		if col.CheckText == "" {
			continue
		}
		if prqlCols == nil {
			prqlCols = cat.TablePRQLColumns(tbl)
		}
		normalized, err := validateTableColumnCheck(cat, tbl, i, prqlCols)
		if err != nil {
			return fmt.Errorf("%w: %s.%s check: %w", ErrInvalidSchema, tbl.Name, col.Name, err)
		}
		col.CheckText = normalized
		if col.CheckName == "" {
			col.CheckName = fmt.Sprintf("chk_%s_%s", tbl.Name, col.Name)
		}
		synced = append(synced, CheckDef{
			Name:       col.CheckName,
			TableName:  tbl.Name,
			ColumnName: col.Name,
			ExprText:   col.CheckText,
		})
	}
	tbl.Checks = synced
	return nil
}

func validateTableColumnCheck(cat *Catalog, tbl *TableDef, targetIdx int, prqlCols []ir.Column) (string, error) {
	col := tbl.Columns[targetIdx]
	expr, err := prql.CompileTableExpr(col.CheckText, tbl.Name, prqlCols, cat)
	if err != nil {
		return "", fmt.Errorf("invalid check expression %q: %w", col.CheckText, err)
	}
	if t := ir.ExprType(expr); t != ir.TypeBool && t != ir.TypeUnknown && t != ir.TypeNull {
		return "", fmt.Errorf("invalid check expression %q: must be boolean, got %s", col.CheckText, t)
	}
	if err := validateExprPurity(expr, true, false); err != nil {
		return "", err
	}
	return ir.FormatExpr(expr)
}

func syncTablePK(tbl *TableDef, seenCols map[string]int) error {
	if len(tbl.PKColumns) == 0 {
		for _, col := range tbl.Columns {
			if col.PrimaryKey {
				tbl.PKColumns = append(tbl.PKColumns, col.Name)
			}
		}
	} else {
		seenPK := make(map[string]struct{}, len(tbl.PKColumns))
		for i, pkName := range tbl.PKColumns {
			idx, ok := seenCols[strings.ToLower(pkName)]
			if !ok {
				return fmt.Errorf("%w: primary key column %q not found in %q", ErrInvalidSchema, pkName, tbl.Name)
			}
			pkKey := strings.ToLower(tbl.Columns[idx].Name)
			if _, dup := seenPK[pkKey]; dup {
				return fmt.Errorf("%w: duplicate primary key column %q", ErrInvalidSchema, pkName)
			}
			seenPK[pkKey] = struct{}{}
			tbl.PKColumns[i] = tbl.Columns[idx].Name
			tbl.Columns[idx].PrimaryKey = true
			tbl.Columns[idx].Nullable = false
		}
		for _, col := range tbl.Columns {
			if col.PrimaryKey {
				if _, ok := seenPK[strings.ToLower(col.Name)]; !ok {
					return fmt.Errorf("%w: conflicting primary key definitions on %q", ErrInvalidSchema, tbl.Name)
				}
			}
		}
	}

	if len(tbl.PKColumns) == 1 {
		idx := seenCols[strings.ToLower(tbl.PKColumns[0])]
		tbl.ClusteredPK = tbl.Columns[idx].Type == ir.TypeInt
	} else {
		tbl.ClusteredPK = false
	}
	return nil
}

func syncTableSequence(tbl *TableDef, seenCols map[string]int, autoIncCol string) error {
	if tbl.SequenceVal < 0 {
		return fmt.Errorf("%w: negative SequenceVal %d on table %q", ErrInvalidSchema, tbl.SequenceVal, tbl.Name)
	}
	if tbl.SequenceCol == "" {
		tbl.SequenceCol = autoIncCol
	} else {
		idx, ok := seenCols[strings.ToLower(tbl.SequenceCol)]
		if !ok || !tbl.Columns[idx].AutoIncrement {
			return fmt.Errorf("%w: SequenceCol %q on %q is not an autoincrement column",
				ErrInvalidSchema, tbl.SequenceCol, tbl.Name)
		}
		tbl.SequenceCol = tbl.Columns[idx].Name
	}
	return nil
}

func buildTableRecordSchema(cat *Catalog, tbl *TableDef) (*record.Schema, error) {
	specs := make([]record.ColumnSpec, len(tbl.Columns))
	for i, col := range tbl.Columns {
		spec, err := cat.BuildSingleColSpec(col.Name, col.Type, col.TypeName, col.Nullable)
		if err != nil {
			return nil, err
		}
		if col.EnumID != 0 {
			spec.EnumID = col.EnumID
		}
		if col.HasInitialDefault {
			spec.InitialDefault = col.InitialDefault.Clone()
		}
		specs[i] = spec
	}
	return record.NewSchema(specs)
}

// BuildSingleColSpec builds a record.ColumnSpec for a column or struct field, resolving
// enum IDs and nested composite struct schemas from c.
func (c *Catalog) BuildSingleColSpec(
	name string,
	colType ir.Type,
	typeName string,
	nullable bool,
) (record.ColumnSpec, error) {
	recType, ok := prqlTypeToRecordType(colType)
	if !ok {
		return record.ColumnSpec{}, fmt.Errorf("unsupported column type %s", colType)
	}
	var structSchema *record.Schema
	if recType == record.TypeStruct {
		var err error
		budget := maxCompositeExpandedFields
		structSchema, _, err = buildStructSchema(
			c,
			typeName,
			1,
			&budget,
			make(map[string]bool),
			make(map[string]structMemoEntry),
		)
		if err != nil {
			return record.ColumnSpec{}, err
		}
	}
	spec := record.ColumnSpec{
		Name:         name,
		Type:         recType,
		Nullable:     nullable,
		StructSchema: structSchema,
	}
	if recType == record.TypeEnum && typeName != "" && c != nil {
		if et, ok := c.Enum(typeName); ok {
			spec.EnumID = et.ID
		}
	}
	return spec, nil
}

type structMemoEntry struct {
	schema   *record.Schema
	expanded int
}

func buildStructSchema(
	cat *Catalog,
	typeName string,
	depth int,
	budget *int,
	visited map[string]bool,
	memo map[string]structMemoEntry,
) (*record.Schema, int, error) {
	if depth > record.MaxStructDepth {
		return nil, 0, fmt.Errorf(
			"%w: composite type %q exceeds max nesting depth %d",
			ErrInvalidSchema, typeName, record.MaxStructDepth,
		)
	}
	key := strings.ToLower(typeName)
	if visited[key] {
		return nil, 0, ErrTypeCycle
	}
	if cached, ok := memo[key]; ok {
		*budget -= cached.expanded
		if *budget < 0 {
			return nil, 0, fmt.Errorf("%w: composite type %q exceeds expansion limit", ErrInvalidSchema, typeName)
		}
		return cached.schema, cached.expanded, nil
	}
	if cat == nil {
		return nil, 0, fmt.Errorf("%w: unknown composite type %q", ErrInvalidSchema, typeName)
	}
	comp, ok := cat.Type(typeName)
	if !ok {
		return nil, 0, fmt.Errorf("%w: unknown composite type %q", ErrInvalidSchema, typeName)
	}
	*budget -= len(comp.Fields)
	if *budget < 0 {
		return nil, 0, fmt.Errorf("%w: composite type %q exceeds expansion limit", ErrInvalidSchema, typeName)
	}
	visited[key] = true
	defer delete(visited, key)

	totalExpanded := len(comp.Fields)
	specs := make([]record.ColumnSpec, len(comp.Fields))
	for i, f := range comp.Fields {
		recType, ok := prqlTypeToRecordType(f.Type)
		if !ok {
			return nil, 0, fmt.Errorf("unsupported struct field type %s", f.Type)
		}
		var subSchema *record.Schema
		if recType == record.TypeStruct {
			var subExp int
			var err error
			subSchema, subExp, err = buildStructSchema(cat, f.TypeName, depth+1, budget, visited, memo)
			if err != nil {
				return nil, 0, err
			}
			totalExpanded = min(totalExpanded+subExp, maxCompositeExpandedFields+1)
		}
		specs[i] = record.ColumnSpec{
			Name:         f.Name,
			Type:         recType,
			Nullable:     true,
			StructSchema: subSchema,
			EnumID:       f.EnumID,
		}
	}
	rs, err := record.NewSchema(specs)
	if err != nil {
		return nil, 0, err
	}
	memo[key] = structMemoEntry{schema: rs, expanded: totalExpanded}
	return rs, totalExpanded, nil
}

func prqlTypeToRecordType(t ir.Type) (record.Type, bool) {
	switch t {
	case ir.TypeBool:
		return record.TypeBool, true
	case ir.TypeInt:
		return record.TypeInt, true
	case ir.TypeFloat:
		return record.TypeFloat, true
	case ir.TypeText:
		return record.TypeText, true
	case ir.TypeBlob:
		return record.TypeBlob, true
	case ir.TypeDate:
		return record.TypeDate, true
	case ir.TypeTime:
		return record.TypeTime, true
	case ir.TypeTimestamp:
		return record.TypeTimestamp, true
	case ir.TypeUUID:
		return record.TypeUUID, true
	case ir.TypeEnum:
		return record.TypeEnum, true
	case ir.TypeJSON:
		return record.TypeJSON, true
	case ir.TypeComposite:
		return record.TypeStruct, true
	default:
		return 0, false
	}
}

func formatTableCanonicalDDL(cat *Catalog, tbl *TableDef) (string, error) {
	fkByCol := make(map[string]*ir.ForeignKey, len(tbl.ForeignKeys))
	for _, fk := range tbl.ForeignKeys {
		fkByCol[strings.ToLower(fk.ColumnName)] = &ir.ForeignKey{
			Table:          fk.ReferencedTable,
			TableSegments:  []string{fk.ReferencedTable},
			Column:         fk.ReferencedColumn,
			ColumnSegments: []string{fk.ReferencedColumn},
			OnDelete:       fk.OnDelete,
		}
	}

	cols := make([]ir.ColumnDef, len(tbl.Columns))
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		var defExpr ir.Expr
		if col.HasDefault {
			if col.DefaultExpr != nil {
				defExpr = col.DefaultExpr
				if col.DefaultExprText == "" {
					text, err := ir.FormatExpr(defExpr)
					if err != nil {
						return "", err
					}
					col.DefaultExprText = text
				}
			} else if col.DefaultExprText != "" {
				var err error
				defExpr, err = compileDefaultExpr(cat, col.Type, col.TypeName, col.DefaultExprText)
				if err != nil {
					return "", err
				}
				col.DefaultExpr = defExpr
			} else {
				return "", fmt.Errorf("%w: %s.%s has HasDefault=true with empty default expression",
					ErrInvalidSchema, tbl.Name, col.Name)
			}
			if err := validateExprPurity(defExpr, false, true); err != nil {
				return "", fmt.Errorf("%w: %s.%s default: %w", ErrInvalidSchema, tbl.Name, col.Name, err)
			}
			if !col.Nullable {
				if lit, isLit := defExpr.(*ir.Literal); isLit && (lit.Type == ir.TypeNull || lit.Value == nil) {
					return "", fmt.Errorf("%w: non-nullable column %s.%s cannot default to null",
						ErrInvalidSchema, tbl.Name, col.Name)
				}
			}
		}
		if col.CheckText != "" && col.CheckName == "" {
			col.CheckName = fmt.Sprintf("chk_%s_%s", tbl.Name, col.Name)
		}
		typeName := col.TypeName
		if typeName == "" {
			typeName = col.Type.String()
		}
		cols[i] = ir.ColumnDef{
			Name:          col.Name,
			Type:          col.Type,
			TypeName:      typeName,
			PrimaryKey:    col.PrimaryKey,
			NotNull:       !col.Nullable && !col.PrimaryKey,
			Unique:        col.Unique,
			AutoIncrement: col.AutoIncrement,
			Default:       defExpr,
			References:    fkByCol[strings.ToLower(col.Name)],
			CheckText:     col.CheckText,
		}
	}

	pkSegs := make([][]string, len(tbl.PKColumns))
	for i, pk := range tbl.PKColumns {
		pkSegs[i] = []string{pk}
	}
	return ir.FormatCanonicalDDL(&ir.CreateTableStmt{
		Name:               tbl.Name,
		NameSegments:       []string{tbl.Name},
		Columns:            cols,
		PrimaryKeySegments: pkSegs,
	})
}

func compileDefaultExpr(cat *Catalog, targetType ir.Type, typeName, exprText string) (ir.Expr, error) {
	expr, err := prql.CompileDefaultExpr(exprText, targetType, typeName, cat)
	if err != nil {
		return nil, fmt.Errorf("invalid default expression %q: %w", exprText, err)
	}
	return expr, nil
}
