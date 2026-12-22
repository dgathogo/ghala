// Package ir defines the resolved, typed intermediate representation produced by
// the sema package and consumed by the planner.
//
// It is the stable seam between the language front-end and execution: it imports
// only token (for source positions and operator kinds), so both sides can depend
// on it without depending on each other.
package ir

import (
	"slices"

	"ghala.dev/internal/prql/token"
)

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
	// TypeTime is a time of day.
	TypeTime
	// TypeTimestamp is a date and time.
	TypeTimestamp
	// TypeUUID is a universally unique identifier.
	TypeUUID
	// TypeJSON is a JSON document.
	TypeJSON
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
	// TypeBlob is a variable-length binary payload (arbitrary bytes).
	TypeBlob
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
	case TypeTime:
		return "time"
	case TypeTimestamp:
		return "timestamp"
	case TypeUUID:
		return "uuid"
	case TypeJSON:
		return "json"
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
	case TypeBlob:
		return "blob"
	default:
		return "unknown"
	}
}

// Join side constants supported by ir.Join.Side.
const (
	JoinInner = "inner"
	JoinLeft  = "left"
	JoinRight = "right"
	JoinFull  = "full"
	JoinSemi  = "semi"
	JoinAnti  = "anti"
)

// Column is a resolved column: a name, discrete identifier segments, a type,
// declared type identity (TypeName / EnumID), and (for composite columns) the
// ordered fields reachable by dotted access. FieldID is the durable identifier
// of this field within its parent composite (opaque to the front-end; supplied
// by the schema provider) and is what a ColumnRef path stores so the executor
// can address the field in a materialized value.
type Column struct {
	Name     string
	Segments []string
	Type     Type
	TypeName string
	EnumID   int
	FieldID  int
	Fields   []Column
	// PrimaryKey reports whether the column is the table's primary key.
	// It is populated by the schema provider for top-level columns and is
	// false for composite leaves.
	PrimaryKey bool
	// Unique reports whether the column carries a single-column unique index.
	// Like PrimaryKey it is populated by the schema provider for top-level
	// columns only.
	Unique bool
}

// Pipeline is a resolved query pipeline. Exactly one of Source, Relation, or
// Subquery is set: Source names a table to scan, Relation is an inline relation
// literal, and Subquery is a nested pipeline.
type Pipeline struct {
	Source         string
	SourceSegments []string
	SourceAlias    string
	Relation       *Relation
	Subquery       *Pipeline
	Columns        []Column
	Transforms     []Transform
	// Explain marks an `explain` pipeline: the engine returns the plan text
	// instead of executing it.
	Explain bool
	// Analyze marks an `explain analyze` pipeline: the engine executes it and
	// returns the plan text annotated with per-operator actual rows and wall
	// time. It is only meaningful when Explain is also set.
	Analyze bool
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

// Select projects Fields, naming them Names and preserving discrete Segments.
type Select struct {
	Fields   []Expr
	Names    []string
	Segments [][]string
}

// Derive appends Assignments to the input columns.
type Derive struct{ Assignments []Assignment }

// Sort orders rows by Fields.
type Sort struct{ Fields []SortField }

// Take selects the 1-based inclusive row range [Start, End]. A nil Start begins
// at the first row; a nil End leaves the range open-ended. `take n` is the range
// [1, n]. Bounds are integer expressions (literals or parameters) evaluated when
// the plan is built, so a parameterized bound is supported.
type Take struct {
	Start Expr
	End   Expr
}

// Join adds columns from another relation (either a base table named by Table
// or a subquery/CTE pipeline in Relation).
type Join struct {
	Table    string
	Alias    string
	Relation *Pipeline
	On       Expr
	Side     string
	Columns  []Column
}

// Aggregate summarizes the input relation into one row per group (or a single
// row when the input is not grouped). Assignments are named aggregate
// expressions; each value is an aggregate function call.
type Aggregate struct{ Assignments []Assignment }

// Group partitions the input rows by Keys and applies Body to each partition.
// Keys are named so the output schema can carry the key columns.
type Group struct {
	Keys []Assignment
	Body Transform
}

// SetOp combines the current relation with another: `append` (union all),
// `remove` (except all), or `intersect` (intersect all). Relation is the
// right-hand pipeline. ByName is set for `append by:name`, which aligns the two
// sides by column name rather than position.
type SetOp struct {
	Kind     string
	Relation *Pipeline
	ByName   bool
}

// Window computes window assignments over the input relation, in its current
// order. Assignments are scalar expressions or window-function calls: an
// aggregate broadcasts to every row, and the order-sensitive functions
// (`row_number`, `first`, `last`, `lag`, `lead`, `rank`, `rank_dense`) read the
// input in order, so a preceding `sort` establishes the window order.
//
// A Window wrapped in a Group body is computed per partition. Order is the
// ordering `rank`/`rank_dense` rank against, populated from the immediately
// preceding `sort`. Frame selects the rows an aggregate sees for each row; a
// nil Frame broadcasts the aggregate over the whole partition.
type Window struct {
	Assignments []Assignment
	Order       []SortField
	Frame       *WindowFrame
}

// WindowFrameKind selects how a window frame's bounds are interpreted.
type WindowFrameKind uint8

const (
	// FrameRows bounds the frame by row offsets relative to the current row.
	FrameRows WindowFrameKind = iota
	// FrameRange bounds the frame by order-value offsets relative to the
	// current row's order value.
	FrameRange
)

// WindowFrame selects the rows an aggregate sees for each row. A nil Start is
// unbounded preceding; a nil End is unbounded following. Bounds are inclusive.
// `expanding:true` is FrameRows with a nil Start and End 0; `rolling:n` is
// FrameRows with Start -(n-1) and End 0.
type WindowFrame struct {
	Kind  WindowFrameKind
	Start *float64
	End   *float64
}

// SearchWeight pairs a column name with its BM25F boost weight in SearchTransform.
type SearchWeight struct {
	Column string
	Weight float64
}

// SearchTransform represents a resolved `search` full-text query transform.
type SearchTransform struct {
	Query   Expr
	On      []string
	OnCols  []ColumnRef
	Weights []SearchWeight
	Score   string
	Index   string
	Mode    string
}

func (*Filter) transformNode()          {}
func (*Select) transformNode()          {}
func (*Derive) transformNode()          {}
func (*Sort) transformNode()            {}
func (*Take) transformNode()            {}
func (*Join) transformNode()            {}
func (*Aggregate) transformNode()       {}
func (*Group) transformNode()           {}
func (*SetOp) transformNode()           {}
func (*Window) transformNode()          {}
func (*SearchTransform) transformNode() {}

// Assignment is a named expression in a derive, select, update, or returning clause.
type Assignment struct {
	Name     string
	Segments []string
	Value    Expr
}

// SortField is an ordering key.
type SortField struct {
	Expr Expr
	Desc bool
}

// Expr is a resolved expression.
type Expr interface{ exprNode() }

// ColumnRef references a column by its index in the input schema, with an
// optional path into a composite value. Name and Segments are retained for
// diagnostics and canonical unparsing; RootQuoted records whether a 2+-segment
// path root was backtick-quoted or collides with built-in/enum prefixes.
type ColumnRef struct {
	Index      int
	Path       []int
	Name       string
	Segments   []string
	RootQuoted bool
	Type       Type
	TypeName   string
	EnumID     int
}

// ExcludedRef references a column of the proposed row in an `on conflict … do
// update` assignment (the `excluded.<col>` qualifier). It resolves against the
// statement's proposed row rather than the existing row the assignment is
// otherwise evaluated over.
type ExcludedRef struct {
	Index      int
	Path       []int
	Name       string
	Segments   []string
	RootQuoted bool
	Type       Type
	TypeName   string
	EnumID     int
}

// Literal is a constant value.
type Literal struct {
	Value any
	Type  Type
}

// BlobLit is a decoded hex byte-string literal (`x"..."` or `x'...'`).
// Data holds the raw decoded bytes and Hex holds the canonical lowercase hex.
type BlobLit struct {
	Data []byte
	Hex  string
	Type Type
}

// Param is a parameter, bound positionally by Index (assigned by first
// appearance). Name is retained for diagnostics; TypeName and EnumID preserve
// declared enum/composite identity when coerced.
type Param struct {
	Name     string
	Index    int
	Type     Type
	TypeName string
	EnumID   int
}

// Unary is a unary operation.
type Unary struct {
	Expr Expr
	Op   token.Type
	Type Type
}

// Binary is a binary operation.
type Binary struct {
	Left  Expr
	Right Expr
	Op    token.Type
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
	Name     string
	Segments []string
	Value    Expr
	Type     Type
	TypeName string
	EnumID   int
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
// RowRef evaluates to the entire active tuple (this or that) as a tuple,
// so the executor can materialize the row as a tuple value.
type RowRef struct {
	Which  string
	Offset int
	Names  []string
	Type   Type
}

// EnumRef is a reference to a declared enum member, e.g. `UserRole.admin`.
// EnumID is the enum type's opaque identity (assigned by the schema provider);
// Value is the member's declared 16-bit value, resolved by the front-end, so
// the backend needs no member-table lookup to materialize it. Index and
// Member are retained for diagnostics.
type EnumRef struct {
	EnumID   int
	TypeName string
	Member   string
	Index    int
	Value    int16
	Type     Type
}

// Case is a `case [ cond => value, ... ]` expression: the first branch whose
// condition is true wins; with no match the result is null.
type Case struct {
	Branches []CaseBranch
	Type     Type
}

// CaseBranch is one `cond => value` arm of a case expression.
type CaseBranch struct {
	Condition Expr
	Value     Expr
}

func (*ColumnRef) exprNode()   {}
func (*ExcludedRef) exprNode() {}
func (*Literal) exprNode()     {}
func (*BlobLit) exprNode()     {}
func (*Param) exprNode()       {}
func (*Unary) exprNode()       {}
func (*Binary) exprNode()      {}
func (*IsNull) exprNode()      {}
func (*Call) exprNode()        {}
func (*FString) exprNode()     {}
func (*Array) exprNode()       {}
func (*Tuple) exprNode()       {}
func (*Range) exprNode()       {}
func (*RowRef) exprNode()      {}
func (*EnumRef) exprNode()     {}
func (*Case) exprNode()        {}

// WalkExpr visits e and its children in pre-order. Returning false from fn stops traversal immediately.
func WalkExpr(e Expr, fn func(Expr) bool) bool {
	if e == nil {
		return true
	}
	stack := []Expr{e}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == nil {
			continue
		}
		if !fn(cur) {
			return false
		}
		switch ex := cur.(type) {
		case *Unary:
			stack = append(stack, ex.Expr)
		case *IsNull:
			stack = append(stack, ex.Expr)
		case *Binary:
			stack = append(stack, ex.Right, ex.Left)
		case *Call:
			for _, a := range slices.Backward(ex.Args) {
				stack = append(stack, a.Value)
			}
		case *FString:
			for _, p := range slices.Backward(ex.Parts) {
				stack = append(stack, p.Expr)
			}
		case *Array:
			for _, it := range slices.Backward(ex.Items) {
				stack = append(stack, it)
			}
		case *Tuple:
			for _, f := range slices.Backward(ex.Fields) {
				stack = append(stack, f.Value)
			}
		case *Range:
			stack = append(stack, ex.End, ex.Start)
		case *Case:
			for _, br := range slices.Backward(ex.Branches) {
				stack = append(stack, br.Value, br.Condition)
			}
		}
	}
	return true
}

// ExprType returns the resolved IR type of e.
func ExprType(e Expr) Type {
	switch ex := e.(type) {
	case *ColumnRef:
		return ex.Type
	case *ExcludedRef:
		return ex.Type
	case *Literal:
		return ex.Type
	case *BlobLit:
		return ex.Type
	case *Param:
		return ex.Type
	case *Unary:
		return ex.Type
	case *Binary:
		return ex.Type
	case *IsNull:
		return TypeBool
	case *Call:
		return ex.Type
	case *Range:
		if ex.Type != TypeUnknown {
			return ex.Type
		}
		return TypeRange
	case *RowRef:
		if ex.Type != TypeUnknown {
			return ex.Type
		}
		return TypeTuple
	case *FString:
		if ex.Type != TypeUnknown {
			return ex.Type
		}
		return TypeText
	case *EnumRef:
		return ex.Type
	case *Case:
		return ex.Type
	case *Array:
		return ex.Type
	case *Tuple:
		return ex.Type
	default:
		return TypeUnknown
	}
}

// ExprEnumID returns the resolved enum identity of e, or 0 if not an enum value.
func ExprEnumID(e Expr) int {
	_, id := exprTypeAndEnumIDDepth(e, 0)
	return id
}

func exprTypeAndEnumIDDepth(e Expr, depth int) (Type, int) {
	if e == nil || depth > maxFormatDepth {
		return TypeUnknown, 0
	}
	switch ex := e.(type) {
	case *ColumnRef:
		return ex.Type, ex.EnumID
	case *ExcludedRef:
		return ex.Type, ex.EnumID
	case *EnumRef:
		return ex.Type, ex.EnumID
	case *Param:
		return ex.Type, ex.EnumID
	case *Binary:
		if ex.Op == token.TokenCoalesce {
			lt, le := exprTypeAndEnumIDDepth(ex.Left, depth+1)
			if lt != TypeNull && lt != TypeUnknown {
				return lt, le
			}
			return exprTypeAndEnumIDDepth(ex.Right, depth+1)
		}
		return ex.Type, 0
	case *Call:
		switch ex.Func {
		case "std.min", "std.max", "std.first", "std.last", "std.lag", "std.lead":
			if len(ex.Args) == 1 {
				return exprTypeAndEnumIDDepth(ex.Args[0].Value, depth+1)
			}
		}
		return ex.Type, 0
	case *Case:
		for _, br := range ex.Branches {
			vt, ve := exprTypeAndEnumIDDepth(br.Value, depth+1)
			if vt != TypeNull && vt != TypeUnknown {
				return vt, ve
			}
		}
		return ex.Type, 0
	default:
		return ExprType(e), 0
	}
}

var stdBinaryOps = map[string]token.Type{
	"std.add":          token.TokenPlus,
	"std.sub":          token.TokenMinus,
	"std.mul":          token.TokenStar,
	"std.div_i":        token.TokenIntDiv,
	"std.div_f":        token.TokenSlash,
	"std.mod":          token.TokenPercent,
	"std.eq":           token.TokenEq,
	"std.ne":           token.TokenNeq,
	"std.gt":           token.TokenGt,
	"std.lt":           token.TokenLt,
	"std.gte":          token.TokenGte,
	"std.lte":          token.TokenLte,
	"std.and":          token.TokenAnd,
	"std.or":           token.TokenOr,
	"std.regex_search": token.TokenRegex,
}

// StdBinaryOp maps std binary function names (e.g. "std.eq") to their operator token.
func StdBinaryOp(fn string) (token.Type, bool) {
	op, ok := stdBinaryOps[fn]
	return op, ok
}

// -------------------------------------------------------------------------
// Statements
// -------------------------------------------------------------------------

// Statement is a resolved top-level statement. It is the sema ↔ exec seam: the
// front-end lowers every statement the engine can execute into one of these.
type Statement interface {
	statementNode()
	ReturnsRows() bool
}

// PipelineStmt is a resolved query pipeline.
type PipelineStmt struct{ Pipeline *Pipeline }

func (*PipelineStmt) statementNode()    {}
func (*PipelineStmt) ReturnsRows() bool { return true }

// TypeField is a resolved field of a composite type declaration. TypeName is
// the declared type name as written (e.g. "text", "Address"); the backend maps
// it to a concrete storage type.
type TypeField struct {
	Name     string
	Type     Type
	TypeName string
}

// CreateTypeStmt is a resolved composite type declaration.
type CreateTypeStmt struct {
	Name   string
	Fields []TypeField
}

func (*CreateTypeStmt) statementNode()    {}
func (*CreateTypeStmt) ReturnsRows() bool { return false }

// EnumMember is a resolved enum member: a name and its explicit value.
type EnumMember struct {
	Name  string
	Value int64
}

// EnumType is a declared enum type as seen by the front-end: an opaque identity
// and its ordered members. The schema provider supplies it; the front-end never
// learns the storage encoding behind ID.
type EnumType struct {
	ID      int
	Members []EnumMember
}

// CreateEnumStmt is a resolved enum declaration.
type CreateEnumStmt struct {
	Name    string
	Members []EnumMember
}

func (*CreateEnumStmt) statementNode()    {}
func (*CreateEnumStmt) ReturnsRows() bool { return false }

// ColumnDef is a resolved column definition. TypeName is the declared type name
// as written (e.g. "int", "UserRole"); the backend maps it to a concrete
// storage type.
type ColumnDef struct {
	Name          string
	Type          Type
	TypeName      string
	PrimaryKey    bool
	NotNull       bool
	Unique        bool
	AutoIncrement bool
	// Default is the resolved `default <expr>` value, or nil when the column
	// has none.
	Default Expr
	// References is the `references <table>(<col>)` constraint, or nil.
	References *ForeignKey
	// CheckText is the source text of the `check <expr>` predicate, or empty
	// when the column has none. The backend stores it verbatim and re-parses it
	// at write time.
	CheckText string
}

// ForeignKey is a resolved column-level foreign-key constraint. OnDelete is the
// lowercased action ("", "cascade", "restrict", "set null", or "no action").
type ForeignKey struct {
	Table          string
	TableSegments  []string
	Column         string
	ColumnSegments []string
	OnDelete       string
}

// CreateTableStmt is a resolved table declaration.
type CreateTableStmt struct {
	Name               string
	NameSegments       []string
	Columns            []ColumnDef
	PrimaryKeySegments [][]string
	IfNotExists        bool
}

func (*CreateTableStmt) statementNode()    {}
func (*CreateTableStmt) ReturnsRows() bool { return false }

// CSVSource is the external CSV input of an ImportTableStmt. The front-end
// records the source; the backend reads and parses it, infers the schema, and
// loads the rows at execution time.
type CSVSource struct {
	// FromFile is true for `from_csv "<path>"` (Text is a file path); false for
	// `from_text format:csv "<data>"` (Text is the inline CSV document).
	FromFile bool
	// Text is the file path (FromFile) or the CSV document.
	Text string
	// Separator is the resolved field delimiter; it defaults to ','.
	Separator rune
	// NoHeader parses the first row as data, naming the columns col_1, col_2, ….
	NoHeader bool
}

// ImportTableStmt is a resolved `create table … from_csv/from_text` statement:
// the table's schema is inferred from the CSV source and the source's rows are
// loaded. The front-end performs no I/O and no inference; the backend reads the
// source, infers the schema, and loads the rows at execution time.
type ImportTableStmt struct {
	Name        string
	Source      CSVSource
	IfNotExists bool
}

func (*ImportTableStmt) statementNode()    {}
func (*ImportTableStmt) ReturnsRows() bool { return false }

// CreateViewStmt is a resolved view declaration.
type CreateViewStmt struct {
	Name           string
	Pipeline       *Pipeline
	CanonicalQuery string
	OrReplace      bool
	IfNotExists    bool
}

func (*CreateViewStmt) statementNode()    {}
func (*CreateViewStmt) ReturnsRows() bool { return false }

// DropViewStmt is a resolved `drop view [if exists] <name>` statement.
type DropViewStmt struct {
	Name     string
	IfExists bool
}

func (*DropViewStmt) statementNode()    {}
func (*DropViewStmt) ReturnsRows() bool { return false }

// RenameAction is a resolved `alter table … rename` action: a table rename
// (Column == "") or a column rename.
type RenameAction struct {
	Column         string
	ColumnSegments []string
	To             string
	ToSegments     []string
}

// RestartAction is a resolved `alter table … restart <col> = <n>` action.
type RestartAction struct {
	Column         string
	ColumnSegments []string
	Value          int64
}

// AlterTableStmt is a resolved schema change.
type AlterTableStmt struct {
	Table         string
	TableSegments []string
	Add           *ColumnDef
	// Drop names a column to drop; empty when the statement adds a column.
	Drop         string
	DropSegments []string
	// Rename, when non-nil, is a table or column rename.
	Rename *RenameAction
	// Restart, when non-nil, resets an autoincrement column's next generated value.
	Restart *RestartAction
}

func (*AlterTableStmt) statementNode()    {}
func (*AlterTableStmt) ReturnsRows() bool { return false }

// IndexKey is a single resolved key item in a B+Tree index: either a column
// path or a scalar expression.
type IndexKey struct {
	Column   string
	Segments []string
	Expr     Expr
	ExprText string
}

// CreateIndexStmt is a resolved index declaration.
type CreateIndexStmt struct {
	Name            string
	Table           string
	TableSegments   []string
	Keys            []IndexKey
	Include         []string
	IncludeSegments [][]string
	Unique          bool
	// IsText marks a full-text index over one or more text columns.
	IsText      bool
	Tokenizer   string
	IfNotExists bool
}

func (*CreateIndexStmt) statementNode()    {}
func (*CreateIndexStmt) ReturnsRows() bool { return false }

// DropStmt is a resolved drop of a named object. Kind is one of "table",
// "index", "type", or "enum".
type DropStmt struct {
	Kind     string
	Name     string
	IfExists bool
}

func (*DropStmt) statementNode()    {}
func (*DropStmt) ReturnsRows() bool { return false }

// InsertStmt is a resolved insert: a table, the canonical column order, and the
// rows to add. Columns are the field names as written (a top-level column or a
// dotted composite path), ordered deterministically at compile time. Rows[i][j]
// is the expression for Columns[j]; a nil entry means the field was omitted for
// that row.
type InsertStmt struct {
	Table          string
	TableSegments  []string
	Columns        []string
	ColumnSegments [][]string
	Rows           [][]Expr
	// Source is the pipeline whose rows are inserted (`from … | insert t`), or
	// nil for a row-literal insert. When set, Columns are the pipeline's output
	// columns and Rows is nil.
	Source   *Pipeline
	Conflict *ConflictClause
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
}

// ConflictClause is a resolved `on conflict …` clause. Targets preserves discrete
// segment paths for single or composite targets, and empty Targets means a bare `on
// conflict`. DoNothing is true for `do nothing`; otherwise the clause is `do
// update` and Assignments holds its body. Filter, when non-nil, is the optional
// guard: the update is applied only when it evaluates true over the existing
// row (with `excluded.<col>` referencing the proposed row).
type ConflictClause struct {
	Targets     [][]string
	DoNothing   bool
	Assignments []Assignment
	Filter      Expr
}

func (*InsertStmt) statementNode()      {}
func (s *InsertStmt) ReturnsRows() bool { return s != nil && len(s.Returning) > 0 }

// UpdateStmt is a resolved pipeline-driven update.
type UpdateStmt struct {
	Pipeline    *Pipeline
	Assignments []Assignment
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
}

func (*UpdateStmt) statementNode()      {}
func (s *UpdateStmt) ReturnsRows() bool { return s != nil && len(s.Returning) > 0 }

// DeleteStmt is a resolved pipeline-driven delete.
type DeleteStmt struct {
	Pipeline *Pipeline
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
}

func (*DeleteStmt) statementNode()      {}
func (s *DeleteStmt) ReturnsRows() bool { return s != nil && len(s.Returning) > 0 }

// VacuumStmt is a resolved `vacuum` statement.
type VacuumStmt struct{}

func (*VacuumStmt) statementNode()    {}
func (*VacuumStmt) ReturnsRows() bool { return false }

// BeginStmt is a resolved `begin [read only]` statement.
type BeginStmt struct {
	ReadOnly bool
}

func (*BeginStmt) statementNode()    {}
func (*BeginStmt) ReturnsRows() bool { return false }

// ReleaseStmt is a resolved `release [savepoint] <name>` statement.
type ReleaseStmt struct {
	Name string
}

func (*ReleaseStmt) statementNode()    {}
func (*ReleaseStmt) ReturnsRows() bool { return false }

// AdminStmt is a resolved administrative or transaction statement. Kind is one
// of "checkpoint", "backup", "commit", "rollback", "savepoint", or
// "rollback_to".
type AdminStmt struct {
	Kind string
	Name string
	// ParamIndex, when non-zero, names the 1-based bound parameter that supplies
	// the statement's argument (the backup destination path).
	ParamIndex int
	ParamName  string
}

func (*AdminStmt) statementNode()    {}
func (*AdminStmt) ReturnsRows() bool { return false }

// LetStmt is a resolved `let` binding: a compile-time name for a scalar
// expression or a relation. It is never executed (lowering records the binding
// in the compilation environment), but it is returned so a caller driving
// lowering statement-by-statement can recognize and skip it.
type LetStmt struct {
	Name string
	// Relation reports whether the binding holds a relation (a pipeline/relation
	// literal) rather than a scalar expression.
	Relation bool
	// Func reports whether the binding holds a user-defined function. Like a
	// scalar or relation binding it is compile-time only and never executed.
	Func bool
}

func (*LetStmt) statementNode()    {}
func (*LetStmt) ReturnsRows() bool { return false }
