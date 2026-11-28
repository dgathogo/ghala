package exec

import (
	"context"
	"errors"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// ErrConstraintViolation indicates a primary key or not-null constraint violation.
// It is owned by the storage layer, which enforces index uniqueness, and
// re-exported here so callers keep a single sentinel identity.
var ErrConstraintViolation = table.ErrConstraintViolation

// ErrInvalidOperation indicates an unsupported operation (e.g. whole-composite index).
var ErrInvalidOperation = errors.New("zenithdb: invalid operation")

// ErrTypeMismatch indicates incompatible types in expressions, comparisons, or
// DML. It is owned by the front-end (sema), which rejects a cross-family
// comparison at plan time, and re-exported here so the executor's runtime type
// errors and the plan-time comparison error share one sentinel identity.
var ErrTypeMismatch = prql.ErrTypeMismatch

// ErrInvalidEnumLabel indicates a label that does not belong to the declared enum.
var ErrInvalidEnumLabel = errors.New("zenithdb: invalid enum label")

// ErrUnimplemented indicates a construct the backend cannot execute yet. It is
// the boundary gate for abstract types that have no concrete storage encoding.
var ErrUnimplemented = errors.New("zenithdb: not implemented")

// ErrColumnNotFound indicates a DML reference to a column the target table
// does not declare. Owned here so the statement executors and the engine
// re-export keep a single sentinel identity.
var ErrColumnNotFound = errors.New("zenithdb: column not found")

// Tuple represents a data row passing through Volcano execution operators.
type Tuple struct {
	RowID  page.RowID
	Values []any
}

// Clone returns a copy of the tuple that the caller owns. The operator tree
// hands out borrowed tuples — a tuple returned by Next is valid only until the
// next Next call — so a blocking operator that retains a tuple across calls
// must Clone it first.
func (t *Tuple) Clone() *Tuple {
	vals := make([]any, len(t.Values))
	copy(vals, t.Values)
	return &Tuple{RowID: t.RowID, Values: vals}
}

// TupleValue is a first-class tuple value produced by a tuple literal. Fields
// are ordered; Name is empty for a positional field.
type TupleValue struct {
	Fields []TupleFieldValue
}

// TupleFieldValue is one field of a TupleValue.
type TupleFieldValue struct {
	Name  string
	Value any
}

// RangeValue is a first-class range value (PRQL's `start..end`), inclusive on
// both ends. Either bound may be absent, giving an open range.
type RangeValue struct {
	Start    any
	End      any
	HasStart bool
	HasEnd   bool
}

// Contains reports whether v falls within the range (inclusive). A NULL value
// is never contained.
func (r *RangeValue) Contains(v any) bool {
	if r == nil || isNullValue(v) {
		return false
	}
	if r.HasStart && CompareValues(v, r.Start) < 0 {
		return false
	}
	if r.HasEnd && CompareValues(v, r.End) > 0 {
		return false
	}
	return true
}

// Operator is the Volcano-style iterator interface (Open/Init, Next, Close).
type Operator interface {
	// Init initializes or resets the operator.
	Init(ctx context.Context) error

	// Next returns the next tuple, or io.EOF when exhausted. The returned tuple
	// is owned by the operator and is only valid until the next Next call; a
	// caller that retains it across calls must Clone it.
	Next(ctx context.Context) (*Tuple, error)

	// Close releases any resources held by the operator.
	Close() error

	// Schema returns the ordered column names produced by this operator.
	Schema() []string
}

// Batch is a reusable group of rows handed between operators. The backing
// arrays are reused across calls; an operator that retains a row must copy it.
// It is the scan's table.Batch — the type is owned below exec so the scan can
// produce it — aliased here so the operator seam reads naturally.
type Batch = table.Batch

// BatchOperator is implemented by operators that can produce a batch of rows at
// once. Operators that do not implement it are adapted by draining Next (see
// AsBatch), so the plan keeps working through the seam. The returned batch is
// borrowed — it is valid only until the next call.
type BatchOperator interface {
	Operator
	NextBatch(ctx context.Context) (*Batch, error)
}

// CheckContext reports ctx's cancellation error without blocking. Callers must
// pass a non-nil context.
func CheckContext(ctx context.Context) error {
	// A context whose Done channel is nil is never canceled, so skip the select
	// (which the runtime compiles to a non-blocking receive) on the hot path.
	done := ctx.Done()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return ctx.Err()
	default:
		return nil
	}
}
