// Package prql is the public API for ZenithDB's PRQL front-end.
//
// It is a thin facade over the token, lexer, ast, and parser subpackages: the
// entry points below delegate to parser, and the AST/token surface is
// re-exported via aliases (see aliases.go) so consumers depend on this package
// alone.
package prql

import "github.com/dgathogo/zenithdb/internal/prql/parser"

// ParseStatement parses any top-level PRQL statement (pipeline, DDL, DML, or
// administrative) into an AST node.
func ParseStatement(input string) (Statement, error) {
	return parser.ParseStatement(input)
}

// ParseStatements parses one or more PRQL statements from the input string.
func ParseStatements(input string) ([]Statement, error) {
	return parser.ParseStatements(input)
}

// ParsePipeline parses a PRQL pipeline query into a PipelineStmt AST node.
func ParsePipeline(input string) (*PipelineStmt, error) {
	return parser.ParsePipeline(input)
}

// ParseDDL parses a DDL statement string into a Statement AST node.
func ParseDDL(input string) (Statement, error) {
	return parser.ParseDDL(input)
}

// ParseDML parses an insert, update, or delete statement string.
func ParseDML(input string) (Statement, error) {
	return parser.ParseDML(input)
}

// ParseExpr parses a PRQL expression string into an Expr AST node.
func ParseExpr(input string) (Expr, error) {
	return parser.ParseExpr(input)
}
