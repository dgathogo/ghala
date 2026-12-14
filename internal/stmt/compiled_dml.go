package stmt

import (
	"context"
	"fmt"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
)

type compiledInsert struct {
	mappings                []insertTargetMapping
	rowEvals                [][]*eval.ExprEvaluator
	defaultEvals            []*eval.ExprEvaluator
	sourcePlan              *exec.CompiledPlan
	conflict                *resolvedConflict
	conflictFilterEval      *eval.ExprEvaluator
	conflictTargets         []insertTargetMapping
	conflictAssignEvals     []*eval.ExprEvaluator
	conflictAffectedIndexes []bool
}

type compiledUpdate struct {
	targetAlias     string
	origins         []targetColOrigin
	needPipeVals    bool
	spoolPlan       *exec.CompiledPlan
	pointLookup     *dmlPointLookup
	assignTargets   []insertTargetMapping
	assignExprs     []ir.Expr
	assignEvals     []*eval.ExprEvaluator
	affectedIndexes []bool
}

type compiledDelete struct {
	targetAlias  string
	origins      []targetColOrigin
	needPipeVals bool
	spoolPlan    *exec.CompiledPlan
	pointLookup  *dmlPointLookup
}

// CompiledDML is an immutable precompiled DML execution template bound to a SchemaEpoch.
type CompiledDML struct {
	schemaEpoch uint64
	stmt        ir.Statement
	insert      *compiledInsert
	update      *compiledUpdate
	del         *compiledDelete
}

// Stmt returns the underlying lowered PRQL DML statement.
func (c *CompiledDML) Stmt() ir.Statement {
	if c == nil {
		return nil
	}
	return c.stmt
}

// SchemaEpoch returns the catalog epoch against which c was compiled.
func (c *CompiledDML) SchemaEpoch() uint64 {
	if c == nil {
		return 0
	}
	return c.schemaEpoch
}

func compileOptionalExprEval(
	expr ir.Expr,
	targetType ir.Type,
	schema []ir.Column,
) (*eval.ExprEvaluator, error) {
	if expr == nil {
		return nil, nil
	}
	if targetType == ir.TypeComposite {
		if _, ok := expr.(*ir.Tuple); ok {
			return nil, nil
		}
	}
	switch expr.(type) {
	case *ir.Param, *ir.Literal:
		return nil, nil
	}
	return eval.NewExprEvaluator(expr, nil, schema)
}

func compileSpoolPlan(
	cat *catalog.Catalog,
	p *ir.Pipeline,
	keepPipelineRow bool,
) (*exec.CompiledPlan, error) {
	complexOps := pipelineHasComplexOps(p)
	runPipeline := p
	includeRK := !complexOps
	if !complexOps && !keepPipelineRow {
		runPipeline = &ir.Pipeline{
			Subquery: p,
			Transforms: []ir.Transform{
				&ir.Select{},
			},
		}
	}
	phys, err := plan.OptimizeQuery(runPipeline, plan.OptimizeOptions{
		Catalog:       cat,
		Folder:        stmtFolder{},
		IncludeRowKey: includeRK,
	})
	if err != nil {
		return nil, err
	}
	return exec.Build(phys)
}

// CompileDML pre-resolves table mappings, target pipelines, and row evaluators for a DML statement.
func CompileDML(cat *catalog.Catalog, st ir.Statement) (*CompiledDML, error) {
	if cat == nil || st == nil {
		return nil, ErrInvalidArgument
	}
	out := &CompiledDML{
		schemaEpoch: cat.Epoch(),
		stmt:        st,
	}
	switch s := st.(type) {
	case *ir.InsertStmt:
		ci, err := compileInsertDML(cat, s)
		if err != nil {
			return nil, err
		}
		out.insert = ci
	case *ir.UpdateStmt:
		cu, err := compileUpdateDML(cat, s)
		if err != nil {
			return nil, err
		}
		out.update = cu
	case *ir.DeleteStmt:
		cd, err := compileDeleteDML(cat, s)
		if err != nil {
			return nil, err
		}
		out.del = cd
	default:
		return nil, fmt.Errorf("%w: %T is not a DML statement", ErrInvalidArgument, st)
	}
	return out, nil
}

func compileInsertDML(cat *catalog.Catalog, s *ir.InsertStmt) (*compiledInsert, error) {
	tbl, ok := cat.Table(s.Table)
	if !ok {
		if _, isView := cat.View(s.Table); isView {
			return nil, fmt.Errorf("%w: cannot insert into view %q", ErrInvalidArgument, s.Table)
		}
		return nil, fmt.Errorf("%w: table %q", catalog.ErrNotFound, s.Table)
	}
	tablePRQL := tablePRQLColumns(cat, tbl)
	ci := &compiledInsert{}

	var err error
	if s.Source != nil {
		ci.mappings, err = buildSourceMappings(tbl, s.Columns, s.ColumnSegments)
		if err != nil {
			return nil, err
		}
		phys, err := plan.OptimizeQuery(s.Source, plan.OptimizeOptions{
			Catalog: cat,
			Folder:  stmtFolder{},
		})
		if err != nil {
			return nil, err
		}
		ci.sourcePlan, err = exec.Build(phys)
		if err != nil {
			return nil, err
		}
	} else {
		ci.mappings, err = buildLiteralMappings(tbl, s.Columns, s.ColumnSegments)
		if err != nil {
			return nil, err
		}
		ci.rowEvals = make([][]*eval.ExprEvaluator, len(s.Rows))
		for rIdx, exprRow := range s.Rows {
			if len(exprRow) != len(ci.mappings) {
				continue
			}
			rowE := make([]*eval.ExprEvaluator, len(exprRow))
			for j, m := range ci.mappings {
				targetType := tbl.Columns[m.colIdx].Type
				if len(m.fieldPath) > 0 {
					targetType = ir.TypeUnknown
				}
				ev, err := compileOptionalExprEval(exprRow[j], targetType, tablePRQL)
				if err != nil {
					return nil, err
				}
				rowE[j] = ev
			}
			ci.rowEvals[rIdx] = rowE
		}
	}

	ci.defaultEvals = make([]*eval.ExprEvaluator, len(tbl.Columns))
	for i, col := range tbl.Columns {
		if col.HasDefault && col.DefaultExpr != nil {
			ev, err := compileOptionalExprEval(col.DefaultExpr, col.Type, tablePRQL)
			if err != nil {
				return nil, err
			}
			ci.defaultEvals[i] = ev
		}
	}

	if s.Conflict != nil {
		ci.conflict, err = resolveConflictSpec(tbl, s.Conflict)
		if err != nil {
			return nil, err
		}
		if ci.conflict.clause.Filter != nil {
			ev, err := eval.NewExprEvaluator(ci.conflict.clause.Filter, nil, tablePRQL)
			if err != nil {
				return nil, err
			}
			ci.conflictFilterEval = ev
		}
		nAssign := len(ci.conflict.clause.Assignments)
		if nAssign > 0 {
			ci.conflictTargets = make([]insertTargetMapping, nAssign)
			ci.conflictAssignEvals = make([]*eval.ExprEvaluator, nAssign)
			for i, a := range ci.conflict.clause.Assignments {
				colIdx, path, err := resolveColumnTarget(tbl, a.Segments, a.Name)
				if err != nil {
					return nil, err
				}
				ci.conflictTargets[i] = insertTargetMapping{colIdx: colIdx, fieldPath: path}
				targetType := tbl.Columns[colIdx].Type
				if len(path) > 0 {
					targetType = ir.TypeUnknown
				}
				ev, err := compileOptionalExprEval(a.Value, targetType, tablePRQL)
				if err != nil {
					return nil, err
				}
				ci.conflictAssignEvals[i] = ev
			}
			ci.conflictAffectedIndexes = computeAffectedIndexes(tbl, ci.conflictTargets)
		}
	}
	return ci, nil
}

func compileUpdateDML(cat *catalog.Catalog, s *ir.UpdateStmt) (*compiledUpdate, error) {
	tbl, targetAlias, err := resolvePipelineTargetTable(cat, s.Pipeline)
	if err != nil {
		return nil, err
	}
	tablePRQL := tablePRQLColumns(cat, tbl)
	origins := tracePipelineTargetOrigins(tbl, s.Pipeline)
	needPipeVals := pipelineHasSelectOrDerive(s.Pipeline) || pipelineHasComplexOps(s.Pipeline)
	var (
		pointLookup *dmlPointLookup
		spoolPlan   *exec.CompiledPlan
	)
	if !needPipeVals {
		pointLookup = matchPointLookup(tbl, s.Pipeline)
	}
	if pointLookup == nil {
		spoolPlan, err = compileSpoolPlan(cat, s.Pipeline, needPipeVals)
		if err != nil {
			return nil, err
		}
	}

	evalSchema := tablePRQL
	if needPipeVals {
		evalSchema = s.Pipeline.Columns
	}
	cu := &compiledUpdate{
		targetAlias:   targetAlias,
		origins:       origins,
		needPipeVals:  needPipeVals,
		spoolPlan:     spoolPlan,
		pointLookup:   pointLookup,
		assignTargets: make([]insertTargetMapping, len(s.Assignments)),
		assignExprs:   make([]ir.Expr, len(s.Assignments)),
		assignEvals:   make([]*eval.ExprEvaluator, len(s.Assignments)),
	}
	for i, a := range s.Assignments {
		colIdx, path, err := resolveColumnTarget(tbl, a.Segments, a.Name)
		if err != nil {
			return nil, err
		}
		cu.assignTargets[i] = insertTargetMapping{colIdx: colIdx, fieldPath: path}
		cu.assignExprs[i] = a.Value
		targetType := tbl.Columns[colIdx].Type
		if len(path) > 0 {
			targetType = ir.TypeUnknown
		}
		ev, err := compileOptionalExprEval(a.Value, targetType, evalSchema)
		if err != nil {
			return nil, err
		}
		cu.assignEvals[i] = ev
	}
	cu.affectedIndexes = computeAffectedIndexes(tbl, cu.assignTargets)
	return cu, nil
}

func compileDeleteDML(cat *catalog.Catalog, s *ir.DeleteStmt) (*compiledDelete, error) {
	tbl, targetAlias, err := resolvePipelineTargetTable(cat, s.Pipeline)
	if err != nil {
		return nil, err
	}
	origins := tracePipelineTargetOrigins(tbl, s.Pipeline)
	needPipeVals := len(s.Returning) > 0 &&
		(pipelineHasSelectOrDerive(s.Pipeline) || pipelineHasComplexOps(s.Pipeline))

	var (
		pointLookup *dmlPointLookup
		spoolPlan   *exec.CompiledPlan
	)
	if !needPipeVals {
		pointLookup = matchPointLookup(tbl, s.Pipeline)
	}
	if pointLookup == nil {
		spoolPlan, err = compileSpoolPlan(cat, s.Pipeline, needPipeVals)
		if err != nil {
			return nil, err
		}
	}
	return &compiledDelete{
		targetAlias:  targetAlias,
		origins:      origins,
		needPipeVals: needPipeVals,
		spoolPlan:    spoolPlan,
		pointLookup:  pointLookup,
	}, nil
}

// ExecuteCompiledDML runs a precompiled DML statement inside an internal auto-savepoint.
// Returns ErrStalePlan if uncommitted DDL or an epoch change invalidated the compiled plan.
func ExecuteCompiledDML(
	ctx context.Context,
	sctx *StmtContext,
	cd *CompiledDML,
) (exec.Operator, ExecResult, error) {
	if cd == nil || cd.stmt == nil {
		return nil, ExecResult{}, ErrInvalidArgument
	}
	if sctx == nil || sctx.RW == nil || sctx.WCat == nil {
		return nil, ExecResult{}, ErrInvalidArgument
	}
	if sctx.WCat.HasUncommittedDDL() || sctx.WCat.Current().Epoch() != cd.schemaEpoch {
		return nil, ExecResult{}, ErrStalePlan
	}
	return executeDMLWithFn(ctx, sctx, func(st *execState) (exec.Operator, ExecResult, error) {
		switch s := cd.stmt.(type) {
		case *ir.InsertStmt:
			return executeInsertWithPlan(st, s, cd.insert)
		case *ir.UpdateStmt:
			return executeUpdateWithPlan(st, s, cd.update)
		case *ir.DeleteStmt:
			return executeDeleteWithPlan(st, s, cd.del)
		default:
			return nil, ExecResult{}, fmt.Errorf("%w: %T is not a DML statement", ErrInvalidArgument, cd.stmt)
		}
	})
}
