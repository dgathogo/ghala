package catalog

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

// ColumnDef describes an immutable column on a TableDef.
type ColumnDef struct {
	ColumnID          uint32
	Name              string
	Type              prql.Type
	TypeName          string
	EnumID            int
	Nullable          bool
	PrimaryKey        bool
	AutoIncrement     bool
	Unique            bool
	DefaultExprText   string
	HasDefault        bool
	DefaultExpr       prql.Expr
	InitialDefault    record.Value
	HasInitialDefault bool
	CheckText         string
	CheckName         string
}

func (c ColumnDef) clone() ColumnDef {
	out := c
	if c.HasInitialDefault {
		out.InitialDefault = c.InitialDefault.Clone()
	}
	return out
}

// IndexKeyDef describes a single key component in a B+Tree index.
type IndexKeyDef struct {
	ColumnName string
	Segments   []string
	ExprText   string
	Expr       prql.Expr
}

func (k IndexKeyDef) clone() IndexKeyDef {
	out := k
	out.Segments = slices.Clone(k.Segments)
	return out
}

// IndexDef describes a secondary, unique, covering, or PK-backing B+Tree index.
type IndexDef struct {
	Name        string
	TableName   string
	RootPageID  page.ID
	Unique      bool
	Keys        []IndexKeyDef
	Include     []string
	IsPKBacking bool
}

func (idx IndexDef) clone() IndexDef {
	out := idx
	out.Keys = make([]IndexKeyDef, len(idx.Keys))
	for i, k := range idx.Keys {
		out.Keys[i] = k.clone()
	}
	out.Include = slices.Clone(idx.Include)
	return out
}

// TextIndexDef describes a full-text index on a table.
type TextIndexDef struct {
	Name       string
	TableName  string
	RootPageID page.ID
	Columns    []string
	Tokenizer  string
}

func (t TextIndexDef) clone() TextIndexDef {
	out := t
	out.Columns = slices.Clone(t.Columns)
	return out
}

// ForeignKeyDef describes a column-level foreign-key constraint.
type ForeignKeyDef struct {
	Name             string
	TableName        string
	ColumnName       string
	ReferencedTable  string
	ReferencedColumn string
	OnDelete         string
}

// CheckDef describes a column-level CHECK predicate.
type CheckDef struct {
	Name       string
	TableName  string
	ColumnName string
	ExprText   string
}

// TableDef describes an immutable persistent table definition.
type TableDef struct {
	Name         string
	RootPageID   page.ID
	ClusteredPK  bool
	PKColumns    []string
	Columns      []ColumnDef
	Indexes      []IndexDef
	TextIndexes  []TextIndexDef
	ForeignKeys  []ForeignKeyDef
	Checks       []CheckDef
	SequenceCol  string
	SequenceVal  int64
	recordSchema *record.Schema
	maxColumnID  uint32
	canonicalDDL string
}

// RecordSchema returns the immutable Row Format v1 schema for t.
func (t *TableDef) RecordSchema() *record.Schema {
	if t == nil {
		return nil
	}
	return t.recordSchema
}

// CanonicalDDL returns the normalized `create table` DDL string for t.
func (t *TableDef) CanonicalDDL() string {
	if t == nil {
		return ""
	}
	return t.canonicalDDL
}

// Column looks up a column by name (case-insensitive), returning a safe copy and 0-based index.
func (t *TableDef) Column(name string) (ColumnDef, int, bool) {
	if t == nil {
		return ColumnDef{}, -1, false
	}
	for i := range t.Columns {
		if strings.EqualFold(t.Columns[i].Name, name) {
			return t.Columns[i].clone(), i, true
		}
	}
	return ColumnDef{}, -1, false
}

func (t *TableDef) clone() *TableDef {
	if t == nil {
		return nil
	}
	out := *t
	out.PKColumns = slices.Clone(t.PKColumns)
	out.Columns = make([]ColumnDef, len(t.Columns))
	for i, c := range t.Columns {
		out.Columns[i] = c.clone()
	}
	out.Indexes = make([]IndexDef, len(t.Indexes))
	for i, idx := range t.Indexes {
		out.Indexes[i] = idx.clone()
	}
	out.TextIndexes = make([]TextIndexDef, len(t.TextIndexes))
	for i, tidx := range t.TextIndexes {
		out.TextIndexes[i] = tidx.clone()
	}
	out.ForeignKeys = slices.Clone(t.ForeignKeys)
	out.Checks = slices.Clone(t.Checks)
	return &out
}

// ViewDef describes a persistent PRQL view.
type ViewDef struct {
	Name              string
	CanonicalQuery    string
	Columns           []prql.Column
	ReferencedObjects []string
	canonicalDDL      string
}

func (v *ViewDef) clone() *ViewDef {
	if v == nil {
		return nil
	}
	out := *v
	out.Columns = clonePRQLColumns(v.Columns)
	out.ReferencedObjects = slices.Clone(v.ReferencedObjects)
	return &out
}

// CanonicalDDL returns the normalized `create view` DDL string for v.
func (v *ViewDef) CanonicalDDL() string {
	if v == nil {
		return ""
	}
	return v.canonicalDDL
}

// CompositeFieldDef describes one field of a declared composite type.
type CompositeFieldDef struct {
	FieldID  int
	Name     string
	Type     prql.Type
	TypeName string
	EnumID   int
}

// CompositeDef describes a declared composite (struct) type.
type CompositeDef struct {
	Name         string
	Fields       []CompositeFieldDef
	canonicalDDL string
}

func (d *CompositeDef) clone() *CompositeDef {
	if d == nil {
		return nil
	}
	out := *d
	out.Fields = slices.Clone(d.Fields)
	return &out
}

// CanonicalDDL returns the normalized `create type` DDL string for d.
func (d *CompositeDef) CanonicalDDL() string {
	if d == nil {
		return ""
	}
	return d.canonicalDDL
}

// EnumDef describes a declared enumeration type.
type EnumDef struct {
	ID           int
	Name         string
	Members      []prql.EnumMember
	canonicalDDL string
}

func (e *EnumDef) clone() *EnumDef {
	if e == nil {
		return nil
	}
	out := *e
	out.Members = slices.Clone(e.Members)
	return &out
}

// CanonicalDDL returns the normalized `create enum` DDL string for e.
func (e *EnumDef) CanonicalDDL() string {
	if e == nil {
		return ""
	}
	return e.canonicalDDL
}

type indexLookup struct {
	idx *IndexDef
	tbl *TableDef
}

type textIndexLookup struct {
	idx *TextIndexDef
	tbl *TableDef
}

type sysObjKey struct {
	kind SysRowKind
	name string
}

// Catalog is an immutable, epoch-keyed schema snapshot implementing prql.SchemaProvider.
type Catalog struct {
	epoch            uint64
	schemaRootPageID page.ID

	tables      map[string]*TableDef
	tableOrder  []string
	views       map[string]*ViewDef
	viewOrder   []string
	types       map[string]*CompositeDef
	typeOrder   []string
	enums       map[string]*EnumDef
	enumOrder   []string
	indexes     map[string]indexLookup
	textIndexes map[string]textIndexLookup

	sysKeys   map[sysObjKey]int64
	maxSysKey int64

	prqlColsMu sync.RWMutex
	prqlCols   map[string][]prql.Column
}

var _ prql.SchemaProvider = (*Catalog)(nil)

// NewEmptyCatalog returns an empty immutable Catalog at the given epoch and root.
func NewEmptyCatalog(epoch uint64, schemaRoot page.ID) *Catalog {
	return &Catalog{
		epoch:            epoch,
		schemaRootPageID: schemaRoot,
		tables:           make(map[string]*TableDef),
		views:            make(map[string]*ViewDef),
		types:            make(map[string]*CompositeDef),
		enums:            make(map[string]*EnumDef),
		indexes:          make(map[string]indexLookup),
		textIndexes:      make(map[string]textIndexLookup),
		sysKeys:          make(map[sysObjKey]int64),
	}
}

// Epoch returns the SchemaEpoch associated with this catalog snapshot.
func (c *Catalog) Epoch() uint64 {
	if c == nil {
		return 0
	}
	return c.epoch
}

// SchemaRootPageID returns the sys_schema B+Tree root page ID for this snapshot.
func (c *Catalog) SchemaRootPageID() page.ID {
	if c == nil {
		return 0
	}
	return c.schemaRootPageID
}

// Table looks up a base table by name (case-insensitive).
// The returned *TableDef is an immutable snapshot object and must be treated as read-only.
func (c *Catalog) Table(name string) (*TableDef, bool) {
	if c == nil {
		return nil, false
	}
	t, ok := c.tables[strings.ToLower(name)]
	return t, ok
}

// Tables returns all base tables in deterministic order.
// Returned *TableDef elements are immutable snapshot objects and must be treated as read-only.
func (c *Catalog) Tables() []*TableDef {
	if c == nil || len(c.tableOrder) == 0 {
		return nil
	}
	out := make([]*TableDef, 0, len(c.tableOrder))
	for _, k := range c.tableOrder {
		if t, ok := c.tables[k]; ok {
			out = append(out, t)
		}
	}
	return out
}

// View looks up a view by name (case-insensitive).
// The returned *ViewDef is an immutable snapshot object and must be treated as read-only.
func (c *Catalog) View(name string) (*ViewDef, bool) {
	if c == nil {
		return nil, false
	}
	v, ok := c.views[strings.ToLower(name)]
	return v, ok
}

// Views returns all views in deterministic order.
// Returned *ViewDef elements are immutable snapshot objects and must be treated as read-only.
func (c *Catalog) Views() []*ViewDef {
	if c == nil || len(c.viewOrder) == 0 {
		return nil
	}
	out := make([]*ViewDef, 0, len(c.viewOrder))
	for _, k := range c.viewOrder {
		if v, ok := c.views[k]; ok {
			out = append(out, v)
		}
	}
	return out
}

// Type looks up a composite type by name (case-insensitive).
// The returned *CompositeDef is an immutable snapshot object and must be treated as read-only.
func (c *Catalog) Type(name string) (*CompositeDef, bool) {
	if c == nil {
		return nil, false
	}
	d, ok := c.types[strings.ToLower(name)]
	return d, ok
}

// Types returns all composite types in deterministic order.
// Returned *CompositeDef elements are immutable snapshot objects and must be treated as read-only.
func (c *Catalog) Types() []*CompositeDef {
	if c == nil || len(c.typeOrder) == 0 {
		return nil
	}
	out := make([]*CompositeDef, 0, len(c.typeOrder))
	for _, k := range c.typeOrder {
		if d, ok := c.types[k]; ok {
			out = append(out, d)
		}
	}
	return out
}

// Enum implements prql.SchemaProvider.Enum.
func (c *Catalog) Enum(name string) (prql.EnumType, bool) {
	if c == nil {
		return prql.EnumType{}, false
	}
	e, ok := c.enums[strings.ToLower(name)]
	if !ok {
		return prql.EnumType{}, false
	}
	return prql.EnumType{
		ID:      e.ID,
		Members: slices.Clone(e.Members),
	}, true
}

// Enums returns all declared enum definitions in deterministic order.
// Returned *EnumDef elements are immutable snapshot objects and must be treated as read-only.
func (c *Catalog) Enums() []*EnumDef {
	if c == nil || len(c.enumOrder) == 0 {
		return nil
	}
	out := make([]*EnumDef, 0, len(c.enumOrder))
	for _, k := range c.enumOrder {
		if e, ok := c.enums[k]; ok {
			out = append(out, e)
		}
	}
	return out
}

// Index looks up a B+Tree index by name along with its owning table.
// Returned pointers are immutable snapshot objects and must be treated as read-only.
func (c *Catalog) Index(name string) (*IndexDef, *TableDef, bool) {
	if c == nil {
		return nil, nil, false
	}
	entry, ok := c.indexes[strings.ToLower(name)]
	if !ok {
		return nil, nil, false
	}
	return entry.idx, entry.tbl, true
}

// TextIndex looks up a full-text index by name along with its owning table.
// Returned pointers are immutable snapshot objects and must be treated as read-only.
func (c *Catalog) TextIndex(name string) (*TextIndexDef, *TableDef, bool) {
	if c == nil {
		return nil, nil, false
	}
	entry, ok := c.textIndexes[strings.ToLower(name)]
	if !ok {
		return nil, nil, false
	}
	return entry.idx, entry.tbl, true
}

// Schema implements prql.SchemaProvider.Schema across base tables, views, and virtual tables.
// The returned slice references cached snapshot metadata and must be treated as read-only by callers.
func (c *Catalog) Schema(name string) ([]prql.Column, error) {
	if vt, ok := LookupVirtualTable(name); ok {
		return vt.Columns, nil
	}
	if tbl, ok := c.Table(name); ok {
		key := strings.ToLower(name)
		c.prqlColsMu.RLock()
		cached, hit := c.prqlCols[key]
		c.prqlColsMu.RUnlock()
		if hit {
			return cached, nil
		}
		cols := c.tablePRQLColumns(tbl)
		c.prqlColsMu.Lock()
		if c.prqlCols == nil {
			c.prqlCols = make(map[string][]prql.Column, len(c.tables))
		}
		if existing, dup := c.prqlCols[key]; dup {
			c.prqlColsMu.Unlock()
			return existing, nil
		}
		c.prqlCols[key] = cols
		c.prqlColsMu.Unlock()
		return cols, nil
	}
	if v, ok := c.View(name); ok {
		return clonePRQLColumns(v.Columns), nil
	}
	return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
}

func (c *Catalog) tablePRQLColumns(tbl *TableDef) []prql.Column {
	cols := make([]prql.Column, len(tbl.Columns))
	for i, col := range tbl.Columns {
		pc := prql.Column{
			Name:       col.Name,
			Segments:   []string{col.Name},
			Type:       col.Type,
			TypeName:   col.TypeName,
			EnumID:     col.EnumID,
			PrimaryKey: col.PrimaryKey,
			Unique:     col.Unique,
		}
		if col.Type == prql.TypeComposite && col.TypeName != "" {
			if fields, ok := c.Composite(col.TypeName); ok {
				pc.Fields = fields
			}
		}
		cols[i] = pc
	}
	return cols
}

// UniqueConstraints implements prql.SchemaProvider.UniqueConstraints.
func (c *Catalog) UniqueConstraints(table string) ([][]string, bool) {
	tbl, ok := c.Table(table)
	if !ok {
		return nil, false
	}
	var out [][]string
	seen := make(map[string]struct{})
	addSet := func(cols []string) {
		if len(cols) == 0 {
			return
		}
		norm := make([]string, len(cols))
		for i, col := range cols {
			norm[i] = strings.ToLower(col)
		}
		slices.Sort(norm)
		key := strings.Join(norm, "\x00")
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, slices.Clone(cols))
	}

	if len(tbl.PKColumns) > 0 {
		addSet(tbl.PKColumns)
	}
	for _, col := range tbl.Columns {
		if col.Unique {
			addSet([]string{col.Name})
		}
	}
	for _, idx := range tbl.Indexes {
		if !idx.Unique || len(idx.Keys) == 0 {
			continue
		}
		allCols := true
		keyCols := make([]string, len(idx.Keys))
		for i, k := range idx.Keys {
			if k.Expr != nil || k.ExprText != "" {
				allCols = false
				break
			}
			if len(k.Segments) > 0 {
				keyCols[i] = strings.Join(k.Segments, ".")
			} else {
				keyCols[i] = k.ColumnName
			}
		}
		if allCols {
			addSet(keyCols)
		}
	}
	return out, true
}

// Composite implements prql.SchemaProvider.Composite, recursively populating nested Fields.
func (c *Catalog) Composite(name string) ([]prql.Column, bool) {
	if c == nil {
		return nil, false
	}
	visited := make(map[string]bool)
	return c.compositeRecursive(name, visited)
}

func (c *Catalog) compositeRecursive(name string, visited map[string]bool) ([]prql.Column, bool) {
	key := strings.ToLower(name)
	if visited[key] {
		return nil, false
	}
	comp, ok := c.types[key]
	if !ok {
		return nil, false
	}
	visited[key] = true
	defer delete(visited, key)

	cols := make([]prql.Column, len(comp.Fields))
	for i, f := range comp.Fields {
		col := prql.Column{
			Name:     f.Name,
			Segments: []string{f.Name},
			Type:     f.Type,
			TypeName: f.TypeName,
			EnumID:   f.EnumID,
			FieldID:  f.FieldID,
		}
		if col.Type == prql.TypeEnum && col.EnumID == 0 && col.TypeName != "" {
			if et, ok := c.Enum(col.TypeName); ok {
				col.EnumID = et.ID
			}
		}
		if col.Type == prql.TypeComposite && col.TypeName != "" {
			if subFields, ok := c.compositeRecursive(col.TypeName, visited); ok {
				col.Fields = subFields
			}
		}
		cols[i] = col
	}
	return cols, true
}

func clonePRQLColumn(c prql.Column) prql.Column {
	out := c
	out.Segments = slices.Clone(c.Segments)
	out.Fields = clonePRQLColumns(c.Fields)
	return out
}

func clonePRQLColumns(cols []prql.Column) []prql.Column {
	if len(cols) == 0 {
		return nil
	}
	out := make([]prql.Column, len(cols))
	for i, c := range cols {
		out[i] = clonePRQLColumn(c)
	}
	return out
}

func (c *Catalog) withRootAndKeys(root page.ID, keys map[sysObjKey]int64, maxKey int64) *Catalog {
	out := &Catalog{
		epoch:            c.epoch,
		schemaRootPageID: root,
		tables:           make(map[string]*TableDef, len(c.tables)),
		tableOrder:       slices.Clone(c.tableOrder),
		views:            make(map[string]*ViewDef, len(c.views)),
		viewOrder:        slices.Clone(c.viewOrder),
		types:            make(map[string]*CompositeDef, len(c.types)),
		typeOrder:        slices.Clone(c.typeOrder),
		enums:            make(map[string]*EnumDef, len(c.enums)),
		enumOrder:        slices.Clone(c.enumOrder),
		indexes:          make(map[string]indexLookup, len(c.indexes)),
		textIndexes:      make(map[string]textIndexLookup, len(c.textIndexes)),
		sysKeys:          make(map[sysObjKey]int64, len(keys)),
		maxSysKey:        maxKey,
	}
	for k, e := range c.enums {
		out.enums[k] = e.clone()
	}
	for k, d := range c.types {
		out.types[k] = d.clone()
	}
	for k, v := range c.views {
		out.views[k] = v.clone()
	}
	for k, tbl := range c.tables {
		clonedTbl := tbl.clone()
		out.tables[k] = clonedTbl
		for i := range clonedTbl.Indexes {
			out.indexes[strings.ToLower(clonedTbl.Indexes[i].Name)] = indexLookup{
				idx: &clonedTbl.Indexes[i],
				tbl: clonedTbl,
			}
		}
		for i := range clonedTbl.TextIndexes {
			out.textIndexes[strings.ToLower(clonedTbl.TextIndexes[i].Name)] = textIndexLookup{
				idx: &clonedTbl.TextIndexes[i],
				tbl: clonedTbl,
			}
		}
	}
	maps.Copy(out.sysKeys, keys)
	return out
}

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

const maxIdentBytes = 128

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
	if err := b.validateForeignKeys(cat); err != nil {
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
	if err := b.buildViews(cat); err != nil {
		return nil, err
	}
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
		ddl, err := prql.FormatCanonicalDDL(&prql.CreateEnumStmt{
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
			key := strings.ToLower(resolved.Name)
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
	irFields := make([]prql.TypeField, len(d.Fields))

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
		irFields[i] = prql.TypeField{
			Name:     f.Name,
			Type:     typ,
			TypeName: typeName,
		}
	}

	ddl, err := prql.FormatCanonicalDDL(&prql.CreateTypeStmt{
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
	typ prql.Type,
	typeName string,
) (resolvedType prql.Type, resolvedName string, enumID int, ready bool, err error) {
	if typeName != "" {
		if et, ok := cat.Enum(typeName); ok {
			e := cat.enums[strings.ToLower(typeName)]
			return prql.TypeEnum, e.Name, et.ID, true, nil
		}
		if comp, ok := cat.Type(typeName); ok {
			return prql.TypeComposite, comp.Name, 0, true, nil
		}
		if typ == prql.TypeUnknown || typ == prql.TypeEnum || typ == prql.TypeComposite {
			// May be a forward-referenced composite during topological sort.
			return typ, typeName, 0, false, nil
		}
	}
	if typ == prql.TypeEnum || typ == prql.TypeComposite {
		return prql.TypeUnknown, "", 0, false, fmt.Errorf("type %s requires a declared TypeName", typ)
	}
	if _, ok := prqlTypeToRecordType(typ); !ok {
		return prql.TypeUnknown, "", 0, false, fmt.Errorf("unsupported column type %s (%q)", typ, typeName)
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
		if col.HasInitialDefault && !col.Nullable && col.InitialDefault.IsNull() {
			return nil, fmt.Errorf("%w: non-nullable column %s.%s cannot have NULL InitialDefault",
				ErrInvalidSchema, tbl.Name, col.Name)
		}
		if col.AutoIncrement {
			if !col.PrimaryKey || col.Type != prql.TypeInt {
				return nil, fmt.Errorf("%w: autoincrement %s.%s must be int primary_key",
					ErrInvalidSchema, tbl.Name, col.Name)
			}
			if autoIncCol != "" {
				return nil, fmt.Errorf("%w: table %q has multiple autoincrement columns", ErrInvalidSchema, tbl.Name)
			}
			autoIncCol = col.Name
		}
	}
	if tbl.maxColumnID < maxColID {
		tbl.maxColumnID = maxColID
	}

	if err := syncTablePKAndSequence(tbl, seenCols, autoIncCol); err != nil {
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
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		if col.CheckText == "" {
			continue
		}
		normalized, err := validateTableColumnCheck(cat, tbl, i)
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

func validateTableColumnCheck(cat *Catalog, tbl *TableDef, targetIdx int) (string, error) {
	var b strings.Builder
	b.WriteString("create table __chk_probe { ")
	for i, col := range tbl.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		typeName := col.TypeName
		if typeName == "" {
			typeName = col.Type.String()
		}
		b.WriteString(prql.FormatIdent(col.Name))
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
		return "", fmt.Errorf("invalid check expression %q: %w", tbl.Columns[targetIdx].CheckText, err)
	}
	if len(stmts) != 1 {
		return "", fmt.Errorf("invalid check expression %q", tbl.Columns[targetIdx].CheckText)
	}
	ct, ok := stmts[0].(*prql.CreateTableStmt)
	if !ok || targetIdx >= len(ct.Columns) {
		return "", fmt.Errorf("invalid check expression %q", tbl.Columns[targetIdx].CheckText)
	}
	return ct.Columns[targetIdx].CheckText, nil
}

func syncTablePKAndSequence(tbl *TableDef, seenCols map[string]int, autoIncCol string) error {
	if len(tbl.PKColumns) == 0 {
		for _, col := range tbl.Columns {
			if col.PrimaryKey {
				tbl.PKColumns = append(tbl.PKColumns, col.Name)
			}
		}
	} else {
		for i, pkName := range tbl.PKColumns {
			idx, ok := seenCols[strings.ToLower(pkName)]
			if !ok {
				return fmt.Errorf("%w: primary key column %q not found in %q", ErrInvalidSchema, pkName, tbl.Name)
			}
			tbl.PKColumns[i] = tbl.Columns[idx].Name
			tbl.Columns[idx].PrimaryKey = true
			tbl.Columns[idx].Nullable = false
		}
	}

	if len(tbl.PKColumns) == 1 {
		idx := seenCols[strings.ToLower(tbl.PKColumns[0])]
		tbl.ClusteredPK = tbl.Columns[idx].Type == prql.TypeInt
	} else {
		tbl.ClusteredPK = false
	}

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
		spec := record.ColumnSpec{
			Name:         col.Name,
			Type:         recType,
			Nullable:     col.Nullable,
			StructSchema: structSchema,
			EnumID:       col.EnumID,
		}
		if col.HasInitialDefault {
			spec.InitialDefault = col.InitialDefault.Clone()
		}
		specs[i] = spec
	}
	return record.NewSchema(specs)
}

func buildStructSchema(cat *Catalog, typeName string, visited map[string]bool) (*record.Schema, error) {
	key := strings.ToLower(typeName)
	if visited[key] {
		return nil, ErrTypeCycle
	}
	comp, ok := cat.Type(typeName)
	if !ok {
		return nil, fmt.Errorf("unknown composite type %q", typeName)
	}
	visited[key] = true
	defer delete(visited, key)

	specs := make([]record.ColumnSpec, len(comp.Fields))
	for i, f := range comp.Fields {
		recType, ok := prqlTypeToRecordType(f.Type)
		if !ok {
			return nil, fmt.Errorf("unsupported struct field type %s", f.Type)
		}
		var subSchema *record.Schema
		if recType == record.TypeStruct {
			var err error
			subSchema, err = buildStructSchema(cat, f.TypeName, visited)
			if err != nil {
				return nil, err
			}
		}
		specs[i] = record.ColumnSpec{
			Name:         f.Name,
			Type:         recType,
			Nullable:     true,
			StructSchema: subSchema,
			EnumID:       f.EnumID,
		}
	}
	return record.NewSchema(specs)
}

func prqlTypeToRecordType(t prql.Type) (record.Type, bool) {
	switch t {
	case prql.TypeBool:
		return record.TypeBool, true
	case prql.TypeInt:
		return record.TypeInt, true
	case prql.TypeFloat:
		return record.TypeFloat, true
	case prql.TypeText:
		return record.TypeText, true
	case prql.TypeBlob:
		return record.TypeBlob, true
	case prql.TypeDate:
		return record.TypeDate, true
	case prql.TypeTime:
		return record.TypeTime, true
	case prql.TypeTimestamp:
		return record.TypeTimestamp, true
	case prql.TypeUUID:
		return record.TypeUUID, true
	case prql.TypeEnum:
		return record.TypeEnum, true
	case prql.TypeJSON:
		return record.TypeJSON, true
	case prql.TypeComposite:
		return record.TypeStruct, true
	default:
		return 0, false
	}
}

func formatTableCanonicalDDL(cat *Catalog, tbl *TableDef) (string, error) {
	fkByCol := make(map[string]*prql.ForeignKey, len(tbl.ForeignKeys))
	for _, fk := range tbl.ForeignKeys {
		fkByCol[strings.ToLower(fk.ColumnName)] = &prql.ForeignKey{
			Table:          fk.ReferencedTable,
			TableSegments:  []string{fk.ReferencedTable},
			Column:         fk.ReferencedColumn,
			ColumnSegments: []string{fk.ReferencedColumn},
			OnDelete:       fk.OnDelete,
		}
	}

	cols := make([]prql.ColumnDef, len(tbl.Columns))
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		var defExpr prql.Expr
		if col.HasDefault {
			if col.DefaultExpr != nil {
				defExpr = col.DefaultExpr
			} else if col.DefaultExprText != "" {
				var err error
				defExpr, err = compileDefaultExpr(cat, col.TypeName, col.DefaultExprText)
				if err != nil {
					return "", err
				}
				col.DefaultExpr = defExpr
			}
		}
		if col.CheckText != "" && col.CheckName == "" {
			col.CheckName = fmt.Sprintf("chk_%s_%s", tbl.Name, col.Name)
		}
		typeName := col.TypeName
		if typeName == "" {
			typeName = col.Type.String()
		}
		cols[i] = prql.ColumnDef{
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
	return prql.FormatCanonicalDDL(&prql.CreateTableStmt{
		Name:               tbl.Name,
		NameSegments:       []string{tbl.Name},
		Columns:            cols,
		PrimaryKeySegments: pkSegs,
	})
}

func compileDefaultExpr(cat *Catalog, typeName, exprText string) (prql.Expr, error) {
	if typeName == "" {
		typeName = "text"
	}
	src := fmt.Sprintf("create table __def_probe { c = %s default (%s) }", prql.FormatIdent(typeName), exprText)
	stmts, err := prql.Compile(src, cat)
	if err != nil {
		return nil, fmt.Errorf("invalid default expression %q: %w", exprText, err)
	}
	if len(stmts) != 1 {
		return nil, fmt.Errorf("invalid default expression %q", exprText)
	}
	ct, ok := stmts[0].(*prql.CreateTableStmt)
	if !ok || len(ct.Columns) != 1 || ct.Columns[0].Default == nil {
		return nil, fmt.Errorf("invalid default expression %q", exprText)
	}
	return ct.Columns[0].Default, nil
}

func (b *Builder) validateForeignKeys(cat *Catalog) error {
	for _, t := range cat.Tables() {
		for i := range t.ForeignKeys {
			fk := &t.ForeignKeys[i]
			if _, _, ok := t.Column(fk.ColumnName); !ok {
				return fmt.Errorf("%w: foreign key column %s.%s not found",
					ErrInvalidSchema, t.Name, fk.ColumnName)
			}
			refTbl, ok := cat.Table(fk.ReferencedTable)
			if !ok {
				return fmt.Errorf("%w: foreign key %s.%s references unknown table %q",
					ErrInvalidSchema, t.Name, fk.ColumnName, fk.ReferencedTable)
			}
			refCol, _, ok := refTbl.Column(fk.ReferencedColumn)
			if !ok {
				return fmt.Errorf("%w: foreign key %s.%s references unknown column %s.%s",
					ErrInvalidSchema, t.Name, fk.ColumnName, fk.ReferencedTable, fk.ReferencedColumn)
			}
			fk.TableName = t.Name
			fk.ReferencedTable = refTbl.Name
			fk.ReferencedColumn = refCol.Name
			fk.OnDelete = strings.ToLower(fk.OnDelete)
		}
	}
	return nil
}

func (b *Builder) buildIndexes(cat *Catalog) error {
	for _, rawIdx := range b.indexes {
		if err := checkValidObjectName(rawIdx.Name); err != nil {
			return err
		}
		nameKey := strings.ToLower(rawIdx.Name)
		if _, dup := cat.indexes[nameKey]; dup {
			return fmt.Errorf("%w: duplicate index %q", ErrAlreadyExists, rawIdx.Name)
		}
		if _, dup := cat.textIndexes[nameKey]; dup {
			return fmt.Errorf("%w: index %q collides with text index", ErrAlreadyExists, rawIdx.Name)
		}
		tbl, ok := cat.Table(rawIdx.TableName)
		if !ok {
			return fmt.Errorf("%w: index %q references unknown table %q",
				ErrInvalidSchema, rawIdx.Name, rawIdx.TableName)
		}
		if rawIdx.RootPageID == page.SuperblockPageID {
			return fmt.Errorf("%w: index %q requires non-zero RootPageID", ErrInvalidSchema, rawIdx.Name)
		}
		if len(rawIdx.Keys) == 0 || len(rawIdx.Keys) > prql.MaxIndexKeys {
			return fmt.Errorf("%w: index %q key count %d", ErrInvalidSchema, rawIdx.Name, len(rawIdx.Keys))
		}
		idx := rawIdx.clone()
		idx.TableName = tbl.Name
		for i := range idx.Keys {
			k := &idx.Keys[i]
			if k.ExprText != "" && k.Expr == nil {
				expr, normText, err := compileIndexKeyExpr(cat, tbl, k.ExprText)
				if err != nil {
					return fmt.Errorf("%w: index %q key %q: %w", ErrInvalidSchema, idx.Name, k.ExprText, err)
				}
				k.Expr = expr
				k.ExprText = normText
				continue
			}
			if k.Expr != nil {
				continue
			}
			segs, err := validateIndexColumnPath(cat, tbl, k.ColumnName, k.Segments)
			if err != nil {
				return fmt.Errorf("%w: index %q: %w", ErrInvalidSchema, idx.Name, err)
			}
			k.Segments = segs
			if k.ColumnName == "" {
				k.ColumnName = strings.Join(segs, ".")
			}
		}
		for _, inc := range idx.Include {
			if _, _, ok := tbl.Column(inc); !ok {
				return fmt.Errorf("%w: index %q include column %q not found in %q",
					ErrInvalidSchema, idx.Name, inc, tbl.Name)
			}
		}
		tbl.Indexes = append(tbl.Indexes, idx)
		cat.indexes[nameKey] = indexLookup{
			idx: &tbl.Indexes[len(tbl.Indexes)-1],
			tbl: tbl,
		}
	}
	return nil
}

func (b *Builder) buildTextIndexes(cat *Catalog) error {
	for _, rawIdx := range b.textIndexes {
		if err := checkValidObjectName(rawIdx.Name); err != nil {
			return err
		}
		nameKey := strings.ToLower(rawIdx.Name)
		if _, dup := cat.textIndexes[nameKey]; dup {
			return fmt.Errorf("%w: duplicate text index %q", ErrAlreadyExists, rawIdx.Name)
		}
		if _, dup := cat.indexes[nameKey]; dup {
			return fmt.Errorf("%w: text index %q collides with index", ErrAlreadyExists, rawIdx.Name)
		}
		tbl, ok := cat.Table(rawIdx.TableName)
		if !ok {
			return fmt.Errorf("%w: text index %q references unknown table %q",
				ErrInvalidSchema, rawIdx.Name, rawIdx.TableName)
		}
		if len(rawIdx.Columns) == 0 {
			return fmt.Errorf("%w: text index %q requires at least one column", ErrInvalidSchema, rawIdx.Name)
		}
		tidx := rawIdx.clone()
		tidx.TableName = tbl.Name
		if tidx.Tokenizer == "" {
			tidx.Tokenizer = "words"
		}
		if tidx.Tokenizer != "words" && tidx.Tokenizer != "trigram" {
			return fmt.Errorf("%w: invalid tokenizer %q on text index %q",
				ErrInvalidSchema, tidx.Tokenizer, tidx.Name)
		}
		for i, colName := range tidx.Columns {
			col, _, ok := tbl.Column(colName)
			if !ok {
				return fmt.Errorf("%w: text index %q column %q not found in %q",
					ErrInvalidSchema, tidx.Name, colName, tbl.Name)
			}
			if col.Type != prql.TypeText {
				return fmt.Errorf("%w: text index %q column %q has type %s, want text",
					ErrInvalidSchema, tidx.Name, colName, col.Type)
			}
			tidx.Columns[i] = col.Name
		}
		tbl.TextIndexes = append(tbl.TextIndexes, tidx)
		cat.textIndexes[nameKey] = textIndexLookup{
			idx: &tbl.TextIndexes[len(tbl.TextIndexes)-1],
			tbl: tbl,
		}
	}
	return nil
}

func validateIndexColumnPath(cat *Catalog, tbl *TableDef, colName string, segs []string) ([]string, error) {
	resolvedSegs := slices.Clone(segs)
	if len(resolvedSegs) == 0 {
		if colName == "" {
			return nil, fmt.Errorf("empty index key column on %q", tbl.Name)
		}
		if _, _, ok := tbl.Column(colName); ok {
			resolvedSegs = []string{colName}
		} else if strings.Contains(colName, ".") {
			resolvedSegs = strings.Split(colName, ".")
		} else {
			resolvedSegs = []string{colName}
		}
	}
	col, _, ok := tbl.Column(resolvedSegs[0])
	if !ok {
		return nil, fmt.Errorf("index column %q not found in %q", resolvedSegs[0], tbl.Name)
	}
	resolvedSegs[0] = col.Name
	curType := col.Type
	curTypeName := col.TypeName
	for i := 1; i < len(resolvedSegs); i++ {
		if curType != prql.TypeComposite || curTypeName == "" {
			return nil, fmt.Errorf("cannot traverse field %q on non-composite %s", resolvedSegs[i], curType)
		}
		comp, ok := cat.Type(curTypeName)
		if !ok {
			return nil, fmt.Errorf("unknown composite type %q", curTypeName)
		}
		found := false
		for _, f := range comp.Fields {
			if strings.EqualFold(f.Name, resolvedSegs[i]) {
				resolvedSegs[i] = f.Name
				curType = f.Type
				curTypeName = f.TypeName
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("field %q not found in composite type %q", resolvedSegs[i], comp.Name)
		}
	}
	recType, ok := prqlTypeToRecordType(curType)
	if !ok || !recType.KeyOrderable() {
		return nil, fmt.Errorf("column %q of type %s cannot be indexed in a B+Tree",
			strings.Join(resolvedSegs, "."), curType)
	}
	return resolvedSegs, nil
}

func compileIndexKeyExpr(cat *Catalog, tbl *TableDef, exprText string) (prql.Expr, string, error) {
	src := fmt.Sprintf("create index __idx_probe on %s { (%s) }", prql.FormatIdent(tbl.Name), exprText)
	stmts, err := prql.Compile(src, cat)
	if err != nil {
		return nil, "", fmt.Errorf("compile expression key: %w", err)
	}
	if len(stmts) != 1 {
		return nil, "", fmt.Errorf("expression key %q did not lower cleanly", exprText)
	}
	ci, ok := stmts[0].(*prql.CreateIndexStmt)
	if !ok || len(ci.Keys) != 1 || ci.Keys[0].Expr == nil {
		return nil, "", fmt.Errorf("expression key %q did not lower cleanly", exprText)
	}
	return ci.Keys[0].Expr, ci.Keys[0].ExprText, nil
}

func validatePKBackingIndexes(cat *Catalog) error {
	for _, tbl := range cat.Tables() {
		needPKBacking := !tbl.ClusteredPK && len(tbl.PKColumns) > 0
		pkBackingCount := 0
		for _, idx := range tbl.Indexes {
			if !idx.IsPKBacking {
				continue
			}
			if !needPKBacking {
				return fmt.Errorf("%w: unexpected PK backing index %q on table %q",
					ErrInvalidSchema, idx.Name, tbl.Name)
			}
			if !idx.Unique || !pkKeysMatch(idx.Keys, tbl.PKColumns) {
				return fmt.Errorf("%w: PK backing index %q does not match PK columns on %q",
					ErrInvalidSchema, idx.Name, tbl.Name)
			}
			pkBackingCount++
		}
		if needPKBacking && pkBackingCount != 1 {
			return fmt.Errorf("%w: non-clustered PK table %q requires 1 PK backing unique index, got %d",
				ErrInvalidSchema, tbl.Name, pkBackingCount)
		}
	}
	return nil
}

func pkKeysMatch(keys []IndexKeyDef, pkCols []string) bool {
	if len(keys) != len(pkCols) {
		return false
	}
	for i, k := range keys {
		if k.Expr != nil || k.ExprText != "" {
			return false
		}
		name := k.ColumnName
		if len(k.Segments) == 1 {
			name = k.Segments[0]
		} else if len(k.Segments) > 1 {
			return false
		}
		if !strings.EqualFold(name, pkCols[i]) {
			return false
		}
	}
	return true
}

func (b *Builder) buildViews(cat *Catalog) error {
	pending := make([]ViewDef, 0, len(b.views))
	seen := make(map[string]struct{}, len(b.views))
	for _, v := range b.views {
		if err := checkValidObjectName(v.Name); err != nil {
			return err
		}
		key := strings.ToLower(v.Name)
		if _, isTbl := cat.tables[key]; isTbl {
			return fmt.Errorf("%w: view %q collides with table", ErrAlreadyExists, v.Name)
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("%w: duplicate view %q", ErrAlreadyExists, v.Name)
		}
		seen[key] = struct{}{}
		pending = append(pending, *v.clone())
	}

	var lastErr error
	for len(pending) > 0 {
		progressed := false
		var nextPending []ViewDef
		for _, v := range pending {
			ddlSrc := fmt.Sprintf("create view %s = (%s)", prql.FormatIdent(v.Name), v.CanonicalQuery)
			stmts, err := prql.Compile(ddlSrc, cat)
			if err != nil {
				lastErr = err
				nextPending = append(nextPending, v)
				continue
			}
			if len(stmts) != 1 {
				return fmt.Errorf("%w: view %q compiled to %d statements", ErrInvalidSchema, v.Name, len(stmts))
			}
			cv, ok := stmts[0].(*prql.CreateViewStmt)
			if !ok || cv.Pipeline == nil {
				return fmt.Errorf("%w: view %q did not lower to CreateViewStmt", ErrInvalidSchema, v.Name)
			}
			canonDDL, err := prql.FormatCanonicalDDL(cv)
			if err != nil {
				return fmt.Errorf("%w: view %q format: %w", ErrInvalidSchema, v.Name, err)
			}
			refs := collectPipelineRefs(cv.Pipeline)
			viewDef := &ViewDef{
				Name:              cv.Name,
				CanonicalQuery:    cv.CanonicalQuery,
				Columns:           clonePRQLColumns(cv.Pipeline.Columns),
				ReferencedObjects: refs,
				canonicalDDL:      canonDDL,
			}
			key := strings.ToLower(viewDef.Name)
			cat.views[key] = viewDef
			cat.viewOrder = append(cat.viewOrder, key)
			progressed = true
		}
		if !progressed {
			return fmt.Errorf("%w: view %q failed resolution: %w", ErrInvalidSchema, pending[0].Name, lastErr)
		}
		pending = nextPending
	}
	return nil
}

func collectPipelineRefs(p *prql.Pipeline) []string {
	var refs []string
	seen := make(map[string]struct{})
	add := func(name string) {
		if name == "" {
			return
		}
		k := strings.ToLower(name)
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		refs = append(refs, name)
	}
	var walk func(*prql.Pipeline)
	walk = func(pl *prql.Pipeline) {
		if pl == nil {
			return
		}
		add(pl.Source)
		if pl.Subquery != nil {
			walk(pl.Subquery)
		}
		for _, tr := range pl.Transforms {
			switch x := tr.(type) {
			case *prql.Join:
				add(x.Table)
				walk(x.Relation)
			case *prql.SetOp:
				walk(x.Relation)
			}
		}
	}
	walk(p)
	return refs
}
