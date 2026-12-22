package stmt

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

type compiledCheck struct {
	name       string
	eval       *eval.ExprEvaluator
	neededCols []bool
	needAll    bool
}

type compiledTableChecks struct {
	checks     []compiledCheck
	neededCols []bool
	needAll    bool
}

type cachedTableChecks struct {
	tbl      *catalog.TableDef
	compiled compiledTableChecks
}

// CheckCache caches compiled CHECK evaluators against the active Catalog snapshot.
type CheckCache struct {
	mu      sync.RWMutex
	cat     *catalog.Catalog
	entries map[string]cachedTableChecks
}

func tableHasChecks(tbl *catalog.TableDef) bool {
	if tbl == nil {
		return false
	}
	if len(tbl.Checks) > 0 {
		return true
	}
	for i := range tbl.Columns {
		if tbl.Columns[i].CheckText != "" {
			return true
		}
	}
	return false
}

func getTableChecksCached(
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	cache *CheckCache,
) (compiledTableChecks, error) {
	if !tableHasChecks(tbl) {
		return compiledTableChecks{}, nil
	}
	key := strings.ToLower(tbl.Name)
	if cache != nil {
		cache.mu.RLock()
		if cache.cat == cat {
			if cached, ok := cache.entries[key]; ok && cached.tbl == tbl {
				cache.mu.RUnlock()
				return cached.compiled, nil
			}
		}
		cache.mu.RUnlock()
	}
	compiled, err := compileTableChecks(cat, tbl)
	if err != nil {
		return compiledTableChecks{}, err
	}
	if cache != nil {
		cache.mu.Lock()
		if cache.cat != cat {
			cache.cat = cat
			cache.entries = make(map[string]cachedTableChecks)
		} else if cache.entries == nil {
			cache.entries = make(map[string]cachedTableChecks)
		}
		cache.entries[key] = cachedTableChecks{tbl: tbl, compiled: compiled}
		cache.mu.Unlock()
	}
	return compiled, nil
}

func (st *execState) getTableChecks(cat *catalog.Catalog, tbl *catalog.TableDef) (compiledTableChecks, error) {
	if !tableHasChecks(tbl) {
		return compiledTableChecks{}, nil
	}
	key := strings.ToLower(tbl.Name)
	if st.checkCache != nil {
		if cached, ok := st.checkCache[key]; ok && cached.tbl == tbl {
			return cached.compiled, nil
		}
	}
	var extCache *CheckCache
	if st.sctx != nil {
		extCache = st.sctx.Checks
	}
	compiled, err := getTableChecksCached(cat, tbl, extCache)
	if err != nil {
		return compiledTableChecks{}, err
	}
	if st.checkCache == nil {
		st.checkCache = make(map[string]cachedTableChecks)
	}
	st.checkCache[key] = cachedTableChecks{tbl: tbl, compiled: compiled}
	return compiled, nil
}

func compileTableChecks(cat *catalog.Catalog, tbl *catalog.TableDef) (compiledTableChecks, error) {
	if !tableHasChecks(tbl) {
		return compiledTableChecks{}, nil
	}
	tablePRQL, _ := cat.Schema(tbl.Name)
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
	for _, rc := range raw {
		pred, err := prql.CompileTableExpr(rc.expr, tbl.Name, tablePRQL, cat)
		if err != nil {
			return compiledTableChecks{}, fmt.Errorf(
				"%w: compile check %q on %s: %w",
				catalog.ErrInvalidSchema,
				rc.name,
				tbl.Name,
				err,
			)
		}
		ccNeeded := make([]bool, len(tbl.Columns))
		var ccNeedAll bool
		collectReferencedCols(pred, ccNeeded, &ccNeedAll)
		if ccNeedAll {
			out.needAll = true
		}
		for i, needed := range ccNeeded {
			if needed {
				out.neededCols[i] = true
			}
		}
		ev, err := eval.NewExprEvaluator(pred, nil, tablePRQL)
		if err != nil {
			return compiledTableChecks{}, fmt.Errorf(
				"%w: build check evaluator %q on %s: %w",
				catalog.ErrInvalidSchema,
				rc.name,
				tbl.Name,
				err,
			)
		}
		out.checks = append(out.checks, compiledCheck{
			name:       rc.name,
			eval:       ev,
			neededCols: ccNeeded,
			needAll:    ccNeedAll,
		})
	}
	return out, nil
}

func validateTableChecks(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []ir.Column,
	vals []record.Value,
) error {
	compiled, err := st.getTableChecks(cat, tbl)
	if err != nil || len(compiled.checks) == 0 {
		return err
	}

	evalRow := vals
	cloned := false
	schema := tbl.RecordSchema()
	var reservedToast int64
	defer func() {
		if st.mem != nil && reservedToast > 0 {
			st.mem.Release(reservedToast)
		}
	}()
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
		resolved, res, derr := detoastValueBudgeted(
			st.ctx, st.sctx.RW, st.mem, schema.Column(i), evalRow[i], st.maxValueBytes,
		)
		if derr != nil {
			return derr
		}
		reservedToast += res
		evalRow[i] = resolved
	}

	return evaluateNamedCheckPreds(st, compiled.checks, tablePRQL, evalRow, "")
}

func evaluateNamedCheckPreds(
	st *execState,
	checks []compiledCheck,
	tablePRQL []ir.Column,
	vals []record.Value,
	targetName string,
) error {
	ectx := &eval.EvalContext{
		Row:              eval.SliceRowView(vals),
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
