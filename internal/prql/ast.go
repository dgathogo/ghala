package prql

// Node is the root interface for all AST nodes.
type Node interface {
	Pos() Pos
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
	Position Pos
}

func (e *IdentExpr) Pos() Pos  { return e.Position }
func (e *IdentExpr) exprNode() {}

// LiteralExpr represents a literal constant (string, number, date, bool, null, blob).
type LiteralExpr struct {
	Type        TokenType
	Value       string
	Position    Pos
	ParsedValue any
}

func (e *LiteralExpr) Pos() Pos  { return e.Position }
func (e *LiteralExpr) exprNode() {}

// ParamExpr represents a positional parameter ($1, $2).
type ParamExpr struct {
	Index    int
	Position Pos
}

func (e *ParamExpr) Pos() Pos  { return e.Position }
func (e *ParamExpr) exprNode() {}

// UnaryExpr represents a unary operation (e.g. -x, not active, !active).
type UnaryExpr struct {
	Op       TokenType
	Expr     Expr
	Position Pos
}

func (e *UnaryExpr) Pos() Pos  { return e.Position }
func (e *UnaryExpr) exprNode() {}

// BinaryExpr represents a binary operation (e.g. a == b, x + y, p and q).
type BinaryExpr struct {
	Left     Expr
	Op       TokenType
	Right    Expr
	Position Pos
}

func (e *BinaryExpr) Pos() Pos  { return e.Position }
func (e *BinaryExpr) exprNode() {}

// FieldAccessExpr represents a nested struct field access (e.g. location.zip).
type FieldAccessExpr struct {
	Parent     Expr
	Field      string
	Position   Pos
	CachedPath string
}

func (e *FieldAccessExpr) Pos() Pos  { return e.Position }
func (e *FieldAccessExpr) exprNode() {}

// IsNullExpr represents `expr is null` or `expr is not null`.
type IsNullExpr struct {
	Expr     Expr
	Not      bool
	Position Pos
}

func (e *IsNullExpr) Pos() Pos  { return e.Position }
func (e *IsNullExpr) exprNode() {}

// CallExpr represents a function invocation (e.g. count(), sum(price)).
type CallExpr struct {
	Func     string
	Args     []Expr
	Position Pos
}

func (e *CallExpr) Pos() Pos  { return e.Position }
func (e *CallExpr) exprNode() {}

// -------------------------------------------------------------------------
// Pipeline Transform Nodes
// -------------------------------------------------------------------------

// PipelineStmt represents a full PRQL pipelined query.
type PipelineStmt struct {
	Source     string      // Starting table name (from <source>)
	Transforms []Transform // Sequence of pipeline transforms
	Position   Pos
}

func (s *PipelineStmt) Pos() Pos       { return s.Position }
func (s *PipelineStmt) statementNode() {}

// FilterTransform represents a `filter <predicate>` step.
type FilterTransform struct {
	Predicate Expr
	Position  Pos
}

func (t *FilterTransform) Pos() Pos       { return t.Position }
func (t *FilterTransform) transformNode() {}

// SelectTransform represents a `select { col1, col2 }` step.
type SelectTransform struct {
	Fields   []Expr
	Position Pos
}

func (t *SelectTransform) Pos() Pos       { return t.Position }
func (t *SelectTransform) transformNode() {}

// Assignment represents a named expression in `derive { x = expr }`.
type Assignment struct {
	Name  string
	Value Expr
}

// DeriveTransform represents a `derive { name = expr }` step.
type DeriveTransform struct {
	Assignments []Assignment
	Position    Pos
}

func (t *DeriveTransform) Pos() Pos       { return t.Position }
func (t *DeriveTransform) transformNode() {}

// SortField represents an ordering key and direction.
type SortField struct {
	Expr Expr
	Desc bool
}

// SortTransform represents a `sort { field, -field }` step.
type SortTransform struct {
	Fields   []SortField
	Position Pos
}

func (t *SortTransform) Pos() Pos       { return t.Position }
func (t *SortTransform) transformNode() {}

// TakeTransform represents a `take <n>` step (limit/offset).
type TakeTransform struct {
	Limit    int64
	Offset   int64
	Position Pos
}

func (t *TakeTransform) Pos() Pos       { return t.Position }
func (t *TakeTransform) transformNode() {}

// JoinTransform represents a `join <table> [on: ..., side: left|inner]` step.
type JoinTransform struct {
	Table    string
	On       Expr
	Side     string // "inner", "left", etc.
	Position Pos
}

func (t *JoinTransform) Pos() Pos       { return t.Position }
func (t *JoinTransform) transformNode() {}

// -------------------------------------------------------------------------
// Extended DDL Nodes
// -------------------------------------------------------------------------

// CreateEnumStmt represents `create enum Name [ 'val1', 'val2' ]`.
type CreateEnumStmt struct {
	Name     string
	Values   []string
	Position Pos
}

func (s *CreateEnumStmt) Pos() Pos       { return s.Position }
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
	Position Pos
}

func (s *CreateTypeStmt) Pos() Pos       { return s.Position }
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
	Position Pos
}

func (s *CreateTableStmt) Pos() Pos       { return s.Position }
func (s *CreateTableStmt) statementNode() {}

// CreateIndexStmt represents `create index Name on Table [ col1, col2 ]`.
type CreateIndexStmt struct {
	Name     string
	Table    string
	Columns  []string
	Unique   bool
	Position Pos
}

func (s *CreateIndexStmt) Pos() Pos       { return s.Position }
func (s *CreateIndexStmt) statementNode() {}

// DropTableStmt represents `drop table Name`.
type DropTableStmt struct {
	Name     string
	Position Pos
}

func (s *DropTableStmt) Pos() Pos       { return s.Position }
func (s *DropTableStmt) statementNode() {}

// DropIndexStmt represents `drop index Name`.
type DropIndexStmt struct {
	Name     string
	Position Pos
}

func (s *DropIndexStmt) Pos() Pos       { return s.Position }
func (s *DropIndexStmt) statementNode() {}

// DropTypeStmt represents `drop type Name`.
type DropTypeStmt struct {
	Name     string
	Position Pos
}

func (s *DropTypeStmt) Pos() Pos       { return s.Position }
func (s *DropTypeStmt) statementNode() {}

// DropEnumStmt represents `drop enum Name`.
type DropEnumStmt struct {
	Name     string
	Position Pos
}

func (s *DropEnumStmt) Pos() Pos       { return s.Position }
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
	Position Pos
}

func (s *InsertStmt) Pos() Pos       { return s.Position }
func (s *InsertStmt) statementNode() {}

// UpdateStmt represents a pipeline-driven update:
// `from Table | filter <expr> | update { col: val }`
type UpdateStmt struct {
	Source      PipelineStmt
	Assignments []Assignment
	Position    Pos
}

func (s *UpdateStmt) Pos() Pos       { return s.Position }
func (s *UpdateStmt) statementNode() {}

// DeleteStmt represents a pipeline-driven delete:
// `from Table | filter <expr> | delete`
type DeleteStmt struct {
	Source   PipelineStmt
	Position Pos
}

func (s *DeleteStmt) Pos() Pos       { return s.Position }
func (s *DeleteStmt) statementNode() {}

// -------------------------------------------------------------------------
// Administrative & Transaction Statements
// -------------------------------------------------------------------------

// CheckpointStmt represents `checkpoint`.
type CheckpointStmt struct {
	Position Pos
}

func (s *CheckpointStmt) Pos() Pos       { return s.Position }
func (s *CheckpointStmt) statementNode() {}

// FlushStmt represents `flush indexes` or `flush`.
type FlushStmt struct {
	Target   string // "indexes" or ""
	Position Pos
}

func (s *FlushStmt) Pos() Pos       { return s.Position }
func (s *FlushStmt) statementNode() {}

// BeginStmt represents `begin`.
type BeginStmt struct {
	Position Pos
}

func (s *BeginStmt) Pos() Pos       { return s.Position }
func (s *BeginStmt) statementNode() {}

// CommitStmt represents `commit`.
type CommitStmt struct {
	Position Pos
}

func (s *CommitStmt) Pos() Pos       { return s.Position }
func (s *CommitStmt) statementNode() {}

// RollbackStmt represents `rollback`.
type RollbackStmt struct {
	Position Pos
}

func (s *RollbackStmt) Pos() Pos       { return s.Position }
func (s *RollbackStmt) statementNode() {}
