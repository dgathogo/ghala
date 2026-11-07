package stmt

import (
	"fmt"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/typemap"
)

// checkPredicate is a compiled CHECK constraint: the column it was declared on
// (for diagnostics) and the predicate resolved against the table's columns.
type checkPredicate struct {
	column string
	expr   prql.Expr
}

// compileChecks parses and resolves every column's CHECK predicate against the
// table's columns. It returns nil when no column declares a check. The
// predicates are compiled once per statement, not per row.
func compileChecks(view table.View, cat *catalog.Catalog) ([]checkPredicate, error) {
	metas := view.ColumnMeta()
	hasCheck := false
	for _, m := range metas {
		if m.Check != "" {
			hasCheck = true
			break
		}
	}
	if !hasCheck {
		return nil, nil
	}

	cols := checkColumns(view, cat)
	preds := make([]checkPredicate, 0, len(metas))
	for _, m := range metas {
		if m.Check == "" {
			continue
		}
		expr, err := prql.CompileExpr(m.Check, cols)
		if err != nil {
			return nil, fmt.Errorf(
				"%w: check constraint on column %q: %w",
				exec.ErrConstraintViolation, m.Name, err,
			)
		}
		preds = append(preds, checkPredicate{column: m.Name, expr: expr})
	}
	return preds, nil
}

// checkColumns builds the resolver's column list from the table view, mapping
// each storage type back to its front-end type.
func checkColumns(view table.View, cat *catalog.Catalog) []prql.Column {
	schema := view.Schema()
	metas := view.ColumnMeta()
	cols := make([]prql.Column, len(schema))
	for i, name := range schema {
		var meta table.ColumnMeta
		if i < len(metas) {
			meta = metas[i]
		}
		cols[i] = prql.Column{
			Name:       name,
			Type:       typemap.ToIR(meta.TypeID, cat),
			PrimaryKey: meta.IsPrimary,
		}
	}
	return cols
}

// ValidateChecksAfterDrop reports whether dropping the column at dropIdx would
// leave a CHECK predicate that no longer resolves. The dropped column's own
// check is removed with it, so only the surviving columns' predicates are
// re-resolved against the post-drop schema.
func ValidateChecksAfterDrop(metas []table.ColumnMeta, dropIdx int, cat *catalog.Catalog) error {
	if dropIdx < 0 || dropIdx >= len(metas) {
		return nil
	}
	cols := make([]prql.Column, 0, len(metas)-1)
	for i, m := range metas {
		if i == dropIdx {
			continue
		}
		cols = append(cols, prql.Column{Name: m.Name, Type: typemap.ToIR(m.TypeID, cat)})
	}
	for i, m := range metas {
		if i == dropIdx || m.Check == "" {
			continue
		}
		if _, err := prql.CompileExpr(m.Check, cols); err != nil {
			return fmt.Errorf(
				"%w: dropping column %q would invalidate the check constraint on column %q: %w",
				exec.ErrInvalidOperation, metas[dropIdx].Name, m.Name, err,
			)
		}
	}
	return nil
}

// evalChecks evaluates every predicate against row. A NULL result passes (SQL
// CHECK semantics: an unknown predicate is not a violation); a false result is
// a constraint violation. A non-boolean result is a violation too, so a
// predicate that slips past DDL validation fails loudly rather than silently.
func evalChecks(preds []checkPredicate, row, params []any) error {
	if len(preds) == 0 {
		return nil
	}
	ctx := &exec.EvalContext{Tuple: &exec.Tuple{Values: row}, Params: params}
	for _, p := range preds {
		v, err := exec.Eval(p.expr, ctx)
		if err != nil {
			return fmt.Errorf(
				"%w: check constraint on column %q: %w",
				exec.ErrConstraintViolation, p.column, err,
			)
		}
		if v == nil {
			continue
		}
		ok, isBool := v.(bool)
		if !isBool {
			return fmt.Errorf(
				"%w: check constraint on column %q did not evaluate to a boolean",
				exec.ErrConstraintViolation, p.column,
			)
		}
		if !ok {
			return fmt.Errorf(
				"%w: check constraint on column %q failed",
				exec.ErrConstraintViolation, p.column,
			)
		}
	}
	return nil
}
