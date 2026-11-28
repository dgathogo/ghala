package exec

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// AppendOperator concatenates two relations (UNION ALL): every row of the left
// followed by every row of the right. The two sides must already share a schema
// (the planner aligns them for `append by:name`).
type AppendOperator struct {
	Left        Operator
	Right       Operator
	onRight     bool
	rightInited bool
}

// NewAppendOperator creates an AppendOperator.
func NewAppendOperator(left, right Operator) *AppendOperator {
	return &AppendOperator{Left: left, Right: right}
}

func (op *AppendOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.onRight = false
	op.rightInited = false
	return op.Left.Init(ctx)
}

func (op *AppendOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if !op.onRight {
		tup, err := op.Left.Next(ctx)
		if !errors.Is(err, io.EOF) {
			return tup, err
		}
		op.onRight = true
		if err := op.Right.Init(ctx); err != nil {
			return nil, err
		}
		op.rightInited = true
	}
	return op.Right.Next(ctx)
}

func (op *AppendOperator) Close() error {
	_ = op.Left.Close()
	if op.rightInited {
		op.rightInited = false
		return op.Right.Close()
	}
	return nil
}

func (op *AppendOperator) Schema() []string {
	return op.Left.Schema()
}

// SetOpOperator implements `remove` (EXCEPT ALL) and `intersect` (INTERSECT
// ALL). It drains the right side into a multiset of row keys, then streams the
// left, matching one-for-one: `remove` keeps the unmatched left rows and
// `intersect` keeps the matched ones. The two sides must share a schema.
type SetOpOperator struct {
	Left  Operator
	Right Operator
	// Keep is true for `intersect` (keep matched rows) and false for `remove`
	// (keep unmatched rows).
	Keep bool

	counts map[string]int
	buf    []byte
}

// NewSetOpOperator creates a SetOpOperator. keep selects intersect semantics.
func NewSetOpOperator(left, right Operator, keep bool) *SetOpOperator {
	return &SetOpOperator{Left: left, Right: right, Keep: keep}
}

func (op *SetOpOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	if err := op.Right.Init(ctx); err != nil {
		return err
	}
	op.counts = make(map[string]int)
	for {
		if err := CheckContext(ctx); err != nil {
			return err
		}
		tup, err := op.Right.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		op.buf = rowKey(op.buf[:0], tup)
		op.counts[string(op.buf)]++
	}
	return op.Left.Init(ctx)
}

func (op *SetOpOperator) Next(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		tup, err := op.Left.Next(ctx)
		if err != nil {
			return nil, err
		}
		op.buf = rowKey(op.buf[:0], tup)
		n := op.counts[string(op.buf)]
		if op.Keep {
			if n > 0 {
				op.counts[string(op.buf)] = n - 1
				return tup, nil
			}
			continue
		}
		if n > 0 {
			op.counts[string(op.buf)] = n - 1
			continue
		}
		return tup, nil
	}
}

func (op *SetOpOperator) Close() error {
	op.counts = nil
	op.buf = nil
	_ = op.Left.Close()
	return op.Right.Close()
}

func (op *SetOpOperator) Schema() []string {
	return op.Left.Schema()
}

// rowKey appends a canonical encoding of a tuple's values to b, so two rows
// hash together exactly when their values are equal.
func rowKey(b []byte, t *Tuple) []byte {
	for _, v := range t.Values {
		b = appendGroupKey(b, v)
	}
	return b
}

// alignByName projects both sides of an `append by:name` onto the union of
// their column names, so the two sides align positionally. A column missing
// from one side is filled with NULL.
func alignByName(left, right Operator) (Operator, Operator) {
	merged := mergeSchemas(left.Schema(), right.Schema())
	return projectToSchema(left, merged), projectToSchema(right, merged)
}

// mergeSchemas returns the union of two schemas, left-first, matching by
// case-insensitive name.
func mergeSchemas(left, right []string) []string {
	merged := make([]string, 0, len(left)+len(right))
	seen := make(map[string]bool, len(left)+len(right))
	add := func(names []string) {
		for _, name := range names {
			key := strings.ToLower(name)
			if seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, name)
		}
	}
	add(left)
	add(right)
	return merged
}

// projectToSchema wraps op in a projection that emits the named columns in
// order, filling a column the input lacks with NULL.
func projectToSchema(op Operator, schema []string) Operator {
	have := make(map[string]int, len(op.Schema()))
	for i, name := range op.Schema() {
		have[strings.ToLower(name)] = i
	}
	exprs := make([]prql.Expr, len(schema))
	for i, name := range schema {
		if idx, ok := have[strings.ToLower(name)]; ok {
			exprs[i] = &prql.ColumnRef{Index: idx, Name: name, Type: prql.TypeUnknown}
		} else {
			exprs[i] = &prql.Literal{Value: nil, Type: prql.TypeNull}
		}
	}
	return NewProjectOperator(op, exprs, schema, nil)
}
