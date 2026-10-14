package exec

import (
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/table"
)

// BuildPlan constructs a Volcano physical operator tree from a resolved IR
// pipeline. Name resolution has already happened in sema, so the planner only
// maps resolved transforms onto operators.
func BuildPlan(p *ir.Pipeline, provider table.Provider, params []any) (Operator, error) {
	if p == nil {
		return nil, errors.New("cannot build plan from nil pipeline")
	}
	if provider == nil {
		return nil, errors.New("cannot build plan without table provider")
	}

	var currentOp Operator
	var table *table.Table
	switch {
	case p.Relation != nil:
		currentOp = NewValuesOperator(p.Relation.Columns, p.Relation.Rows, params)
	case p.Subquery != nil:
		inner, err := BuildPlan(p.Subquery, provider, params)
		if err != nil {
			return nil, err
		}
		currentOp = NewMaterializeOperator(inner)
	default:
		t, err := provider.GetTable(p.Source)
		if err != nil {
			return nil, err
		}
		table = t
		currentOp = NewTableScanOperator(p.Source, table)
	}

	// Rules-based optimization: check for index scan candidates in filter.
	var indexOp Operator
	matchedFilterIdx := -1

	for idx, transform := range p.Transforms {
		if table == nil {
			break // relation literals have no indexes
		}
		ft, ok := transform.(*ir.Filter)
		if !ok {
			continue
		}
		bin, ok := ft.Predicate.(*ir.Binary)
		if !ok {
			continue
		}
		ref, ok := bin.Left.(*ir.ColumnRef)
		if !ok {
			continue
		}
		if idxMeta, found := FindMatchingIndex(table, ref.Name); found {
			targetVal, err := Eval(bin.Right, &EvalContext{Params: params})
			if err == nil {
				indexOp = NewIndexScanOperator(p.Source, idxMeta.Name, ref, bin.Op, targetVal, table)
				matchedFilterIdx = idx
				break
			}
		}
	}

	if indexOp != nil {
		currentOp = indexOp
	}

	for idx, transform := range p.Transforms {
		switch t := transform.(type) {
		case *ir.Filter:
			if t.Predicate == nil {
				return nil, errors.New("filter transform missing predicate")
			}
			// Skip filter if completely pushed down to IndexScan
			if idx == matchedFilterIdx && indexOp != nil {
				continue
			}
			currentOp = NewFilterOperator(currentOp, t.Predicate, params)

		case *ir.Select:
			if len(t.Fields) == 0 {
				return nil, errors.New("select transform requires at least one field")
			}
			currentOp = NewProjectOperator(currentOp, t.Fields, t.Names, params)

		case *ir.Derive:
			if len(t.Assignments) == 0 {
				return nil, errors.New("derive transform requires at least one assignment")
			}
			// Derive keeps all existing columns, and appends new computed columns.
			existingSchema := currentOp.Schema()
			projections := make([]ir.Expr, 0, len(existingSchema)+len(t.Assignments))
			newSchema := make([]string, 0, len(existingSchema)+len(t.Assignments))

			for i, col := range existingSchema {
				projections = append(projections, &ir.ColumnRef{Index: i, Name: col, Type: ir.TypeUnknown})
				newSchema = append(newSchema, col)
			}
			for _, assign := range t.Assignments {
				projections = append(projections, assign.Value)
				newSchema = append(newSchema, assign.Name)
			}
			currentOp = NewProjectOperator(currentOp, projections, newSchema, params)

		case *ir.Sort:
			if len(t.Fields) == 0 {
				return nil, errors.New("sort transform requires at least one field")
			}
			currentOp = NewSortOperator(currentOp, t.Fields)

		case *ir.Take:
			if t.Offset < 0 {
				return nil, fmt.Errorf("take offset cannot be negative: %d", t.Offset)
			}
			currentOp = NewLimitOperator(currentOp, t.Limit, t.Offset)

		case *ir.Join:
			if t.On == nil {
				return nil, errors.New("join transform missing a condition")
			}
			innerTable, err := provider.GetTable(t.Table)
			if err != nil {
				return nil, err
			}
			innerScan := NewTableScanOperator(t.Table, innerTable)
			prefix := t.Table
			if t.Alias != "" {
				prefix = t.Alias
			}
			joinOp, err := NewNestedLoopJoinOperator(currentOp, innerScan, prefix, t.On, t.Side, params)
			if err != nil {
				return nil, err
			}
			currentOp = joinOp

		default:
			return nil, fmt.Errorf("unsupported transform type %T", transform)
		}
	}

	return currentOp, nil
}
