package stmt

import (
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

type compiledCheck struct {
	name string
	pred prql.Expr
}

type compiledTableChecks struct {
	checks     []compiledCheck
	neededCols []bool
	needAll    bool
}

func (st *execState) getTableChecks(cat *catalog.Catalog, tbl *catalog.TableDef) (compiledTableChecks, error) {
	key := strings.ToLower(tbl.Name)
	if st.checkCache != nil {
		if cached, ok := st.checkCache[key]; ok {
			return cached, nil
		}
	}
	compiled, err := compileTableChecks(cat, tbl)
	if err != nil {
		return compiledTableChecks{}, err
	}
	if st.checkCache == nil {
		st.checkCache = make(map[string]compiledTableChecks)
	}
	st.checkCache[key] = compiled
	return compiled, nil
}

func compileTableChecks(cat *catalog.Catalog, tbl *catalog.TableDef) (compiledTableChecks, error) {
	type rawCheck struct {
		name string
		expr string
	}
	var raw []rawCheck
	seen := make(map[string]struct{}, len(tbl.Checks)+len(tbl.Columns))

	for _, chk := range tbl.Checks {
		if chk.ExprText == "" {
			continue
		}
		name := chk.Name
		if name == "" {
			name = fmt.Sprintf("chk_%s_%s", tbl.Name, chk.ColumnName)
		}
		k := strings.ToLower(chk.ColumnName) + "\x00" + chk.ExprText
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		raw = append(raw, rawCheck{name: name, expr: chk.ExprText})
	}
	for _, col := range tbl.Columns {
		if col.CheckText == "" {
			continue
		}
		k := strings.ToLower(col.Name) + "\x00" + col.CheckText
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		name := col.CheckName
		if name == "" {
			name = fmt.Sprintf("chk_%s_%s", tbl.Name, col.Name)
		}
		raw = append(raw, rawCheck{name: name, expr: col.CheckText})
	}

	if len(raw) == 0 {
		return compiledTableChecks{}, nil
	}

	out := compiledTableChecks{
		checks:     make([]compiledCheck, 0, len(raw)),
		neededCols: make([]bool, len(tbl.Columns)),
	}
	tblIdent := prql.FormatIdent(tbl.Name)
	for _, rc := range raw {
		filterSrc := fmt.Sprintf("from %s | filter (%s)", tblIdent, rc.expr)
		pl, err := prql.CompileQuery(filterSrc, cat)
		if err != nil || len(pl.Transforms) != 1 {
			return compiledTableChecks{}, fmt.Errorf(
				"%w: compile check %q on %s: %w",
				catalog.ErrInvalidSchema,
				rc.name,
				tbl.Name,
				err,
			)
		}
		flt, ok := pl.Transforms[0].(*prql.Filter)
		if !ok || flt.Predicate == nil {
			return compiledTableChecks{}, fmt.Errorf(
				"%w: invalid check predicate %q on %s",
				catalog.ErrInvalidSchema,
				rc.name,
				tbl.Name,
			)
		}
		collectReferencedCols(flt.Predicate, out.neededCols, &out.needAll)
		out.checks = append(out.checks, compiledCheck{
			name: rc.name,
			pred: flt.Predicate,
		})
	}
	return out, nil
}

func validateTableChecks(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []prql.Column,
	vals []record.Value,
) error {
	compiled, err := st.getTableChecks(cat, tbl)
	if err != nil || len(compiled.checks) == 0 {
		return err
	}

	evalRow := vals
	cloned := false
	schema := tbl.RecordSchema()
	for i := range evalRow {
		if !evalRow[i].IsToast() {
			continue
		}
		if !compiled.needAll && (i >= len(compiled.neededCols) || !compiled.neededCols[i]) {
			continue
		}
		if !cloned {
			evalRow = slices.Clone(vals)
			cloned = true
		}
		resolved, derr := record.DetoastValue(st.ctx, st.sctx.RW, schema.Column(i), evalRow[i], st.maxValueBytes)
		if derr != nil {
			return derr
		}
		evalRow[i] = resolved
	}

	ectx := &exec.EvalContext{
		Row:              exec.SliceRowView(evalRow),
		Now:              st.now,
		HasNow:           true,
		Schema:           tablePRQL,
		Mem:              st.mem,
		DisallowVolatile: true,
	}
	for _, chk := range compiled.checks {
		v, err := exec.EvalScalarWithContext(chk.pred, ectx)
		if err != nil {
			return err
		}
		if v.IsNull() {
			// SQL 3VL CHECK semantics: NULL (TriUnknown) passes.
			continue
		}
		if v.Type() != record.TypeBool {
			return fmt.Errorf(
				"%w: check %q evaluated to %s, want bool",
				ErrCheckViolation,
				chk.name,
				v.Type(),
			)
		}
		if !v.Bool() {
			return fmt.Errorf("%w: %s", ErrCheckViolation, chk.name)
		}
	}
	return nil
}
