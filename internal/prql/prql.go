// Package prql is the public API for Ghala's PRQL front-end.
//
// It is the single seam between the language front-end and the backend. The
// backend depends on this package alone: it compiles source text into resolved
// Statement values via Compile/CompilePipeline and never sees the AST, lexer,
// or parser types. All execution IR types are re-exported directly from this package.
package prql

import (
	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/format"
	"ghala.dev/internal/prql/parser"
	"ghala.dev/internal/prql/sema"
)

// SchemaProvider gives the front-end access to table column names, types, and
// declared enum definitions for semantic resolution. Re-exported from sema.
type SchemaProvider = sema.SchemaProvider

// Env is a compilation environment carrying `let` bindings across the
// statements of one script. Re-exported from sema.
type Env = sema.Env

// NewEnv returns a fresh compilation environment.
func NewEnv() *Env { return sema.NewEnv() }

// Compiler drives lowering of a multi-statement script against one shared
// environment, so a `let` binding declared by an earlier statement resolves in
// the statements that follow. Create one Compiler per script.
type Compiler struct{ env *Env }

// NewCompiler returns a compiler with a fresh environment.
func NewCompiler() *Compiler { return &Compiler{env: NewEnv()} }

// Clone returns an independent copy of c with a cloned compilation environment.
func (c *Compiler) Clone() *Compiler {
	if c == nil {
		return NewCompiler()
	}
	return &Compiler{env: c.env.Clone()}
}

// Lower lowers one parsed statement against the compiler's environment.
func (c *Compiler) Lower(stmt ParsedStatement, schema SchemaProvider) (Statement, error) {
	return sema.LowerStatementEnv(stmt.node, schema, c.env)
}

// MaxQueryBytes is the default maximum query/script input size (1 MiB).
const MaxQueryBytes = parser.MaxQueryBytes

// ParsedStatement is an opaque parsed PRQL statement. It is the only handle the
// backend holds between parsing and lowering; the underlying AST is private to
// the front-end.
type ParsedStatement struct{ node ast.Statement }

// ReturnsRows reports whether the parsed statement produces a result set
// (read pipelines including `explain`, and DML statements with `| returning`).
func (s ParsedStatement) ReturnsRows() bool {
	if s.node == nil {
		return false
	}
	return s.node.ReturnsRows()
}

// ParseStatements splits raw PRQL text into opaque parsed statements enforcing
// the default MaxQueryBytes limit.
func ParseStatements(input string) ([]ParsedStatement, error) {
	return ParseStatementsWithLimit(input, 0)
}

// ParseStatementsWithLimit splits raw PRQL text into opaque parsed statements,
// enforcing maxBytes instead of MaxQueryBytes (values <= 0 use MaxQueryBytes).
func ParseStatementsWithLimit(input string, maxBytes int) ([]ParsedStatement, error) {
	nodes, err := parser.ParseStatementsWithLimit(input, maxBytes)
	if err != nil {
		return nil, err
	}
	out := make([]ParsedStatement, len(nodes))
	for i, n := range nodes {
		out[i] = ParsedStatement{node: n}
	}
	return out, nil
}

// Lower lowers one parsed statement into resolved IR against schema and a fresh
// environment. It is the capability gate: constructs the backend cannot execute
// are rejected here. A script of several statements sharing `let` bindings must
// instead be driven with a single Compiler.
func Lower(stmt ParsedStatement, schema SchemaProvider) (Statement, error) {
	return sema.LowerStatement(stmt.node, schema)
}

// FormatIdent formats an identifier preserving declared case, backtick-quoting
// when required for lossless round-tripping through the PRQL lexer and parser.
func FormatIdent(ident string) string {
	return format.FormatIdent(ident)
}

// FormatExpr formats a resolved IR expression into deterministic PRQL source text.
func FormatExpr(expr Expr) (string, error) {
	return format.FormatExpr(expr)
}

// FormatCanonicalDDL formats a persistent DDL statement into canonical PRQL DDL.
func FormatCanonicalDDL(stmt Statement) (string, error) {
	return format.FormatCanonicalDDL(stmt)
}

// Compile parses and lowers every statement in query, in order, against schema.
// It is the single entry point for compiling a self-contained PRQL script. A
// script whose later statements depend on DDL from earlier ones must instead be
// driven statement-by-statement with ParseStatements and Lower.
func Compile(query string, schema SchemaProvider) ([]Statement, error) {
	stmts, err := ParseStatements(query)
	if err != nil {
		return nil, err
	}
	compiler := NewCompiler()
	out := make([]Statement, 0, len(stmts))
	for _, s := range stmts {
		lowered, err := compiler.Lower(s, schema)
		if err != nil {
			return nil, err
		}
		// A `let` is compile-time only: it binds into the environment and is not
		// an executable statement.
		if _, ok := lowered.(*LetStmt); ok {
			continue
		}
		out = append(out, lowered)
	}
	return out, nil
}

// CompileExpr parses and resolves a standalone expression against cols. The
// backend uses it to re-parse a stored CHECK predicate at write time.
func CompileExpr(text string, cols []Column) (Expr, error) {
	e, err := parser.ParseExpr(text)
	if err != nil {
		return nil, err
	}
	return sema.ResolveExpr(e, cols)
}

// CompilePipeline parses and resolves a single read query into an executable IR pipeline.
func CompilePipeline(query string, schema SchemaProvider) (*Pipeline, error) {
	stmt, err := parser.ParsePipeline(query)
	if err != nil {
		return nil, err
	}
	return sema.Resolve(stmt, schema)
}

// CompileQuery parses and resolves a read query into an executable pipeline. It
// accepts either a single pipeline or a script of `let` bindings followed by one
// pipeline: the bindings are compile-time, and the last pipeline is the result.
// Any other statement is ErrNotQuery because a query is read-only.
func CompileQuery(query string, schema SchemaProvider) (*Pipeline, error) {
	stmts, err := ParseStatements(query)
	if err != nil {
		return nil, err
	}
	compiler := NewCompiler()
	var result *Pipeline
	for _, s := range stmts {
		lowered, err := compiler.Lower(s, schema)
		if err != nil {
			return nil, err
		}
		switch v := lowered.(type) {
		case *LetStmt:
			// A compile-time binding; it produces no result.
		case *PipelineStmt:
			result = v.Pipeline
		default:
			return nil, ErrNotQuery
		}
	}
	if result == nil {
		return nil, ErrNotQuery
	}
	return result, nil
}
