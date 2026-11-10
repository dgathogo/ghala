package stmt

import (
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// returning accumulates the rows a DML statement affects, projected through its
// `returning` clause. A nil *returning is a no-op, so a statement without a
// returning clause needs no branch.
type returning struct {
	assigns []prql.Assignment
	params  []any
	columns []string
	rows    [][]any
}

// newReturning builds a collector for a returning clause, or nil when there is
// none.
func newReturning(assigns []prql.Assignment, params []any) *returning {
	if len(assigns) == 0 {
		return nil
	}
	cols := make([]string, len(assigns))
	for i, a := range assigns {
		cols[i] = a.Name
	}
	return &returning{assigns: assigns, params: params, columns: cols}
}

// add projects one affected row and appends it. It is a no-op on a nil
// collector.
func (r *returning) add(row []any) error {
	if r == nil {
		return nil
	}
	ctx := &exec.EvalContext{Tuple: &exec.Tuple{Values: row}, Params: r.params}
	out := make([]any, len(r.assigns))
	for i, a := range r.assigns {
		v, err := exec.Eval(a.Value, ctx)
		if err != nil {
			return err
		}
		out[i] = v
	}
	r.rows = append(r.rows, out)
	return nil
}

// publish copies the collected rows onto the executor. It is a no-op on a nil
// collector, so a statement without a returning clause leaves the fields nil.
func (r *returning) publish(e *DMLExecutor) {
	if r == nil {
		return
	}
	e.ReturningColumns = r.columns
	e.ReturningRows = r.rows
}
