package ast

import (
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/token"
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
	statementNode()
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
	Name  string
	Alias string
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

// SStringExpr represents an s-string literal (`s"AVG({col})"`). Its parts use
// the same model as an f-string: literal text (Expr == nil) or an interpolated
// identifier. An s-string inserts raw SQL, so it is parsed faithfully but the
// backend reports it unimplemented.
type SStringExpr struct {
	Parts    []FStringPart
	Position token.Pos
}

func (e *SStringExpr) Pos() token.Pos { return e.Position }
func (e *SStringExpr) exprNode()      {}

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

// IntoExpr represents `expr into name`, which binds the preceding pipeline
// expression to a name (PRQL's postfix variable declaration).
type IntoExpr struct {
	Value    Expr
	Name     string
	Position token.Pos
}

func (e *IntoExpr) Pos() token.Pos { return e.Position }
func (e *IntoExpr) exprNode()      {}

// statementNode lets an `into` binding stand as a statement: at the top level it
// names the whole preceding pipeline, which is a declaration rather than a query.
func (e *IntoExpr) statementNode() {}

// FuncParam is one parameter of a function definition. Default is nil when the
// parameter has no default value.
type FuncParam struct {
	Name       string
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
	Name string // "" for a positional field
	Type TypeExpr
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

func (s *PipelineStmt) Pos() token.Pos { return s.Position }
func (s *PipelineStmt) statementNode() {}

// exprNode lets a pipeline stand as an expression, so an `into` binding can name
// the whole pipeline it follows.
func (s *PipelineStmt) exprNode() {}

// HasTransforms reports whether a pipeline has any steps after the leading
// `from`.
func (s *PipelineStmt) HasTransforms() bool {
	return len(s.Calls) > 1
}

// Assignment represents a named expression in a `derive`/`select`/`update`.
type Assignment struct {
	Name  string
	Value Expr
}

// -------------------------------------------------------------------------
// Declarations
// -------------------------------------------------------------------------

// LetStmt represents a `let` variable declaration: `let name = expr`, optionally
// annotated (`let name <t> = expr`). The value may itself be a FuncExpr.
type LetStmt struct {
	Name       string
	Annotation *TypeAnnotation
	Value      Expr
	Position   token.Pos
}

func (s *LetStmt) Pos() token.Pos { return s.Position }
func (s *LetStmt) statementNode() {}

// FuncStmt represents a named function declaration `func name params -> body`.
type FuncStmt struct {
	Name     string
	Params   []FuncParam
	Body     Expr
	Position token.Pos
}

func (s *FuncStmt) Pos() token.Pos { return s.Position }
func (s *FuncStmt) statementNode() {}

// ModuleStmt represents a `module` declaration. A module with Decls is an inline
// namespace (`module name { … }`); a module without them references a module
// loaded from a file (`module name`).
type ModuleStmt struct {
	Name     string
	Decls    []Statement
	Position token.Pos
}

func (s *ModuleStmt) Pos() token.Pos { return s.Position }
func (s *ModuleStmt) statementNode() {}

// ImportStmt represents an `import` declaration. Path is the dotted module path
// and Alias is the local name it is bound to (empty when there is none).
type ImportStmt struct {
	Path     string
	Alias    string
	Position token.Pos
}

func (s *ImportStmt) Pos() token.Pos { return s.Position }
func (s *ImportStmt) statementNode() {}

// InternalStmt represents an `internal` declaration, which binds a name that is
// visible to the compiler but not to user code.
type InternalStmt struct {
	Name     string
	Value    Expr
	Position token.Pos
}

func (s *InternalStmt) Pos() token.Pos { return s.Position }
func (s *InternalStmt) statementNode() {}

// -------------------------------------------------------------------------
// Extended DDL Nodes
// -------------------------------------------------------------------------

// EnumMember is one named member of an enum declaration, with its explicit
// integer value.
type EnumMember struct {
	Name  string
	Value int64
}

// CreateEnumStmt represents an enum declaration. A bare `enum Name { … }` is a
// pure PRQL declaration (Create is false); `create enum Name { … }` persists it
// to the catalog (Create is true). Members are named with explicit integer
// values, following PRQL.
type CreateEnumStmt struct {
	Name     string
	Members  []EnumMember
	Create   bool
	Position token.Pos
}

func (s *CreateEnumStmt) Pos() token.Pos { return s.Position }
func (s *CreateEnumStmt) statementNode() {}

// CreateTypeStmt represents a composite type declaration. A bare
// `type Name = <type>` is a pure PRQL declaration (Create is false);
// `create type Name { … }` persists it to the catalog (Create is true). Type is
// the declared type expression, following PRQL's body syntax.
type CreateTypeStmt struct {
	Name     string
	Type     TypeExpr
	Create   bool
	Position token.Pos
}

func (s *CreateTypeStmt) Pos() token.Pos { return s.Position }
func (s *CreateTypeStmt) statementNode() {}

// ColumnDef represents a column definition in a table.
type ColumnDef struct {
	Name          string
	Type          TypeExpr
	PrimaryKey    bool
	NotNull       bool
	Unique        bool
	AutoIncrement bool
	// Default is the `default <expr>` value, or nil when the column has none.
	Default Expr
	// References is the `references <table>(<col>)` constraint, or nil.
	References *ForeignKey
	// Check is the parsed `check <expr>` predicate, or nil when the column has
	// none. CheckText is its source text, stored verbatim so the predicate can
	// be re-parsed after a restart.
	Check     Expr
	CheckText string
}

// ForeignKey is a column-level `references <table>(<col>) [on delete <action>]`
// constraint. OnDelete is the lowercased action ("", "cascade", "restrict",
// "set null", or "no action"); empty means the default (no action).
type ForeignKey struct {
	Table    string
	Column   string
	OnDelete string
}

// RenameAction is an `alter table … rename` action: a table rename (Column ==
// "") or a column rename.
type RenameAction struct {
	// Column is the column to rename, or "" for a table rename.
	Column string
	// To is the new name.
	To string
}

// AlterTableStmt represents `alter table Name add col = type [attrs]`,
// `alter table Name drop column col`, or `alter table Name rename …`.
type AlterTableStmt struct {
	Table string
	Add   *ColumnDef
	// Drop names a column to drop; empty when the statement adds a column.
	Drop string
	// Rename, when non-nil, is a `rename to <new>` (table) or
	// `rename column <c> to <new>` (column) action.
	Rename   *RenameAction
	Position token.Pos
}

func (s *AlterTableStmt) Pos() token.Pos { return s.Position }
func (s *AlterTableStmt) statementNode() {}

// CreateTableStmt represents `create table [if not exists] Name { col = type …, … }`.
type CreateTableStmt struct {
	Name    string
	Columns []ColumnDef
	// PrimaryKey is a table-level `primary key { a, b }` constraint, or nil.
	PrimaryKey []string
	// IfNotExists makes the statement a no-op when the table already exists.
	IfNotExists bool
	Position    token.Pos
}

func (s *CreateTableStmt) Pos() token.Pos { return s.Position }
func (s *CreateTableStmt) statementNode() {}

// ImportTableStmt represents `create table [if not exists] Name from_csv "<path>"
// [sep:…] [header:…]` or `… from_text format:csv "<data>" [sep:…] [header:…]`: a
// create-table whose schema is inferred from a CSV source and whose rows are
// loaded from it. Source is the parsed `from_csv`/`from_text` call. The
// front-end performs no I/O; the backend reads the source at execution time.
type ImportTableStmt struct {
	Name        string
	Source      *CallExpr
	IfNotExists bool
	Position    token.Pos
}

func (s *ImportTableStmt) Pos() token.Pos { return s.Position }
func (s *ImportTableStmt) statementNode() {}

// CreateIndexStmt represents `create [unique] [text] index [if not exists] Name on Table { col1, col2 }`.
type CreateIndexStmt struct {
	Name    string
	Table   string
	Columns []string
	Unique  bool
	// Text marks a full-text (trigram) index over a single text column.
	Text bool
	// IfNotExists makes the statement a no-op when the index already exists.
	IfNotExists bool
	Position    token.Pos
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

// InsertStmt represents `insert Table [ { col = val, … }, … ]`. The bracketed
// list is a PRQL relation literal — an array of row tuples, the same shape
// `from` accepts — so the rows are written exactly as they would be in
// `from [ … ]`, and `insert` reads as "insert these rows".
//
// Conflict, when non-nil, is an `on conflict … do nothing` clause: a row that
// would collide with an existing primary key is skipped instead of failing.
type InsertStmt struct {
	Table string
	Rows  []RowValue
	// Source is the `from … | insert target` pipeline whose rows are inserted,
	// or nil for a row-literal insert.
	Source   *PipelineStmt
	Conflict *ConflictClause
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
	Position  token.Pos
}

// ConflictClause describes an `on conflict [<target>] do nothing|update` clause.
// Target is the conflict-target column, or "" for a bare `on conflict` (any
// primary-key collision). Action is "nothing" or "update"; Assignments holds
// the `do update { … }` body. Where, when non-nil, is the optional guard on a
// `do update` clause: the update is applied only when it evaluates true.
type ConflictClause struct {
	Target      string
	Action      string
	Assignments []Assignment
	Where       Expr
	Position    token.Pos
}

func (s *InsertStmt) Pos() token.Pos { return s.Position }
func (s *InsertStmt) statementNode() {}

// UpdateStmt represents a pipeline-driven update:
// `from Table | filter <expr> | update { col: val }`
type UpdateStmt struct {
	Source      PipelineStmt
	Assignments []Assignment
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
	Position  token.Pos
}

func (s *UpdateStmt) Pos() token.Pos { return s.Position }
func (s *UpdateStmt) statementNode() {}

// DeleteStmt represents a pipeline-driven delete:
// `from Table | filter <expr> | delete`
type DeleteStmt struct {
	Source PipelineStmt
	// Returning, when non-empty, projects the affected rows into a result set.
	Returning []Assignment
	Position  token.Pos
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

// BackupStmt represents `backup to "<path>"`: a consistent online snapshot of
// the database written to Path. When ParamIndex is non-zero the path comes from
// a bound parameter instead of a literal.
type BackupStmt struct {
	Path       string
	ParamIndex int
	Position   token.Pos
}

func (s *BackupStmt) Pos() token.Pos { return s.Position }
func (s *BackupStmt) statementNode() {}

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

// RollbackStmt represents `rollback` or `rollback to <name>`. To is empty for
// a full rollback and names the savepoint for a partial one.
type RollbackStmt struct {
	To       string
	Position token.Pos
}

func (s *RollbackStmt) Pos() token.Pos { return s.Position }
func (s *RollbackStmt) statementNode() {}

// SavepointStmt represents `savepoint <name>`.
type SavepointStmt struct {
	Name     string
	Position token.Pos
}

func (s *SavepointStmt) Pos() token.Pos { return s.Position }
func (s *SavepointStmt) statementNode() {}
