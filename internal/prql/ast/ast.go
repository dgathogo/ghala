package ast

import "github.com/dgathogo/zenithdb/internal/prql/token"

// Node is the root interface for all AST nodes.
type Node interface {
	Pos() token.Pos
}

// Expr represents any PRQL expression.
type Expr interface {
	Node
	exprNode()
}

// Statement represents any PRQL statement (Pipeline, DDL, DML, Transaction).
type Statement interface {
	Node
	statementNode()
}

// Transform represents an individual pipeline transform step.
type Transform interface {
	Node
	transformNode()
}

// -------------------------------------------------------------------------
// Expression Nodes
// -------------------------------------------------------------------------

// IdentExpr represents an identifier or column reference.
type IdentExpr struct {
	Name     string
	Position token.Pos
}

func (e *IdentExpr) Pos() token.Pos { return e.Position }
func (e *IdentExpr) exprNode()      {}

// LiteralExpr represents a literal constant (string, number, date, bool, null).
// ParsedValue is reserved for the parser to cache the decoded value (e.g. the
// int64 behind a numeric literal) so later stages need not re-parse the text.
type LiteralExpr struct {
	Type        token.Type
	Value       string
	Position    token.Pos
	ParsedValue any
}

func (e *LiteralExpr) Pos() token.Pos { return e.Position }
func (e *LiteralExpr) exprNode()      {}

// FStringPart is one segment of an f-string: either literal text (Expr == nil)
// or an interpolated expression.
type FStringPart struct {
	Text string
	Expr Expr
}

// FStringExpr represents an f-string literal (`f"{first} {last}"`).
// Interpolations are plain identifiers, matching PRQL.
type FStringExpr struct {
	Parts    []FStringPart
	Position token.Pos
}

func (e *FStringExpr) Pos() token.Pos { return e.Position }
func (e *FStringExpr) exprNode()      {}

// ArrayExpr represents an array literal `[a, b, c]`.
type ArrayExpr struct {
	Items    []Expr
	Position token.Pos
}

func (e *ArrayExpr) Pos() token.Pos { return e.Position }
func (e *ArrayExpr) exprNode()      {}

// TupleField is a named or positional field of a tuple literal.
type TupleField struct {
	Name  string // "" for a positional field
	Value Expr
}

// TupleExpr represents a tuple literal `{a = 1, b}`.
type TupleExpr struct {
	Fields   []TupleField
	Position token.Pos
}

func (e *TupleExpr) Pos() token.Pos { return e.Position }
func (e *TupleExpr) exprNode()      {}

// RangeExpr represents a range literal `start..end`, `start..`, or `..end`.
// Start or End is nil for an open bound.
type RangeExpr struct {
	Start    Expr
	End      Expr
	Position token.Pos
}

func (e *RangeExpr) Pos() token.Pos { return e.Position }
func (e *RangeExpr) exprNode()      {}

// ParamExpr represents a parameter (`$1`, `$id`). Name is the parameter id and
// Index is its positional binding, assigned by first appearance.
type ParamExpr struct {
	Name     string
	Index    int
	Position token.Pos
}

func (e *ParamExpr) Pos() token.Pos { return e.Position }
func (e *ParamExpr) exprNode()      {}

// UnaryExpr represents a unary operation (e.g. -x, not active, !active).
type UnaryExpr struct {
	Op       token.Type
	Expr     Expr
	Position token.Pos
}

func (e *UnaryExpr) Pos() token.Pos { return e.Position }
func (e *UnaryExpr) exprNode()      {}

// BinaryExpr represents a binary operation (e.g. a == b, x + y, p and q).
type BinaryExpr struct {
	Left     Expr
	Op       token.Type
	Right    Expr
	Position token.Pos
}

func (e *BinaryExpr) Pos() token.Pos { return e.Position }
func (e *BinaryExpr) exprNode()      {}

// FieldAccessExpr represents a nested struct field access (e.g. location.zip).
// CachedPath is reserved for the parser to cache the dotted path string so later
// stages need not walk the parent chain again.
type FieldAccessExpr struct {
	Parent     Expr
	Field      string
	Position   token.Pos
	CachedPath string
}

func (e *FieldAccessExpr) Pos() token.Pos { return e.Position }
func (e *FieldAccessExpr) exprNode()      {}

// CallArg is a single argument in a function call. Name is empty for a
// positional argument, or the parameter name for a named argument (`f k:v`).
type CallArg struct {
	Name  string
	Value Expr
}

// CallExpr represents a function invocation using PRQL's whitespace
// application syntax (e.g. `sum salary`, `count this`, `math.round 2 x`).
type CallExpr struct {
	Func     string
	Args     []CallArg
	Position token.Pos
}

func (e *CallExpr) Pos() token.Pos { return e.Position }
func (e *CallExpr) exprNode()      {}

// -------------------------------------------------------------------------
// Pipeline Transform Nodes
// -------------------------------------------------------------------------

// PipelineStmt represents a full PRQL pipelined query. Exactly one of Source,
// Relation, or Subquery is set: Source names a table (optionally aliased),
// Relation holds the rows of an inline relation literal (`from [{a=1}, {a=2}]`),
// and Subquery is a nested pipeline (`from (…)`).
type PipelineStmt struct {
	Source     string        // Starting table name (from <source>)
	Alias      string        // Optional source alias (`from e = employees`); "" if none
	Relation   []Expr        // Relation-literal rows (tuple literals); nil for a table source
	Subquery   *PipelineStmt // Nested pipeline source; nil unless `from (…)`
	Transforms []Transform   // Sequence of pipeline transforms
	Position   token.Pos
}

func (s *PipelineStmt) Pos() token.Pos { return s.Position }
func (s *PipelineStmt) statementNode() {}

// FilterTransform represents a `filter <predicate>` step.
type FilterTransform struct {
	Predicate Expr
	Position  token.Pos
}

func (t *FilterTransform) Pos() token.Pos { return t.Position }
func (t *FilterTransform) transformNode() {}

// SelectTransform represents `select { … }` / `select name = expr` (inclusion)
// or `select !{ … }` (exclusion).
type SelectTransform struct {
	Fields   []Assignment // inclusion fields; Name is the alias ("" to infer)
	Exclude  bool         // true for `select !{ … }`
	Excluded []string     // excluded column paths (dotted, may end in ".*")
	Position token.Pos
}

func (t *SelectTransform) Pos() token.Pos { return t.Position }
func (t *SelectTransform) transformNode() {}

// Assignment represents a named expression in `derive { x = expr }`.
type Assignment struct {
	Name  string
	Value Expr
}

// DeriveTransform represents a `derive { name = expr }` step.
type DeriveTransform struct {
	Assignments []Assignment
	Position    token.Pos
}

func (t *DeriveTransform) Pos() token.Pos { return t.Position }
func (t *DeriveTransform) transformNode() {}

// SortField represents an ordering key and direction.
type SortField struct {
	Expr Expr
	Desc bool
}

// SortTransform represents a `sort { field, -field }` step.
type SortTransform struct {
	Fields   []SortField
	Position token.Pos
}

func (t *SortTransform) Pos() token.Pos { return t.Position }
func (t *SortTransform) transformNode() {}

// TakeTransform represents a `take <n>` step (limit/offset).
type TakeTransform struct {
	Limit    int64
	Offset   int64
	Position token.Pos
}

func (t *TakeTransform) Pos() token.Pos { return t.Position }
func (t *TakeTransform) transformNode() {}

// JoinTransform represents `join side:left rel (condition)`.
type JoinTransform struct {
	Table    string // relation name
	Alias    string // optional alias (`p=positions`); "" if none
	On       Expr   // condition; a literal `true` for a cross join
	Side     string // "inner", "left", "right", "full"
	Position token.Pos
}

func (t *JoinTransform) Pos() token.Pos { return t.Position }
func (t *JoinTransform) transformNode() {}

// -------------------------------------------------------------------------
// Extended DDL Nodes
// -------------------------------------------------------------------------

// CreateEnumStmt represents `create enum Name [ 'val1', 'val2' ]`.
type CreateEnumStmt struct {
	Name     string
	Values   []string
	Position token.Pos
}

func (s *CreateEnumStmt) Pos() token.Pos { return s.Position }
func (s *CreateEnumStmt) statementNode() {}

// TypeField represents a typed attribute in a custom type.
type TypeField struct {
	Name    string
	Type    string
	NotNull bool
}

// CreateTypeStmt represents `create type Name [ field: type, ... ]`.
type CreateTypeStmt struct {
	Name     string
	Fields   []TypeField
	Position token.Pos
}

func (s *CreateTypeStmt) Pos() token.Pos { return s.Position }
func (s *CreateTypeStmt) statementNode() {}

// ColumnDef represents a column definition in a table.
type ColumnDef struct {
	Name       string
	Type       string
	PrimaryKey bool
	NotNull    bool
	Unique     bool
}

// CreateTableStmt represents `create table Name [ col: type ..., ... ]`.
type CreateTableStmt struct {
	Name     string
	Columns  []ColumnDef
	Position token.Pos
}

func (s *CreateTableStmt) Pos() token.Pos { return s.Position }
func (s *CreateTableStmt) statementNode() {}

// CreateIndexStmt represents `create index Name on Table [ col1, col2 ]`.
type CreateIndexStmt struct {
	Name     string
	Table    string
	Columns  []string
	Unique   bool
	Position token.Pos
}

func (s *CreateIndexStmt) Pos() token.Pos { return s.Position }
func (s *CreateIndexStmt) statementNode() {}

// DropTableStmt represents `drop table Name`.
type DropTableStmt struct {
	Name     string
	Position token.Pos
}

func (s *DropTableStmt) Pos() token.Pos { return s.Position }
func (s *DropTableStmt) statementNode() {}

// DropIndexStmt represents `drop index Name`.
type DropIndexStmt struct {
	Name     string
	Position token.Pos
}

func (s *DropIndexStmt) Pos() token.Pos { return s.Position }
func (s *DropIndexStmt) statementNode() {}

// DropTypeStmt represents `drop type Name`.
type DropTypeStmt struct {
	Name     string
	Position token.Pos
}

func (s *DropTypeStmt) Pos() token.Pos { return s.Position }
func (s *DropTypeStmt) statementNode() {}

// DropEnumStmt represents `drop enum Name`.
type DropEnumStmt struct {
	Name     string
	Position token.Pos
}

func (s *DropEnumStmt) Pos() token.Pos { return s.Position }
func (s *DropEnumStmt) statementNode() {}

// -------------------------------------------------------------------------
// Extended DML Nodes
// -------------------------------------------------------------------------

// RowValue maps column names to expressions for an inserted row.
type RowValue struct {
	Fields map[string]Expr
}

// InsertStmt represents `insert Table [ { col: val, ... } ]`.
type InsertStmt struct {
	Table    string
	Rows     []RowValue
	Position token.Pos
}

func (s *InsertStmt) Pos() token.Pos { return s.Position }
func (s *InsertStmt) statementNode() {}

// UpdateStmt represents a pipeline-driven update:
// `from Table | filter <expr> | update { col: val }`
type UpdateStmt struct {
	Source      PipelineStmt
	Assignments []Assignment
	Position    token.Pos
}

func (s *UpdateStmt) Pos() token.Pos { return s.Position }
func (s *UpdateStmt) statementNode() {}

// DeleteStmt represents a pipeline-driven delete:
// `from Table | filter <expr> | delete`
type DeleteStmt struct {
	Source   PipelineStmt
	Position token.Pos
}

func (s *DeleteStmt) Pos() token.Pos { return s.Position }
func (s *DeleteStmt) statementNode() {}

// -------------------------------------------------------------------------
// Administrative & Transaction Statements
// -------------------------------------------------------------------------

// CheckpointStmt represents `checkpoint`.
type CheckpointStmt struct {
	Position token.Pos
}

func (s *CheckpointStmt) Pos() token.Pos { return s.Position }
func (s *CheckpointStmt) statementNode() {}

// FlushStmt represents `flush indexes` or `flush`.
type FlushStmt struct {
	Target   string // "indexes" or ""
	Position token.Pos
}

func (s *FlushStmt) Pos() token.Pos { return s.Position }
func (s *FlushStmt) statementNode() {}

// BeginStmt represents `begin`.
type BeginStmt struct {
	Position token.Pos
}

func (s *BeginStmt) Pos() token.Pos { return s.Position }
func (s *BeginStmt) statementNode() {}

// CommitStmt represents `commit`.
type CommitStmt struct {
	Position token.Pos
}

func (s *CommitStmt) Pos() token.Pos { return s.Position }
func (s *CommitStmt) statementNode() {}

// RollbackStmt represents `rollback`.
type RollbackStmt struct {
	Position token.Pos
}

func (s *RollbackStmt) Pos() token.Pos { return s.Position }
func (s *RollbackStmt) statementNode() {}
