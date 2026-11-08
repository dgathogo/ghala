package exec

import (
	"context"
	"io"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// ValuesOperator yields a fixed set of rows from an inline relation literal
// (`from [{a=1}, {a=2}]`). Each row's expressions are evaluated as the row is
// produced, so parameters are bound at execution time.
type ValuesOperator struct {
	names   []string
	rows    [][]prql.Expr
	params  []any
	evalCtx EvalContext
	idx     int
}

// NewValuesOperator creates a ValuesOperator over a relation literal.
func NewValuesOperator(columns []prql.Column, rows [][]prql.Expr, params []any) *ValuesOperator {
	names := make([]string, len(columns))
	for i, c := range columns {
		names[i] = c.Name
	}
	return &ValuesOperator{
		names:   names,
		rows:    rows,
		params:  params,
		evalCtx: EvalContext{Params: params},
	}
}

// Init resets the operator to the first row.
func (o *ValuesOperator) Init(ctx context.Context) error {
	o.idx = 0
	o.evalCtx = EvalContext{Params: o.params}
	return nil
}

// Next evaluates and returns the next row, or io.EOF when exhausted.
func (o *ValuesOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if o.idx >= len(o.rows) {
		return nil, io.EOF
	}
	row := o.rows[o.idx]
	o.idx++
	vals := make([]any, len(row))
	for i, e := range row {
		v, err := Eval(e, &o.evalCtx)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	return &Tuple{Values: vals}, nil
}

// Close releases resources (none).
func (o *ValuesOperator) Close() error { return nil }

// Schema returns the column names of the relation literal.
func (o *ValuesOperator) Schema() []string { return o.names }
