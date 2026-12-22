package catalog

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// ColumnDef describes an immutable column on a TableDef.
type ColumnDef struct {
	ColumnID          uint32
	Name              string
	Type              ir.Type
	TypeName          string
	EnumID            int
	Nullable          bool
	PrimaryKey        bool
	AutoIncrement     bool
	Unique            bool
	DefaultExprText   string
	HasDefault        bool
	DefaultExpr       ir.Expr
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
	Expr       ir.Expr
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
	Columns           []ir.Column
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
	Type     ir.Type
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
	Members      []ir.EnumMember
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
	incomingFKs map[string][]IncomingFK

	sysKeys   map[sysObjKey]int64
	maxSysKey int64

	prqlColsMu sync.RWMutex
	prqlCols   map[string][]ir.Column
}

// IncomingFK describes a foreign key on a child table that references a parent table.
// Entries are immutable and precomputed once per Catalog snapshot.
type IncomingFK struct {
	ChildTable  *TableDef
	FK          ForeignKeyDef
	ChildColIdx int
	RefColIdx   int
}

// IncomingFKs returns all foreign keys referencing parentTable (case-insensitive).
// The returned slice belongs to the immutable Catalog snapshot and must not be modified.
func (c *Catalog) IncomingFKs(parentTable string) []IncomingFK {
	if c == nil || len(c.incomingFKs) == 0 {
		return nil
	}
	return c.incomingFKs[strings.ToLower(parentTable)]
}

func (c *Catalog) buildIncomingFKs() {
	var m map[string][]IncomingFK
	for _, k := range c.tableOrder {
		childTbl, ok := c.tables[k]
		if !ok || len(childTbl.ForeignKeys) == 0 {
			continue
		}
		for _, fk := range childTbl.ForeignKeys {
			parentKey := strings.ToLower(fk.ReferencedTable)
			parentTbl, ok := c.tables[parentKey]
			if !ok {
				continue
			}
			_, childColIdx, hasChild := childTbl.Column(fk.ColumnName)
			_, refColIdx, hasRef := parentTbl.Column(fk.ReferencedColumn)
			if !hasChild || !hasRef {
				continue
			}
			if m == nil {
				m = make(map[string][]IncomingFK)
			}
			m[parentKey] = append(m[parentKey], IncomingFK{
				ChildTable:  childTbl,
				FK:          fk,
				ChildColIdx: childColIdx,
				RefColIdx:   refColIdx,
			})
		}
	}
	for k, list := range m {
		m[k] = slices.Clip(list)
	}
	c.incomingFKs = m
}

var (
	_ prql.SchemaProvider                   = (*Catalog)(nil)
	_ prql.UniqueConstraintSegmentsProvider = (*Catalog)(nil)
)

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
func (c *Catalog) Enum(name string) (ir.EnumType, bool) {
	if c == nil {
		return ir.EnumType{}, false
	}
	e, ok := c.enums[strings.ToLower(name)]
	if !ok {
		return ir.EnumType{}, false
	}
	return ir.EnumType{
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
func (c *Catalog) Schema(name string) ([]ir.Column, error) {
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
		cols := c.buildTablePRQLColumns(tbl)
		c.prqlColsMu.Lock()
		if c.prqlCols == nil {
			c.prqlCols = make(map[string][]ir.Column, len(c.tables))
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

// TablePRQLColumns returns the PRQL schema columns for tbl, reusing the cached slice when
// tbl is already registered in c and building a fresh slice otherwise.
func (c *Catalog) TablePRQLColumns(tbl *TableDef) []ir.Column {
	if tbl == nil {
		return nil
	}
	if c != nil {
		if registered, ok := c.Table(tbl.Name); ok && registered == tbl {
			if cols, err := c.Schema(tbl.Name); err == nil {
				return cols
			}
		}
	}
	return c.buildTablePRQLColumns(tbl)
}

func (c *Catalog) buildTablePRQLColumns(tbl *TableDef) []ir.Column {
	cols := make([]ir.Column, len(tbl.Columns))
	for i, col := range tbl.Columns {
		pc := ir.Column{
			Name:       col.Name,
			Segments:   []string{col.Name},
			Type:       col.Type,
			TypeName:   col.TypeName,
			EnumID:     col.EnumID,
			PrimaryKey: col.PrimaryKey,
			Unique:     col.Unique,
		}
		if col.Type == ir.TypeComposite && col.TypeName != "" && c != nil {
			if fields, ok := c.Composite(col.TypeName); ok {
				pc.Fields = fields
			}
		}
		cols[i] = pc
	}
	return cols
}

func encodeConstraintSegmentSetKey(cols [][]string) string {
	norm := make([]string, len(cols))
	for i, segs := range cols {
		var kb strings.Builder
		fmt.Fprintf(&kb, "%d:", len(segs))
		for _, seg := range segs {
			lo := strings.ToLower(seg)
			fmt.Fprintf(&kb, "%d:%s", len(lo), lo)
		}
		norm[i] = kb.String()
	}
	slices.Sort(norm)
	var out strings.Builder
	for _, k := range norm {
		fmt.Fprintf(&out, "%d:%s", len(k), k)
	}
	return out.String()
}

// UniqueConstraintSegments implements prql.UniqueConstraintSegmentsProvider,
// returning unique constraint keys as discrete identifier segment paths so
// backtick-quoted names containing dots never collide with composite paths.
func (c *Catalog) UniqueConstraintSegments(table string) ([][][]string, bool) {
	tbl, ok := c.Table(table)
	if !ok {
		return nil, false
	}
	var out [][][]string
	seen := make(map[string]struct{})
	addSet := func(cols [][]string) {
		if len(cols) == 0 {
			return
		}
		key := encodeConstraintSegmentSetKey(cols)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		cloned := make([][]string, len(cols))
		for i, segs := range cols {
			cloned[i] = slices.Clone(segs)
		}
		out = append(out, cloned)
	}

	if len(tbl.PKColumns) > 0 {
		pk := make([][]string, len(tbl.PKColumns))
		for i, col := range tbl.PKColumns {
			pk[i] = []string{col}
		}
		addSet(pk)
	}
	for _, col := range tbl.Columns {
		if col.Unique {
			addSet([][]string{{col.Name}})
		}
	}
	for _, idx := range tbl.Indexes {
		if !idx.Unique || len(idx.Keys) == 0 {
			continue
		}
		allCols := true
		keySegs := make([][]string, len(idx.Keys))
		for i, k := range idx.Keys {
			if k.Expr != nil || k.ExprText != "" {
				allCols = false
				break
			}
			if len(k.Segments) > 0 {
				keySegs[i] = k.Segments
			} else {
				keySegs[i] = []string{k.ColumnName}
			}
		}
		if allCols {
			addSet(keySegs)
		}
	}
	return out, true
}

// UniqueConstraints implements prql.SchemaProvider.UniqueConstraints.
func (c *Catalog) UniqueConstraints(table string) ([][]string, bool) {
	segSets, ok := c.UniqueConstraintSegments(table)
	if !ok {
		return nil, false
	}
	if len(segSets) == 0 {
		return nil, true
	}
	out := make([][]string, 0, len(segSets))
	seen := make(map[string]struct{}, len(segSets))
	for _, segSet := range segSets {
		flat := make([]string, len(segSet))
		norm := make([]string, len(segSet))
		for j, segs := range segSet {
			joined := strings.Join(segs, ".")
			flat[j] = joined
			norm[j] = strings.ToLower(joined)
		}
		slices.Sort(norm)
		var kb strings.Builder
		for _, k := range norm {
			fmt.Fprintf(&kb, "%d:%s", len(k), k)
		}
		key := kb.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, flat)
	}
	return out, true
}

type compositeMemoEntry struct {
	cols     []ir.Column
	expanded int
}

// Composite implements prql.SchemaProvider.Composite, recursively populating nested Fields.
func (c *Catalog) Composite(name string) ([]ir.Column, bool) {
	if c == nil {
		return nil, false
	}
	budget := maxCompositeExpandedFields
	cols, _, ok := c.compositeRecursive(name, 1, &budget, make(map[string]bool), make(map[string]compositeMemoEntry))
	return cols, ok
}

func (c *Catalog) compositeRecursive(
	name string,
	depth int,
	budget *int,
	visited map[string]bool,
	done map[string]compositeMemoEntry,
) ([]ir.Column, int, bool) {
	if depth > record.MaxStructDepth {
		return nil, 0, false
	}
	key := strings.ToLower(name)
	if visited[key] {
		return nil, 0, false
	}
	if cached, ok := done[key]; ok {
		*budget -= cached.expanded
		if *budget < 0 {
			return nil, 0, false
		}
		return cached.cols, cached.expanded, true
	}
	comp, ok := c.types[key]
	if !ok {
		return nil, 0, false
	}
	*budget -= len(comp.Fields)
	if *budget < 0 {
		return nil, 0, false
	}
	visited[key] = true
	defer delete(visited, key)

	totalExpanded := len(comp.Fields)
	cols := make([]ir.Column, len(comp.Fields))
	for i, f := range comp.Fields {
		col := ir.Column{
			Name:     f.Name,
			Segments: []string{f.Name},
			Type:     f.Type,
			TypeName: f.TypeName,
			EnumID:   f.EnumID,
			FieldID:  f.FieldID,
		}
		if col.Type == ir.TypeEnum && col.EnumID == 0 && col.TypeName != "" {
			if et, ok := c.Enum(col.TypeName); ok {
				col.EnumID = et.ID
			}
		}
		if col.Type == ir.TypeComposite && col.TypeName != "" {
			subFields, subExp, subOK := c.compositeRecursive(col.TypeName, depth+1, budget, visited, done)
			if !subOK {
				if *budget < 0 {
					return nil, 0, false
				}
			} else {
				col.Fields = subFields
				totalExpanded = min(totalExpanded+subExp, maxCompositeExpandedFields+1)
			}
		}
		cols[i] = col
	}
	done[key] = compositeMemoEntry{cols: cols, expanded: totalExpanded}
	return cols, totalExpanded, true
}

func clonePRQLColumn(c ir.Column) ir.Column {
	out := c
	out.Segments = slices.Clone(c.Segments)
	out.Fields = clonePRQLColumns(c.Fields)
	return out
}

func clonePRQLColumns(cols []ir.Column) []ir.Column {
	if len(cols) == 0 {
		return nil
	}
	out := make([]ir.Column, len(cols))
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
	if len(c.incomingFKs) > 0 {
		out.buildIncomingFKs()
	}
	return out
}
