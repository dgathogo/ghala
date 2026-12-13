package ast

import (
	"slices"
	"strings"

	"ghala.dev/internal/prql/token"
)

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
	ReturnsRows() bool
	statementNode()
}

// Ident records an identifier segment together with backtick-quoting provenance.
type Ident struct {
	Name   string
	Quoted bool
}

// -------------------------------------------------------------------------
// Expression Nodes
// -------------------------------------------------------------------------

// IdentExpr represents an identifier or column reference.
type IdentExpr struct {
	Name     string
	Quoted   bool
	Position token.Pos
}

func (e *IdentExpr) Pos() token.Pos { return e.Position }
func (e *IdentExpr) exprNode()      {}

// LiteralExpr represents a literal constant (string, number, date, bool, null).
// Value holds the literal's source text; later stages decode it.
type LiteralExpr struct {
	Type     token.Type
	Position token.Pos
	Value    string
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
	Name       string // "" for a positional field
	NameQuoted bool
	Segments   []Ident
	Value      Expr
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
	Expr     Expr
	Op       token.Type
	Position token.Pos
}

func (e *UnaryExpr) Pos() token.Pos { return e.Position }
func (e *UnaryExpr) exprNode()      {}

// BinaryExpr represents a binary operation (e.g. a == b, x + y, p and q).
type BinaryExpr struct {
	Left     Expr
	Right    Expr
	Op       token.Type
	Position token.Pos
}

func (e *BinaryExpr) Pos() token.Pos { return e.Position }
func (e *BinaryExpr) exprNode()      {}

// FieldAccessExpr represents a nested struct field access (e.g. location.zip).
type FieldAccessExpr struct {
	Parent   Expr
	Field    string
	Quoted   bool
	Position token.Pos
}

func (e *FieldAccessExpr) Pos() token.Pos { return e.Position }
func (e *FieldAccessExpr) exprNode()      {}

// DottedName returns the dotted path of a field-access expression, e.g.
// "db.schema.table".
func (e *FieldAccessExpr) DottedName() string {
	var parts []string
	var cur Expr = e
	for cur != nil {
		switch x := cur.(type) {
		case *FieldAccessExpr:
			parts = append(parts, x.Field)
			cur = x.Parent
		case *IdentExpr:
			parts = append(parts, x.Name)
			cur = nil
		default:
			cur = nil
		}
	}
	var b strings.Builder
	for i, part := range slices.Backward(parts) {
		if i != len(parts)-1 {
			b.WriteByte('.')
		}
		b.WriteString(part)
	}
	return b.String()
}

// CallArg is a single argument in a function call. Name is empty for a
// positional argument, or the parameter name for a named argument (`f k:v`).
// Alias is the name bound to a positional argument (`f x = expr`), as in
// `from e = employees` or `derive x = 5`; it is empty when there is none.
type CallArg struct {
	Name          string
	NameQuoted    bool
	Alias         string
	AliasQuoted   bool
	AliasSegments []Ident
	Value         Expr
}

// CallExpr represents a function invocation using PRQL's whitespace
// application syntax (e.g. `sum salary`, `count this`, `math.round 2 x`).
type CallExpr struct {
	Func         string
	FuncSegments []Ident
	Args         []CallArg
	Position     token.Pos
}

func (e *CallExpr) Pos() token.Pos { return e.Position }
func (e *CallExpr) exprNode()      {}

// CaseBranch is one arm of a `case` expression: a condition and the value
// returned when it is the first to hold.
type CaseBranch struct {
	Condition Expr
	Value     Expr
}

// CaseExpr represents a `case [ cond => value, ... ]` expression. The first
// branch whose condition is true wins; with no match the result is null.
type CaseExpr struct {
	Branches []CaseBranch
	Position token.Pos
}

func (e *CaseExpr) Pos() token.Pos { return e.Position }
func (e *CaseExpr) exprNode()      {}

// FuncParam is one parameter of a function definition. Default is nil when the
// parameter has no default value.
type FuncParam struct {
	Name       string
	Quoted     bool
	Annotation *TypeAnnotation
	Default    Expr
}

// FuncExpr represents a function literal, either the arrow form (`x y -> body`)
// or the explicit `func x y -> body` form.
type FuncExpr struct {
	Params   []FuncParam
	Body     Expr
	Position token.Pos
}

func (e *FuncExpr) Pos() token.Pos { return e.Position }
func (e *FuncExpr) exprNode()      {}

// -------------------------------------------------------------------------
// Type expressions
// -------------------------------------------------------------------------

// TypeExpr is a type expression: a name, an array, a tuple, or a function type.
// It is the syntax of a type, distinct from ir.Type, which is its resolved form.
type TypeExpr interface {
	Node
	typeExprNode()
	// String renders the type expression back to PRQL syntax.
	String() string
}

// NamedType is a type named by an identifier (`int`, `text`, `Address`).
type NamedType struct {
	Name     string
	Quoted   bool
	Position token.Pos
}

func (e *NamedType) Pos() token.Pos { return e.Position }
func (e *NamedType) typeExprNode()  {}
func (e *NamedType) String() string { return e.Name }

// ArrayType is an array type `[T]`.
type ArrayType struct {
	Elem     TypeExpr
	Position token.Pos
}

func (e *ArrayType) Pos() token.Pos { return e.Position }
func (e *ArrayType) typeExprNode()  {}
func (e *ArrayType) String() string { return "[" + e.Elem.String() + "]" }

// TypeField is a named or positional field of a tuple type or a composite type
// declaration.
type TypeField struct {
	Name   string // "" for a positional field
	Quoted bool
	Type   TypeExpr
}

// TupleType is a tuple type `{a = int, b = text}`.
type TupleType struct {
	Fields   []TypeField
	Position token.Pos
}

func (e *TupleType) Pos() token.Pos { return e.Position }
func (e *TupleType) typeExprNode()  {}

func (e *TupleType) String() string {
	var b strings.Builder
	b.WriteByte('{')
	for i, f := range e.Fields {
		if i > 0 {
			b.WriteString(", ")
		}
		if f.Name != "" {
			b.WriteString(f.Name)
			b.WriteString(" = ")
		}
		b.WriteString(f.Type.String())
	}
	b.WriteByte('}')
	return b.String()
}

// FuncType is a function type `func T -> U`.
type FuncType struct {
	Param    TypeExpr
	Ret      TypeExpr
	Position token.Pos
}

func (e *FuncType) Pos() token.Pos { return e.Position }
func (e *FuncType) typeExprNode()  {}
func (e *FuncType) String() string { return "func " + e.Param.String() + " -> " + e.Ret.String() }

// TypeAnnotation is a `<type>` annotation attached to a binding or a function
// parameter.
type TypeAnnotation struct {
	Type     TypeExpr
	Position token.Pos
}

func (a *TypeAnnotation) Pos() token.Pos { return a.Position }

// -------------------------------------------------------------------------
// Pipeline
// -------------------------------------------------------------------------

// PipelineStmt represents a full PRQL pipeline: a sequence of expressions
// separated by pipes or newlines. Each element is normally a *CallExpr — the
// first is `from`, which establishes the source relation, and the rest are
// transforms.
type PipelineStmt struct {
	Calls    []Expr
	Position token.Pos
	// Explain marks an `explain <pipeline>` statement: the engine returns the
	// plan text instead of executing the pipeline.
	Explain bool
	// Analyze marks an `explain analyze <pipeline>` statement: the engine runs
	// the pipeline and returns the plan text annotated with per-operator actual
	// rows and wall time. It is only meaningful when Explain is also set.
	Analyze bool
}

func (s *PipelineStmt) Pos() token.Pos    { return s.Position }
func (s *PipelineStmt) ReturnsRows() bool { return true }
func (s *PipelineStmt) statementNode()    {}

// HasTransforms reports whether a pipeline has any steps after the leading
// `from`.
func (s *PipelineStmt) HasTransforms() bool {
	return len(s.Calls) > 1
}

// Assignment represents a named expression in a `derive`/`select`/`update`/`returning`.
type Assignment struct {
	Name       string
	NameQuoted bool
	Segments   []Ident
	Value      Expr
}

// -------------------------------------------------------------------------
// Declarations
// -------------------------------------------------------------------------

// LetStmt represents a `let` variable declaration: `let name = expr`, optionally
// annotated (`let name <t> = expr`). The value may itself be a FuncExpr.
type LetStmt struct {
	Name       string
	Quoted     bool
	Annotation *TypeAnnotation
	Value      Expr
	Position   token.Pos
}

func (s *LetStmt) Pos() token.Pos    { return s.Position }
func (s *LetStmt) ReturnsRows() bool { return false }
func (s *LetStmt) statementNode()    {}

// FuncStmt represents a named function declaration `func name params -> body`.
type FuncStmt struct {
	Name     string
	Quoted   bool
	Params   []FuncParam
	Body     Expr
	Position token.Pos
}

func (s *FuncStmt) Pos() token.Pos    { return s.Position }
func (s *FuncStmt) ReturnsRows() bool { return false }
func (s *FuncStmt) statementNode()    {}

// -------------------------------------------------------------------------
// Extended DDL Nodes
// -------------------------------------------------------------------------

// EnumMember is one named member of an enum declaration, with its explicit
// integer value.
type EnumMember struct {
	Name   string
	Quoted bool
	Value  int64
}

// CreateEnumStmt represents `create enum Name { member = [-]int, ... }`.
type CreateEnumStmt struct {
	Name     string
	Quoted   bool
	Members  []EnumMember
	Position token.Pos
}

func (s *CreateEnumStmt) Pos() token.Pos    { return s.Position }
func (s *CreateEnumStmt) ReturnsRows() bool { return false }
func (s *CreateEnumStmt) statementNode()    {}

// CreateTypeStmt represents `create type Name = { field = type_expr, ... }`.
type CreateTypeStmt struct {
	Name     string
	Quoted   bool
	Type     TypeExpr
	Position token.Pos
}

func (s *CreateTypeStmt) Pos() token.Pos    { return s.Position }
func (s *CreateTypeStmt) ReturnsRows() bool { return false }
func (s *CreateTypeStmt) statementNode()    {}

// ColumnDef represents a column definition in a table.
type ColumnDef struct {
	Name          string
	Quoted        bool
	Type          TypeExpr
	PrimaryKey    bool
	NotNull       bool
	Unique        bool
	AutoIncrement bool
	// Default is the `default <expr>` value, or nil when the column has none.
	Default Expr
	// References is the `references <table>(<col>)` constraint, or nil.
	References *ForeignKey
	// Check is the parsed `check (<expr>)` predicate, or nil when the column has
	// none. CheckText is its source text, stored verbatim so the predicate can
	// be re-parsed after a restart.
	Check     Expr
	CheckText string
}

// ForeignKey is a column-level `references <table>(<col>) [on delete <action>]`
// constraint. OnDelete is the lowercased action ("", "cascade", "restrict",
// "set null", or "no action"); empty means the default (no action).
type ForeignKey struct {
	Table          string
	TableSegments  []Ident
	Column         string
	ColumnSegments []Ident
	OnDelete       string
}

// RenameAction represents `alter table … rename to <new>` (when Column == "")
// or `alter table … rename [column] <c> to <new>`.
type RenameAction struct {
	// Column is the column to rename, or "" for a table rename.
	Column       string
	ColumnQuoted bool
	// To is the new name.
	To       string
	ToQuoted bool
}

// RestartAction represents `alter table … restart <col> = <n>`, setting the
// next generated autoincrement value to Value.
type RestartAction struct {
	Column       string
	ColumnQuoted bool
	Value        int64
}

// AlterTableStmt represents `alter table Name add col = type [attrs]`,
// `alter table Name drop [column] col`, `alter table Name rename …`, or
// `alter table Name restart col = n`.
type AlterTableStmt struct {
	Table       string
	TableQuoted bool
	Add         *ColumnDef
	// Drop names a column to drop; empty when the statement adds a column.
	Drop       string
	DropQuoted bool
	// Rename, when non-nil, is a `rename to <new>` (table) or
	// `rename [column] <c> to <new>` (column) action.
	Rename *RenameAction
	// Restart, when non-nil, resets an autoincrement column's next generated value.
	Restart  *RestartAction
	Position token.Pos
}

func (s *AlterTableStmt) Pos() token.Pos    { return s.Position }
func (s *AlterTableStmt) ReturnsRows() bool { return false }
func (s *AlterTableStmt) statementNode()    {}

// CreateTableStmt represents `create table [if not exists] Name { col = type …, … }`.
type CreateTableStmt struct {
	Name    string
	Quoted  bool
	Columns []ColumnDef
	// PrimaryKey is a table-level `primary_key { a, b }` constraint, or nil.
	PrimaryKey         []string
	PrimaryKeySegments [][]Ident
	// IfNotExists makes the statement a no-op when the table already exists.
	IfNotExists bool
	Position    token.Pos
}

func (s *CreateTableStmt) Pos() token.Pos    { return s.Position }
func (s *CreateTableStmt) ReturnsRows() bool { return false }
func (s *CreateTableStmt) statementNode()    {}

// ImportTableStmt represents `create table [if not exists] Name from_csv "<path>"`
// or `… from_text format:csv "<data>"`.
type ImportTableStmt struct {
	Name        string
	Quoted      bool
	Source      *CallExpr
	IfNotExists bool
	Position    token.Pos
}

func (s *ImportTableStmt) Pos() token.Pos    { return s.Position }
func (s *ImportTableStmt) ReturnsRows() bool { return false }
func (s *ImportTableStmt) statementNode()    {}

// CreateViewStmt represents `create [or replace] view [if not exists] Name = ( pipeline )`.
type CreateViewStmt struct {
	Name        string
	Quoted      bool
	Query       *PipelineStmt
	OrReplace   bool
	IfNotExists bool
	Position    token.Pos
}

func (s *CreateViewStmt) Pos() token.Pos    { return s.Position }
func (s *CreateViewStmt) ReturnsRows() bool { return false }
func (s *CreateViewStmt) statementNode()    {}

// IndexKey is a single key item in a B+Tree index: either a dotted column path
// or a parenthesized scalar expression.
type IndexKey struct {
	Column   string
	Segments []Ident
	Expr     Expr
	ExprText string
}

// CreateIndexStmt represents `create [unique] index [if not exists] [Name] on Table { ... } [include { ... }]`
// or `create text index [if not exists] [Name] on Table { ... } [tokenizer:(words|trigram)]`.
type CreateIndexStmt struct {
	Name          string
	NameQuoted    bool
	Table         string
	TableSegments []Ident
	Columns       []string
	Keys          []IndexKey
	Include       []Ident
	Unique        bool
	Text          bool
	Tokenizer     string
	IfNotExists   bool
	Position      token.Pos
}

func (s *CreateIndexStmt) Pos() token.Pos    { return s.Position }
func (s *CreateIndexStmt) ReturnsRows() bool { return false }
func (s *CreateIndexStmt) statementNode()    {}

// DropTableStmt represents `drop table [if exists] Name`.
type DropTableStmt struct {
	Name     string
	Quoted   bool
	IfExists bool
	Position token.Pos
}

func (s *DropTableStmt) Pos() token.Pos    { return s.Position }
func (s *DropTableStmt) ReturnsRows() bool { return false }
func (s *DropTableStmt) statementNode()    {}

// DropViewStmt represents `drop view [if exists] Name`.
type DropViewStmt struct {
	Name     string
	Quoted   bool
	IfExists bool
	Position token.Pos
}

func (s *DropViewStmt) Pos() token.Pos    { return s.Position }
func (s *DropViewStmt) ReturnsRows() bool { return false }
func (s *DropViewStmt) statementNode()    {}

// DropIndexStmt represents `drop index [if exists] Name`.
type DropIndexStmt struct {
	Name     string
	Quoted   bool
	IfExists bool
	Position token.Pos
}

func (s *DropIndexStmt) Pos() token.Pos    { return s.Position }
func (s *DropIndexStmt) ReturnsRows() bool { return false }
func (s *DropIndexStmt) statementNode()    {}

// DropTypeStmt represents `drop type [if exists] Name`.
type DropTypeStmt struct {
	Name     string
	Quoted   bool
	IfExists bool
	Position token.Pos
}

func (s *DropTypeStmt) Pos() token.Pos    { return s.Position }
func (s *DropTypeStmt) ReturnsRows() bool { return false }
func (s *DropTypeStmt) statementNode()    {}

// DropEnumStmt represents `drop enum [if exists] Name`.
type DropEnumStmt struct {
	Name     string
	Quoted   bool
	IfExists bool
	Position token.Pos
}

func (s *DropEnumStmt) Pos() token.Pos    { return s.Position }
func (s *DropEnumStmt) ReturnsRows() bool { return false }
func (s *DropEnumStmt) statementNode()    {}

// -------------------------------------------------------------------------
// Extended DML Nodes
// -------------------------------------------------------------------------

// RowValue maps column names to expressions for an inserted row.
// OrderedFields preserves field order and per-segment quoting provenance.
type RowValue struct {
	Fields        map[string]Expr
	OrderedFields []Assignment
}

// InsertStmt represents `insert Table [ { col = val, … }, … ]` or
// `from … | insert Table`.
type InsertStmt struct {
	Table         string
	TableSegments []Ident
	Rows          []RowValue
	// Source is the `from … | insert target` pipeline whose rows are inserted,
	// or nil for a row-literal insert.
	Source   *PipelineStmt
	Conflict *ConflictClause
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
	Position  token.Pos
}

// ConflictClause describes an `on conflict [<target>] do nothing|update` clause.
// Target is the single-column conflict-target string (when len(Targets) == 1),
// while Targets preserves discrete segment paths for single or composite targets.
type ConflictClause struct {
	Target      string
	Targets     [][]Ident
	Action      string
	Assignments []Assignment
	Filter      Expr
	Position    token.Pos
}

func (s *InsertStmt) Pos() token.Pos    { return s.Position }
func (s *InsertStmt) ReturnsRows() bool { return len(s.Returning) > 0 }
func (s *InsertStmt) statementNode()    {}

// UpdateStmt represents a pipeline-driven update:
// `from Table | filter <expr> | update { col = val }`
type UpdateStmt struct {
	Source      PipelineStmt
	Assignments []Assignment
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
	Position  token.Pos
}

func (s *UpdateStmt) Pos() token.Pos    { return s.Position }
func (s *UpdateStmt) ReturnsRows() bool { return len(s.Returning) > 0 }
func (s *UpdateStmt) statementNode()    {}

// DeleteStmt represents a pipeline-driven delete:
// `from Table | filter <expr> | delete`
type DeleteStmt struct {
	Source PipelineStmt
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
	Position  token.Pos
}

func (s *DeleteStmt) Pos() token.Pos    { return s.Position }
func (s *DeleteStmt) ReturnsRows() bool { return len(s.Returning) > 0 }
func (s *DeleteStmt) statementNode()    {}

// -------------------------------------------------------------------------
// Administrative & Transaction Statements
// -------------------------------------------------------------------------

// CheckpointStmt represents `checkpoint`.
type CheckpointStmt struct {
	Position token.Pos
}

func (s *CheckpointStmt) Pos() token.Pos    { return s.Position }
func (s *CheckpointStmt) ReturnsRows() bool { return false }
func (s *CheckpointStmt) statementNode()    {}

// BackupStmt represents `backup to "<path>"` or `backup to $param`.
type BackupStmt struct {
	Path       string
	ParamIndex int
	ParamName  string
	Position   token.Pos
}

func (s *BackupStmt) Pos() token.Pos    { return s.Position }
func (s *BackupStmt) ReturnsRows() bool { return false }
func (s *BackupStmt) statementNode()    {}

// VacuumStmt represents `vacuum`.
type VacuumStmt struct {
	Position token.Pos
}

func (s *VacuumStmt) Pos() token.Pos    { return s.Position }
func (s *VacuumStmt) ReturnsRows() bool { return false }
func (s *VacuumStmt) statementNode()    {}

// BeginStmt represents `begin [read only]`.
type BeginStmt struct {
	ReadOnly bool
	Position token.Pos
}

func (s *BeginStmt) Pos() token.Pos    { return s.Position }
func (s *BeginStmt) ReturnsRows() bool { return false }
func (s *BeginStmt) statementNode()    {}

// CommitStmt represents `commit`.
type CommitStmt struct {
	Position token.Pos
}

func (s *CommitStmt) Pos() token.Pos    { return s.Position }
func (s *CommitStmt) ReturnsRows() bool { return false }
func (s *CommitStmt) statementNode()    {}

// RollbackStmt represents `rollback` or `rollback to <name>`.
type RollbackStmt struct {
	To       string
	ToQuoted bool
	Position token.Pos
}

func (s *RollbackStmt) Pos() token.Pos    { return s.Position }
func (s *RollbackStmt) ReturnsRows() bool { return false }
func (s *RollbackStmt) statementNode()    {}

// SavepointStmt represents `savepoint <name>`.
type SavepointStmt struct {
	Name     string
	Quoted   bool
	Position token.Pos
}

func (s *SavepointStmt) Pos() token.Pos    { return s.Position }
func (s *SavepointStmt) ReturnsRows() bool { return false }
func (s *SavepointStmt) statementNode()    {}

// ReleaseStmt represents `release [savepoint] <name>`.
type ReleaseStmt struct {
	Name     string
	Quoted   bool
	Position token.Pos
}

func (s *ReleaseStmt) Pos() token.Pos    { return s.Position }
func (s *ReleaseStmt) ReturnsRows() bool { return false }
func (s *ReleaseStmt) statementNode()    {}
