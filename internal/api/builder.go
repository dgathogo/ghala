// Package api provides a programmatic query builder for constructing and executing PRQL query plans.
package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"zenithdb/internal/exec"
	"zenithdb/internal/prql"
)

// Expr represents any PRQL expression.
type Expr = prql.Expr

// Assignment represents a named expression in derive transforms.
type Assignment = prql.Assignment

// PipelineStmt represents a full PRQL pipelined query AST.
type PipelineStmt = prql.PipelineStmt

// TableProvider provides schema and row access for table scans.
type TableProvider = exec.TableProvider

// Operator is the Volcano-style iterator interface.
type Operator = exec.Operator

// Tuple represents a data row passing through Volcano execution operators.
type Tuple = exec.Tuple

// QueryBuilder constructs and executes PRQL query plans programmatically.
type QueryBuilder struct {
	table      string
	transforms []prql.Transform
}

// From initializes a fluent query builder for the given table.
func From(table string) *QueryBuilder {
	return &QueryBuilder{
		table: table,
	}
}

// Filter appends a filter predicate transform.
func (q *QueryBuilder) Filter(pred Expr) *QueryBuilder {
	q.transforms = append(q.transforms, &prql.FilterTransform{
		Predicate: pred,
	})
	return q
}

// Select appends a projection transform for the specified field names.
func (q *QueryBuilder) Select(fields ...string) *QueryBuilder {
	exprs := make([]Expr, len(fields))
	for i, f := range fields {
		exprs[i] = Col(f)
	}
	q.transforms = append(q.transforms, &prql.SelectTransform{
		Fields: exprs,
	})
	return q
}

// Derive appends a computed assignment transform.
func (q *QueryBuilder) Derive(assignments ...Assignment) *QueryBuilder {
	q.transforms = append(q.transforms, &prql.DeriveTransform{
		Assignments: assignments,
	})
	return q
}

// Sort appends an ordering transform. Prepending '-' specifies descending order.
func (q *QueryBuilder) Sort(fields ...string) *QueryBuilder {
	sortFields := make([]prql.SortField, len(fields))
	for i, f := range fields {
		desc := false
		name := f
		if strings.HasPrefix(f, "-") {
			desc = true
			name = strings.TrimPrefix(f, "-")
		}
		sortFields[i] = prql.SortField{
			Expr: Col(name),
			Desc: desc,
		}
	}
	q.transforms = append(q.transforms, &prql.SortTransform{
		Fields: sortFields,
	})
	return q
}

// Take limits output tuples.
func (q *QueryBuilder) Take(limit int64) *QueryBuilder {
	q.transforms = append(q.transforms, &prql.TakeTransform{
		Limit:  limit,
		Offset: 0,
	})
	return q
}

// Offset sets pagination offset.
func (q *QueryBuilder) Offset(offset int64) *QueryBuilder {
	for _, v := range slices.Backward(q.transforms) {
		if t, ok := v.(*prql.TakeTransform); ok {
			t.Offset = offset
			return q
		}
	}
	q.transforms = append(q.transforms, &prql.TakeTransform{
		Limit:  -1,
		Offset: offset,
	})
	return q
}

// Join constants
const (
	InnerJoin = "inner"
	LeftJoin  = "left"
)

// Join appends a relational join transform.
func (q *QueryBuilder) Join(table string, on Expr, side ...string) *QueryBuilder {
	joinSide := InnerJoin
	if len(side) > 0 && side[0] != "" {
		joinSide = side[0]
	}
	q.transforms = append(q.transforms, &prql.JoinTransform{
		Table: table,
		On:    on,
		Side:  joinSide,
	})
	return q
}

// Build generates the underlying PRQL PipelineStmt AST.
func (q *QueryBuilder) Build() *PipelineStmt {
	return &prql.PipelineStmt{
		Source:     q.table,
		Transforms: q.transforms,
	}
}

// Plan compiles the query into an executable Volcano operator tree.
func (q *QueryBuilder) Plan(provider TableProvider, params ...any) (Operator, error) {
	if q.table == "" {
		return nil, errors.New("query table cannot be empty")
	}
	stmt := q.Build()
	return exec.BuildPlan(stmt, provider, params)
}

// Execute compiles and runs the query, collecting all result tuples.
func (q *QueryBuilder) Execute(ctx context.Context, provider TableProvider, params ...any) ([]*Tuple, error) {
	plan, err := q.Plan(provider, params...)
	if err != nil {
		return nil, err
	}
	if err := plan.Init(ctx); err != nil {
		return nil, err
	}
	defer func() {
		_ = plan.Close()
	}()

	var tuples []*exec.Tuple
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return nil, err
		}
		tuples = append(tuples, tup)
	}

	return tuples, nil
}

// -------------------------------------------------------------------------
// Expression Helpers
// -------------------------------------------------------------------------

// Col returns a column identifier or dotted path expression.
func Col(name string) Expr {
	parts := strings.Split(name, ".")
	if len(parts) == 1 {
		return &prql.IdentExpr{Name: parts[0]}
	}
	var curr Expr = &prql.IdentExpr{Name: parts[0]}
	for i := 1; i < len(parts); i++ {
		curr = &prql.FieldAccessExpr{
			Parent: curr,
			Field:  parts[i],
		}
	}
	return curr
}

// Val converts a Go value into a literal or expression.
func Val(v any) Expr {
	if expr, ok := v.(Expr); ok {
		return expr
	}
	switch val := v.(type) {
	case string:
		return &prql.LiteralExpr{Type: prql.TokenString, Value: val}
	case int:
		return &prql.LiteralExpr{Type: prql.TokenNumber, Value: strconv.Itoa(val)}
	case int64:
		return &prql.LiteralExpr{Type: prql.TokenNumber, Value: strconv.FormatInt(val, 10)}
	case float64:
		return &prql.LiteralExpr{Type: prql.TokenNumber, Value: fmt.Sprintf("%v", val)}
	case bool:
		str := "false"
		if val {
			str = "true"
		}
		return &prql.LiteralExpr{Type: prql.TokenKeyword, Value: str}
	case nil:
		return &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "null"}
	default:
		return &prql.LiteralExpr{Type: prql.TokenString, Value: fmt.Sprintf("%v", v)}
	}
}

// Eq creates an equality expression (col == val).
func Eq(col string, val any) Expr {
	return &prql.BinaryExpr{
		Left:  Col(col),
		Op:    prql.TokenEq,
		Right: Val(val),
	}
}

// Neq creates an inequality expression (col != val).
func Neq(col string, val any) Expr {
	return &prql.BinaryExpr{
		Left:  Col(col),
		Op:    prql.TokenNeq,
		Right: Val(val),
	}
}

// Lt creates a less-than expression (col < val).
func Lt(col string, val any) Expr {
	return &prql.BinaryExpr{
		Left:  Col(col),
		Op:    prql.TokenLt,
		Right: Val(val),
	}
}

// Lte creates a less-than-or-equal expression (col <= val).
func Lte(col string, val any) Expr {
	return &prql.BinaryExpr{
		Left:  Col(col),
		Op:    prql.TokenLte,
		Right: Val(val),
	}
}

// Gt creates a greater-than expression (col > val).
func Gt(col string, val any) Expr {
	return &prql.BinaryExpr{
		Left:  Col(col),
		Op:    prql.TokenGt,
		Right: Val(val),
	}
}

// Gte creates a greater-than-or-equal expression (col >= val).
func Gte(col string, val any) Expr {
	return &prql.BinaryExpr{
		Left:  Col(col),
		Op:    prql.TokenGte,
		Right: Val(val),
	}
}

// And combines expressions with logical AND.
func And(exprs ...Expr) Expr {
	if len(exprs) == 0 {
		return &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "true"}
	}
	res := exprs[0]
	for i := 1; i < len(exprs); i++ {
		res = &prql.BinaryExpr{
			Left:  res,
			Op:    prql.TokenAnd,
			Right: exprs[i],
		}
	}
	return res
}

// Or combines expressions with logical OR.
func Or(exprs ...Expr) Expr {
	if len(exprs) == 0 {
		return &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "false"}
	}
	res := exprs[0]
	for i := 1; i < len(exprs); i++ {
		res = &prql.BinaryExpr{
			Left:  res,
			Op:    prql.TokenOr,
			Right: exprs[i],
		}
	}
	return res
}

// Not negates an expression.
func Not(expr Expr) Expr {
	return &prql.UnaryExpr{
		Op:   prql.TokenNot,
		Expr: expr,
	}
}

// Param returns a positional parameter ($1, $2, ...).
func Param(index int) Expr {
	return &prql.ParamExpr{Index: index}
}

// Assign creates a named assignment for derive transforms.
func Assign(name string, val any) Assignment {
	return prql.Assignment{
		Name:  name,
		Value: Val(val),
	}
}

// Add creates an addition expression.
func Add(left, right any) Expr {
	return &prql.BinaryExpr{
		Left:  toExprOrCol(left),
		Op:    prql.TokenPlus,
		Right: toExprOrCol(right),
	}
}

// Sub creates a subtraction expression.
func Sub(left, right any) Expr {
	return &prql.BinaryExpr{
		Left:  toExprOrCol(left),
		Op:    prql.TokenMinus,
		Right: toExprOrCol(right),
	}
}

// Mul creates a multiplication expression.
func Mul(left, right any) Expr {
	return &prql.BinaryExpr{
		Left:  toExprOrCol(left),
		Op:    prql.TokenStar,
		Right: toExprOrCol(right),
	}
}

// Div creates a division expression.
func Div(left, right any) Expr {
	return &prql.BinaryExpr{
		Left:  toExprOrCol(left),
		Op:    prql.TokenSlash,
		Right: toExprOrCol(right),
	}
}

func toExprOrCol(v any) Expr {
	if expr, ok := v.(Expr); ok {
		return expr
	}
	if s, ok := v.(string); ok {
		return Col(s)
	}
	return Val(v)
}
