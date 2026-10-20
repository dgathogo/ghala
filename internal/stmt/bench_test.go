package stmt

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

func BenchmarkExecuteCreateEnum(b *testing.B) {
	// Pre-parse a batch of uniquely-named statements so the catalog can be reset
	// in batches (see catalog.BenchmarkEnumType_AddEnumType): resetting every
	// iteration would dominate the measurement, and per-iteration
	// StopTimer/StartTimer is far more expensive still.
	const batch = 64
	cat := catalog.NewCatalog()
	stmts := make([]prql.Statement, batch)
	for i := range batch {
		s := compileDDL(
			b,
			cat,
			fmt.Sprintf(`create enum UserRole_%d { admin = 0, member = 1, guest = 2 }`, i),
		)
		stmts[i] = s
	}
	exec := NewDDLExecutor(cat, nil, nil, 1)

	b.ReportAllocs()
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if i%batch == 0 {
			cat.ResetUserEntitiesForTest()
		}
		if err := exec.Execute(stmts[i%batch]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkExecuteCreateTable(b *testing.B) {
	// See BenchmarkExecuteCreateEnum for why statements are pre-parsed in a batch.
	const batch = 64
	cat := catalog.NewCatalog()
	stmts := make([]prql.Statement, batch)
	for i := range batch {
		s := compileDDL(b, cat, fmt.Sprintf(
			`create table users_%d { id = int primary_key, name = text not_null }`, i,
		))
		stmts[i] = s
	}
	exec := NewDDLExecutor(cat, nil, nil, 1)

	b.ReportAllocs()
	b.ResetTimer()

	i := 0
	for b.Loop() {
		if i%batch == 0 {
			cat.ResetUserEntitiesForTest()
		}
		if err := exec.Execute(stmts[i%batch]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkDMLInsert(b *testing.B) {
	cat := setupDMLCatalog(b)
	query := `insert users [ { id = 10, name = "Jack", age = 30, status = "active", location.zip = 94105 } ]`
	stmt := compileDML(b, cat, nil, query)

	tbl, err := cat.GetPhysical("users")
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		// Reset the heap chain to its starting state so each iteration measures
		// a steady-state insert rather than an ever-growing heap. Each
		// iteration stages into a fresh statement-scoped workspace, matching
		// the autocommit path's per-statement workspace.
		if err := tbl.ResetHeap(); err != nil {
			b.Fatal(err)
		}
		ws := table.NewWorkspace(nil)
		exec := NewDMLExecutor(table.StagedProvider(cat, ws))
		if _, err := exec.Execute(stmt); err != nil {
			b.Fatal(err)
		}
		if _, err := ws.Apply(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDMLUpdate(b *testing.B) {
	cat := setupDMLCatalog(b)
	stmt := compileDML(b, cat, nil, `from users | filter id == 1 | update { status = "inactive" }`)

	b.ReportAllocs()

	for b.Loop() {
		ws := table.NewWorkspace(nil)
		exec := NewDMLExecutor(table.StagedProvider(cat, ws))
		if _, err := exec.Execute(stmt); err != nil {
			b.Fatal(err)
		}
		if _, err := ws.Apply(); err != nil {
			b.Fatal(err)
		}
	}
}
