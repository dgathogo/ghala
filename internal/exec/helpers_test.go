package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/table"
)

// newTestTable returns a pool-backed physical table rooted at page 1 with an
// overflow allocator that hands out increasing page IDs.
func newTestTable(tb testing.TB, schema []string, meta []table.ColumnMeta) *table.Table {
	tb.Helper()
	tbl := table.NewTableWithMeta(schema, meta)
	tbl.RootPageID = 1
	pool, err := buffer.NewPool(storage.NewMemIO(), 64)
	if err != nil {
		tb.Fatalf("NewPool: %v", err)
	}
	tbl.SetPool(pool)
	next := uint32(2)
	tbl.SetHeapAllocator(func() (uint32, error) {
		id := next
		next++
		return id, nil
	})
	return tbl
}

// newSeededTable builds a pool-backed physical table and inserts the given rows.
func newSeededTable(
	tb testing.TB,
	schema []string,
	meta []table.ColumnMeta,
	rows [][]any,
) *table.Table {
	tb.Helper()
	tbl := newTestTable(tb, schema, meta)
	if len(rows) > 0 {
		if _, _, err := table.InsertRows(tbl, rows, nil); err != nil {
			tb.Fatalf("seed rows: %v", err)
		}
	}
	return tbl
}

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
