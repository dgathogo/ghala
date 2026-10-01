package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/sema"
)

// resolveAndBuild parses, resolves, and builds a plan for a query against a
// provider, returning the first error encountered.
func resolveAndBuild(query string, provider TableProvider, cat *catalog.Catalog, params []any) (Operator, error) {
	stmt, err := prql.ParsePipeline(query)
	if err != nil {
		return nil, err
	}
	p, err := sema.Resolve(stmt, NewSchemaProvider(provider, cat))
	if err != nil {
		return nil, err
	}
	return BuildPlan(p, provider, params)
}

// mustResolve parses and resolves a query against a provider.
func mustResolve(tb testing.TB, query string, provider TableProvider, cat *catalog.Catalog) *ir.Pipeline {
	tb.Helper()
	stmt, err := prql.ParsePipeline(query)
	if err != nil {
		tb.Fatalf("parse %q: %v", query, err)
	}
	p, err := sema.Resolve(stmt, NewSchemaProvider(provider, cat))
	if err != nil {
		tb.Fatalf("resolve %q: %v", query, err)
	}
	return p
}

// mustPlan is resolveAndBuild for tests that expect success.
func mustPlan(tb testing.TB, query string, provider TableProvider, cat *catalog.Catalog, params []any) Operator {
	tb.Helper()
	plan, err := resolveAndBuild(query, provider, cat, params)
	if err != nil {
		tb.Fatalf("build plan for %q: %v", query, err)
	}
	return plan
}
