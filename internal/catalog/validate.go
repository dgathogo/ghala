package catalog

import (
	"errors"
	"fmt"
	"strings"

	"ghala.dev/internal/prql/ir"
)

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

func validateForeignKeyDef(cat *Catalog, srcTbl *TableDef, fk *ForeignKeyDef, requireBackingIndex bool) error {
	fk.TableName = srcTbl.Name
	fk.OnDelete = strings.ToLower(fk.OnDelete)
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
	if !isUniqueSingleColumn(refTbl, refCol.Name, requireBackingIndex) {
		return fmt.Errorf("%w: foreign key %s.%s target %s.%s must be primary key or unique",
			ErrInvalidSchema, srcTbl.Name, srcCol.Name, refTbl.Name, refCol.Name)
	}
	fk.ReferencedTable = refTbl.Name
	fk.ReferencedColumn = refCol.Name
	return nil
}

func isUniqueSingleColumn(tbl *TableDef, colName string, requireBackingIndex bool) bool {
	if len(tbl.PKColumns) == 1 && strings.EqualFold(tbl.PKColumns[0], colName) {
		return true
	}
	col, _, ok := tbl.Column(colName)
	if !ok {
		return false
	}
	if !requireBackingIndex && col.Unique {
		return true
	}
	for _, idx := range tbl.Indexes {
		if !idx.Unique || len(idx.Keys) != 1 {
			continue
		}
		k := idx.Keys[0]
		if k.Expr != nil || k.ExprText != "" {
			continue
		}
		if len(k.Segments) == 1 {
			if strings.EqualFold(k.Segments[0], colName) {
				return true
			}
		} else if len(k.Segments) == 0 && strings.EqualFold(k.ColumnName, colName) {
			return true
		}
	}
	return false
}

func validateTableChecksPurity(cat *Catalog, tbl *TableDef) error {
	var prqlCols []ir.Column
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		if col.CheckText == "" {
			continue
		}
		if prqlCols == nil {
			prqlCols = cat.TablePRQLColumns(tbl)
		}
		norm, err := validateTableColumnCheck(cat, tbl, i, prqlCols)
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

func validateExprPurity(expr ir.Expr, allowColumns, allowNonDet bool) error {
	var err error
	ir.WalkExpr(expr, func(node ir.Expr) bool {
		switch ex := node.(type) {
		case *ir.Param:
			err = errors.New("expression cannot contain bound parameters")
			return false
		case *ir.RowRef, *ir.ExcludedRef:
			err = errors.New("expression cannot reference whole rows")
			return false
		case *ir.ColumnRef:
			if !allowColumns {
				err = errors.New("expression cannot reference columns")
				return false
			}
		case *ir.Call:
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
