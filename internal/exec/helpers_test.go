package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// resolveAndBuild parses, resolves, and builds a plan for a query against a
// provider, returning the first error encountered.
func resolveAndBuild(query string, provider table.Provider, cat *catalog.Catalog, params []any) (Operator, error) {
	p, err := prql.CompilePipeline(query, NewSchemaProvider(provider, cat))
	if err != nil {
		return nil, err
	}
	return BuildPlan(p, provider, params)
}

// mustResolve parses and resolves a query against a provider.
func mustResolve(tb testing.TB, query string, provider table.Provider, cat *catalog.Catalog) *prql.Pipeline {
	tb.Helper()
	p, err := prql.CompilePipeline(query, NewSchemaProvider(provider, cat))
	if err != nil {
		tb.Fatalf("compile pipeline %q: %v", query, err)
	}
	return p
}

// mustPlan is resolveAndBuild for tests that expect success.
func mustPlan(tb testing.TB, query string, provider table.Provider, cat *catalog.Catalog, params []any) Operator {
	tb.Helper()
	plan, err := resolveAndBuild(query, provider, cat, params)
	if err != nil {
		tb.Fatalf("build plan for %q: %v", query, err)
	}
	return plan
}

// compileDDL compiles a single DDL statement into executable IR.
func compileDDL(tb testing.TB, cat *catalog.Catalog, query string) prql.Statement {
	tb.Helper()
	stmts, err := prql.Compile(query, NewSchemaProvider(nil, cat))
	if err != nil {
		tb.Fatalf("compile DDL %q: %v", query, err)
	}
	if len(stmts) != 1 {
		tb.Fatalf("compile DDL %q got %d statements, want 1", query, len(stmts))
	}
	return stmts[0]
}

// compileDML compiles a single DML statement into executable IR.
func compileDML(tb testing.TB, provider table.Provider, cat *catalog.Catalog, query string) prql.Statement {
	tb.Helper()
	stmts, err := prql.Compile(query, NewSchemaProvider(provider, cat))
	if err != nil {
		tb.Fatalf("compile DML %q: %v", query, err)
	}
	if len(stmts) != 1 {
		tb.Fatalf("compile DML %q got %d statements, want 1", query, len(stmts))
	}
	return stmts[0]
}
