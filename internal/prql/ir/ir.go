// Package ir defines the resolved, typed intermediate representation produced by
// the sema package and consumed by the planner.
//
// It is the stable seam between the language front-end and execution: it imports
// only token (for source positions and operator kinds), so both sides can depend
// on it without depending on each other.
package ir

import "github.com/dgathogo/zenithdb/internal/prql/token"

// Type is the front-end type of a value. It is deliberately small; the exec
// boundary maps it to encoding.TypeID.
type Type uint8

const (
	// TypeUnknown is an unresolved or not-yet-inferred type.
	TypeUnknown Type = iota
	// TypeNull is the type of the null literal.
	TypeNull
	// TypeBool is a boolean.
	TypeBool
	// TypeInt is an integer.
	TypeInt
	// TypeFloat is a floating-point number.
	TypeFloat
	// TypeText is a string.
	TypeText
	// TypeDate is a date.
	TypeDate
	// TypeTimestamp is a date and time.
	TypeTimestamp
	// TypeBlob is a binary value.
	TypeBlob
	// TypeEnum is a declared enumeration.
	TypeEnum
	// TypeComposite is a declared composite (struct) type.
	TypeComposite
	// TypeArray is an array of values.
	TypeArray
	// TypeTuple is an anonymous tuple of named or positional fields.
	TypeTuple
	// TypeRange is a range value (`start..end`).
	TypeRange
)

// String returns a human-readable name for the type.
func (t Type) String() string {
	switch t {
	case TypeNull:
		return "null"
	case TypeBool:
		return "bool"
	case TypeInt:
		return "int"
	case TypeFloat:
		return "float"
	case TypeText:
		return "text"
	case TypeDate:
		return "date"
	case TypeTimestamp:
		return "timestamp"
	case TypeBlob:
		return "blob"
	case TypeEnum:
		return "enum"
	case TypeComposite:
		return "composite"
	case TypeArray:
		return "array"
	case TypeTuple:
		return "tuple"
	case TypeRange:
		return "range"
	default:
		return "unknown"
	}
}

// Column is a resolved column: a name, a type, and — for composite columns —
// the ordered fields reachable by dotted access. FieldID is the durable
// identifier of this field within its parent composite (opaque to the
// front-end; supplied by the schema provider) and is what a ColumnRef path
// stores so the executor can address the field in a materialized value.
type Column struct {
	Name    string
	Type    Type
	FieldID int
	Fields  []Column
}

// Pipeline is a resolved query pipeline. Exactly one of Source, Relation, or
// Subquery is set: Source names a table to scan, Relation is an inline relation
// literal, and Subquery is a nested pipeline.
type Pipeline struct {
	Source     string
	Relation   *Relation
	Subquery   *Pipeline
	Columns    []Column
	Transforms []Transform
}

// Relation is an inline relation literal: a fixed schema and a fixed set of
// rows. Rows[i][j] is the expression for row i, column j.
type Relation struct {
	Columns []Column
	Rows    [][]Expr
}

// Transform is a resolved pipeline step.
type Transform interface{ transformNode() }

// Filter keeps the rows for which Predicate is true.
type Filter struct{ Predicate Expr }

// Select projects Fields, naming them Names.
type Select struct {
	Fields []Expr
	Names  []string
}

// Derive appends Assignments to the input columns.
type Derive struct{ Assignments []Assignment }

// Sort orders rows by Fields.
type Sort struct{ Fields []SortField }

// Take limits the number of rows, skipping Offset. A negative Limit means no
// limit (an open-ended take range).
type Take struct{ Limit, Offset int64 }

// Join adds columns from another relation.
type Join struct {
	Table   string
	Alias   string
	On      Expr
	Side    string
	Columns []Column
}

func (*Filter) transformNode() {}
func (*Select) transformNode() {}
func (*Derive) transformNode() {}
func (*Sort) transformNode()   {}
func (*Take) transformNode()   {}
func (*Join) transformNode()   {}

// Assignment is a named expression in a derive.
type Assignment struct {
	Name  string
	Value Expr
}

// SortField is an ordering key.
type SortField struct {
	Expr Expr
	Desc bool
}

// Expr is a resolved expression.
type Expr interface{ exprNode() }

// ColumnRef references a column by its index in the input schema, with an
// optional path into a composite value. Name is retained for diagnostics.
type ColumnRef struct {
	Index int
	Path  []int
	Name  string
	Type  Type
}

// Literal is a constant value.
type Literal struct {
	Value any
	Type  Type
}

// Param is a parameter, bound positionally by Index (assigned by first
// appearance). Name is retained for diagnostics.
type Param struct {
	Name  string
	Index int
	Type  Type
}

// Unary is a unary operation.
type Unary struct {
	Op   token.Type
	Expr Expr
	Type Type
}

// Binary is a binary operation.
type Binary struct {
	Op    token.Type
	Left  Expr
	Right Expr
	Type  Type
}

// IsNull tests a value for nullness (PRQL's `x == null` / `x != null`).
type IsNull struct {
	Expr Expr
	Not  bool
}

// CallArg is a resolved function-call argument. Name is empty for a positional
// argument, or the parameter name for a named argument.
type CallArg struct {
	Name  string
	Value Expr
}

// Call is a function invocation.
type Call struct {
	Func string
	Args []CallArg
	Type Type
}

// FStringPart is one segment of a resolved f-string: literal text (Expr == nil)
// or an interpolated value.
type FStringPart struct {
	Text string
	Expr Expr
}

// FString builds a string from literal text and interpolated values.
type FString struct {
	Parts []FStringPart
	Type  Type
}

// Array is an array literal.
type Array struct {
	Items []Expr
	Type  Type
}

// TupleField is a resolved tuple field. Name is empty for a positional field.
type TupleField struct {
	Name  string
	Value Expr
}

// Tuple is an anonymous tuple literal.
type Tuple struct {
	Fields []TupleField
	Type   Type
}

// Range is a range value: Start..End, inclusive, with either bound optional
// (a nil bound is open).
type Range struct {
	Start Expr
	End   Expr
	Type  Type
}

// RowRef is a whole-row reference: PRQL's bare `this` / `that`. Offset is the
// index of the first column in the active tuple and Names are the field names,
// so the executor can materialize the row as a tuple value.
type RowRef struct {
	Which  string
	Offset int
	Names  []string
	Type   Type
}

func (*ColumnRef) exprNode() {}
func (*Literal) exprNode()   {}
func (*Param) exprNode()     {}
func (*Unary) exprNode()     {}
func (*Binary) exprNode()    {}
func (*IsNull) exprNode()    {}
func (*Call) exprNode()      {}
func (*FString) exprNode()   {}
func (*Array) exprNode()     {}
func (*Tuple) exprNode()     {}
func (*Range) exprNode()     {}
func (*RowRef) exprNode()    {}
