package exec

import (
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// BuildPlan constructs a Volcano physical operator tree from a resolved IR
// pipeline. Name resolution has already happened in sema, so the planner only
// maps resolved transforms onto operators.
func BuildPlan(p *prql.Pipeline, provider table.Provider, params []any) (Operator, error) {
	if p == nil {
		return nil, errors.New("cannot build plan from nil pipeline")
	}
	if provider == nil {
		return nil, errors.New("cannot build plan without table provider")
	}

	var currentOp Operator
	var view table.View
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
		v, err := provider.GetTable(p.Source)
		if err != nil {
			return nil, err
		}
		view = v
		currentOp = NewTableScanOperator(p.Source, view)
	}

	// Rules-based optimization: check for index scan candidates in filter.
	var indexOp Operator
	matchedFilterIdx := -1

	for idx, transform := range p.Transforms {
		if view == nil {
			break // relation literals have no indexes
		}
		ft, ok := transform.(*prql.Filter)
		if !ok {
			continue
		}
		bin, ok := ft.Predicate.(*prql.Binary)
		if !ok {
			continue
		}
		ref, ok := bin.Left.(*prql.ColumnRef)
		if !ok {
			continue
		}
		if idxMeta, found := FindMatchingIndex(view, ref.Name); found {
			targetVal, err := Eval(bin.Right, &EvalContext{Params: params})
			if err == nil {
				indexOp = NewIndexScanOperator(p.Source, idxMeta.Name, ref, bin.Op, targetVal, view)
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
		case *prql.Filter:
			if t.Predicate == nil {
				return nil, errors.New("filter transform missing predicate")
			}
			// Skip filter if completely pushed down to IndexScan
			if idx == matchedFilterIdx && indexOp != nil {
				continue
			}
			currentOp = NewFilterOperator(currentOp, t.Predicate, params)

		case *prql.Select:
			if len(t.Fields) == 0 {
				return nil, errors.New("select transform requires at least one field")
			}
			currentOp = NewProjectOperator(currentOp, t.Fields, t.Names, params)

		case *prql.Derive:
			if len(t.Assignments) == 0 {
				return nil, errors.New("derive transform requires at least one assignment")
			}
			// Derive keeps all existing columns, and appends new computed columns.
			existingSchema := currentOp.Schema()
			projections := make([]prql.Expr, 0, len(existingSchema)+len(t.Assignments))
			newSchema := make([]string, 0, len(existingSchema)+len(t.Assignments))

			for i, col := range existingSchema {
				projections = append(projections, &prql.ColumnRef{Index: i, Name: col, Type: prql.TypeUnknown})
				newSchema = append(newSchema, col)
			}
			for _, assign := range t.Assignments {
				projections = append(projections, assign.Value)
				newSchema = append(newSchema, assign.Name)
			}
			currentOp = NewProjectOperator(currentOp, projections, newSchema, params)

		case *prql.Sort:
			if len(t.Fields) == 0 {
				return nil, errors.New("sort transform requires at least one field")
			}
			currentOp = NewSortOperator(currentOp, t.Fields)

		case *prql.Take:
			if t.Offset < 0 {
				return nil, fmt.Errorf("take offset cannot be negative: %d", t.Offset)
			}
			currentOp = NewLimitOperator(currentOp, t.Limit, t.Offset)

		case *prql.Join:
			if t.On == nil {
				return nil, errors.New("join transform missing a condition")
			}
			innerView, err := provider.GetTable(t.Table)
			if err != nil {
				return nil, err
			}
			innerScan := NewTableScanOperator(t.Table, innerView)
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
