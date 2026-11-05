package stmt

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/typemap"
)

// Test helpers for the statement-executor contract tests. The table builders,
// provider mock, and compile helpers are test-only and intentionally mirror
// the query-engine package's equivalents: the executors are exercised against
// the same pool-backed table construction.

// newTestTable returns a pool-backed physical table rooted at page 1 with an
// overflow allocator that hands out increasing page IDs.
func newTestTable(tb testing.TB, schema []string, meta []table.ColumnMeta) *table.Table {
	tb.Helper()
	tbl := table.NewTableWithMeta(schema, meta)
	tbl.SetRootPageID(1)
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
		if _, _, _, err := tbl.InsertRows(rows, nil); err != nil {
			tb.Fatalf("seed rows: %v", err)
		}
	}
	return tbl
}

// compileDDL compiles a single DDL statement into executable IR.
func compileDDL(tb testing.TB, cat *catalog.Catalog, query string) prql.Statement {
	tb.Helper()
	stmts, err := prql.Compile(query, typemap.NewSchemaProvider(nil, cat))
	if err != nil {
		tb.Fatalf("compile DDL %q: %v", query, err)
	}
	if len(stmts) != 1 {
		tb.Fatalf("compile DDL %q got %d statements, want 1", query, len(stmts))
	}
	return stmts[0]
}

// compileDML compiles a single DML statement into executable IR.
func compileDML(
	tb testing.TB,
	provider table.Provider,
	cat *catalog.Catalog,
	query string,
) prql.Statement {
	tb.Helper()
	stmts, err := prql.Compile(query, typemap.NewSchemaProvider(provider, cat))
	if err != nil {
		tb.Fatalf("compile DML %q: %v", query, err)
	}
	if len(stmts) != 1 {
		tb.Fatalf("compile DML %q got %d statements, want 1", query, len(stmts))
	}
	return stmts[0]
}

// MockTableProvider serves concrete tables by name for executor tests.
type MockTableProvider struct {
	tables map[string]*table.Table
}

func (m *MockTableProvider) GetTable(name string) (table.View, error) {
	if tbl, ok := m.tables[name]; ok {
		return tbl, nil
	}
	return nil, fmt.Errorf("table not found: %s", name)
}

func (m *MockTableProvider) GetPhysical(name string) (*table.Table, error) {
	if tbl, ok := m.tables[name]; ok {
		return tbl, nil
	}
	return nil, fmt.Errorf("table not found: %s", name)
}

// stagedDML returns an executor over a staged provider and its workspace.
// The executor stages every mutation into the workspace; a test that asserts
// on the committed tables applies the workspace after execution, mirroring
// the engine's commit path.
func stagedDML(p table.Provider) (*DMLExecutor, *table.Workspace) {
	ws := table.NewWorkspace(nil)
	return NewDMLExecutor(table.StagedProvider(p, ws)), ws
}

// stagedDMLWithCatalog is stagedDML with a catalog attached, so the executor
// can resolve foreign keys for ON DELETE enforcement.
func stagedDMLWithCatalog(
	p table.Provider,
	cat *catalog.Catalog,
) (*DMLExecutor, *table.Workspace) {
	ws := table.NewWorkspace(nil)
	dml := NewDMLExecutor(table.StagedProvider(p, ws))
	dml.Catalog = cat
	return dml, ws
}
