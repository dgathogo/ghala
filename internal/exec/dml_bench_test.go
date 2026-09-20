package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

func BenchmarkDMLInsert(b *testing.B) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 1)
	query := `insert users [ { id: 10, name: "Jack", age: 30, status: "active", location.zip: 94105 } ]`
	stmt, err := prql.ParseDML(query)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		_, err := exec.Execute(stmt)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDMLUpdate(b *testing.B) {
	cat := setupDMLCatalog()
	exec := NewDMLExecutor(cat, nil, 1)
	stmt, err := prql.ParseDML(`from users | filter id == 1 | update { status: "inactive" }`)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for b.Loop() {
		_, err := exec.Execute(stmt)
		if err != nil {
			b.Fatal(err)
		}
	}
}
