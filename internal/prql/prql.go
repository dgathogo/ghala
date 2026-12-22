// Package prql is the public entry point for Ghala's PRQL compiler front-end.
//
// It drives parsing and semantic lowering via Compile/CompilePipeline/ParseStatements
// into resolved internal/prql/ir values, keeping lexer/AST/parser details internal
// to the front-end.
package prql

import (
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/sema"
	"ghala.dev/internal/prql/syntax"
)

// CollectQueryParamTokens scans input (including f-string interpolations) and
// returns the set of named parameter identifiers, whether any numeric
// positional parameter token ($1, $2, ...) appears, and any tokenization error.
func CollectQueryParamTokens(input string) (map[string]bool, bool, error) {
	return syntax.CollectParamTokens(input)
}

// SchemaProvider gives the front-end access to table column names, types, and
// declared enum definitions for semantic resolution. Re-exported from sema.
type SchemaProvider = sema.SchemaProvider

// UniqueConstraintSegmentsProvider is an optional extension of SchemaProvider
// returning unique constraint keys as discrete segment paths.
type UniqueConstraintSegmentsProvider = sema.UniqueConstraintSegmentsProvider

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
func (c *Compiler) Lower(stmt ParsedStatement, schema SchemaProvider) (ir.Statement, error) {
	return sema.LowerStatementEnv(stmt.node, schema, c.env)
}

// ParsedStatement is an opaque parsed PRQL statement. It is the only handle the
// backend holds between parsing and lowering; the underlying AST is private to
// the front-end.
type ParsedStatement struct{ node syntax.Statement }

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
	nodes, err := syntax.ParseStatementsWithLimit(input, maxBytes)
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
func Lower(stmt ParsedStatement, schema SchemaProvider) (ir.Statement, error) {
	return sema.LowerStatement(stmt.node, schema)
}

// Compile parses and lowers every statement in query, in order, against schema.
// It is the single entry point for compiling a self-contained PRQL script. A
// script whose later statements depend on DDL from earlier ones must instead be
// driven statement-by-statement with ParseStatements and Lower.
func Compile(query string, schema SchemaProvider) ([]ir.Statement, error) {
	stmts, err := ParseStatements(query)
	if err != nil {
		return nil, err
	}
	compiler := NewCompiler()
	out := make([]ir.Statement, 0, len(stmts))
	for _, s := range stmts {
		lowered, err := compiler.Lower(s, schema)
		if err != nil {
			return nil, err
		}
		// A `let` is compile-time only: it binds into the environment and is not
		// an executable statement.
		if _, ok := lowered.(*ir.LetStmt); ok {
			continue
		}
		out = append(out, lowered)
	}
	return out, nil
}

// CompileExpr parses and resolves a standalone expression against cols.
func CompileExpr(text string, cols []ir.Column) (ir.Expr, error) {
	e, err := syntax.ParseExpr(text)
	if err != nil {
		return nil, err
	}
	return sema.ResolveExpr(e, cols)
}

// CompileDefaultExpr parses and resolves a column default expression against targetType/typeName.
func CompileDefaultExpr(
	text string,
	targetType ir.Type,
	typeName string,
	schema SchemaProvider,
) (ir.Expr, error) {
	e, err := syntax.ParseExpr(text)
	if err != nil {
		return nil, err
	}
	return sema.ResolveDefaultExpr(e, targetType, typeName, schema)
}

// CompileTableExpr parses and resolves a standalone expression in the scope of tableName and cols.
func CompileTableExpr(
	text, tableName string,
	cols []ir.Column,
	schema SchemaProvider,
) (ir.Expr, error) {
	e, err := syntax.ParseExpr(text)
	if err != nil {
		return nil, err
	}
	return sema.ResolveTableExpr(e, tableName, cols, schema)
}

// CompilePipeline parses and resolves a single read query into an executable IR pipeline.
func CompilePipeline(query string, schema SchemaProvider) (*ir.Pipeline, error) {
	stmt, err := syntax.ParsePipeline(query)
	if err != nil {
		return nil, err
	}
	return sema.Resolve(stmt, schema)
}

// CompileQuery parses and resolves a read query into an executable pipeline. It
// accepts either a single pipeline or a script of `let` bindings followed by one
// pipeline: the bindings are compile-time, and the last pipeline is the result.
// Any other statement is ErrNotQuery because a query is read-only.
func CompileQuery(query string, schema SchemaProvider) (*ir.Pipeline, error) {
	stmts, err := ParseStatements(query)
	if err != nil {
		return nil, err
	}
	compiler := NewCompiler()
	var result *ir.Pipeline
	for _, s := range stmts {
		lowered, err := compiler.Lower(s, schema)
		if err != nil {
			return nil, err
		}
		switch v := lowered.(type) {
		case *ir.LetStmt:
			// A compile-time binding; it produces no result.
		case *ir.PipelineStmt:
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
