// Package prql is the public API for ZenithDB's PRQL front-end.
//
// It is the single seam between the language front-end and the backend. The
// backend depends on this package alone: it compiles source text into resolved
// Statement values via Compile/CompilePipeline and never sees the AST, lexer,
// or parser types. All execution IR types are re-exported directly from this package.
package prql

import (
	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
	"github.com/dgathogo/zenithdb/internal/prql/sema"
)

// SchemaProvider gives the front-end access to table column names, types, and
// declared enum definitions for semantic resolution. Re-exported from sema.
type SchemaProvider = sema.SchemaProvider

// ParsedStatement is an opaque parsed PRQL statement. It is the only handle the
// backend holds between parsing and lowering; the underlying AST is private to
// the front-end.
type ParsedStatement struct{ node ast.Statement }

// ParseStatements splits raw PRQL text into opaque parsed statements. The
// backend drives lowering one statement at a time so that DDL executed by an
// earlier statement is visible to the schema resolution of a later one.
func ParseStatements(input string) ([]ParsedStatement, error) {
	nodes, err := parser.ParseStatements(input)
	if err != nil {
		return nil, err
	}
	out := make([]ParsedStatement, len(nodes))
	for i, n := range nodes {
		out[i] = ParsedStatement{node: n}
	}
	return out, nil
}

// Lower lowers one parsed statement into resolved IR against schema. It is the
// capability gate: constructs the backend cannot execute are rejected here.
func Lower(stmt ParsedStatement, schema SchemaProvider) (Statement, error) {
	return sema.LowerStatement(stmt.node, schema)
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
	out := make([]Statement, len(stmts))
	for i, s := range stmts {
		lowered, err := Lower(s, schema)
		if err != nil {
			return nil, err
		}
		out[i] = lowered
	}
	return out, nil
}

// CompilePipeline parses and resolves a single read query into an executable IR pipeline.
func CompilePipeline(query string, schema SchemaProvider) (*Pipeline, error) {
	stmt, err := parser.ParsePipeline(query)
	if err != nil {
		return nil, err
	}
	return sema.Resolve(stmt, schema)
}
