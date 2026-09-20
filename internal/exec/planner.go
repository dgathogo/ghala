package exec

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// BuildPlan constructs a Volcano physical operator tree from a PRQL PipelineStmt.
func BuildPlan(stmt *prql.PipelineStmt, provider TableProvider, params []any) (Operator, error) {
	if stmt == nil {
		return nil, errors.New("cannot build plan from nil statement")
	}
	if provider == nil {
		return nil, errors.New("cannot build plan without table provider")
	}

	table, err := provider.GetTable(stmt.Source)
	if err != nil {
		return nil, err
	}

	var currentOp Operator = NewTableScanOperator(stmt.Source, table)

	// Rules-based optimization: check for index scan candidates in filter
	var indexOp Operator
	matchedFilterIdx := -1

	for idx, transform := range stmt.Transforms {
		if ft, ok := transform.(*prql.FilterTransform); ok {
			if bin, isBin := ft.Predicate.(*prql.BinaryExpr); isBin {
				col, err := extractFieldName(bin.Left)
				if err == nil {
					if idxMeta, found := FindMatchingIndex(table, col); found {
						targetVal, err := Eval(bin.Right, &EvalContext{Params: params})
						if err == nil {
							indexOp = NewIndexScanOperator(stmt.Source, idxMeta.Name, col, bin.Op, targetVal, table)
							matchedFilterIdx = idx
							break
						}
					}
				}
			}
		}
	}

	if indexOp != nil {
		currentOp = indexOp
	}

	for idx, transform := range stmt.Transforms {
		switch t := transform.(type) {
		case *prql.FilterTransform:
			if t.Predicate == nil {
				return nil, errors.New("filter transform missing predicate")
			}
			// Skip filter if completely pushed down to IndexScan
			if idx == matchedFilterIdx && indexOp != nil {
				continue
			}
			currentOp = NewFilterOperator(currentOp, t.Predicate, params)

		case *prql.SelectTransform:
			if len(t.Fields) == 0 {
				return nil, errors.New("select transform requires at least one field")
			}
			schema := make([]string, len(t.Fields))
			for i, f := range t.Fields {
				name, err := extractFieldName(f)
				if err != nil {
					return nil, err
				}
				if !columnExists(currentOp.Schema(), name) {
					return nil, fmt.Errorf("column %q not found in schema %v", name, currentOp.Schema())
				}
				schema[i] = name
			}
			currentOp = NewProjectOperator(currentOp, t.Fields, schema, params)

		case *prql.DeriveTransform:
			if len(t.Assignments) == 0 {
				return nil, errors.New("derive transform requires at least one assignment")
			}
			// Derive keeps all existing columns, and appends new computed columns
			existingSchema := currentOp.Schema()
			projections := make([]prql.Expr, 0, len(existingSchema)+len(t.Assignments))
			newSchema := make([]string, 0, len(existingSchema)+len(t.Assignments))

			for _, col := range existingSchema {
				projections = append(projections, &prql.IdentExpr{Name: col})
				newSchema = append(newSchema, col)
			}
			for _, assign := range t.Assignments {
				projections = append(projections, assign.Value)
				newSchema = append(newSchema, assign.Name)
			}
			currentOp = NewProjectOperator(currentOp, projections, newSchema, params)

		case *prql.SortTransform:
			if len(t.Fields) == 0 {
				return nil, errors.New("sort transform requires at least one field")
			}
			currentOp = NewSortOperator(currentOp, t.Fields)

		case *prql.TakeTransform:
			if t.Limit < 0 {
				return nil, fmt.Errorf("limit cannot be negative: %d", t.Limit)
			}
			currentOp = NewLimitOperator(currentOp, t.Limit, t.Offset)

		case *prql.JoinTransform:
			if t.On == nil {
				return nil, errors.New("join transform missing 'on' condition")
			}
			innerTable, err := provider.GetTable(t.Table)
			if err != nil {
				return nil, err
			}
			innerScan := NewTableScanOperator(t.Table, innerTable)
			joinOp, err := NewNestedLoopJoinOperator(currentOp, innerScan, t.Table, t.On, t.Side, params)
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

func extractFieldName(expr prql.Expr) (string, error) {
	switch e := expr.(type) {
	case *prql.IdentExpr:
		return e.Name, nil
	case *prql.FieldAccessExpr:
		return extractDottedPath(e), nil
	default:
		return "", fmt.Errorf("cannot extract field name from %T", expr)
	}
}

func columnExists(schema []string, col string) bool {
	for _, c := range schema {
		if strings.EqualFold(c, col) {
			return true
		}
	}
	if !strings.Contains(col, ".") {
		suffix := "." + strings.ToLower(col)
		for _, c := range schema {
			if strings.HasSuffix(strings.ToLower(c), suffix) {
				return true
			}
		}
	}
	parts := strings.Split(col, ".")
	for k := len(parts) - 1; k >= 1; k-- {
		prefix := strings.Join(parts[:k], ".")
		for _, c := range schema {
			if strings.EqualFold(c, prefix) {
				return true
			}
		}
	}
	return false
}
