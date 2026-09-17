package exec

import (
	"testing"

	"zenithdb/catalog"
	"zenithdb/prql"
)

func BenchmarkExecuteCreateEnum(b *testing.B) {
	stmt, err := prql.ParseDDL(`create enum UserRole [ 'admin', 'member', 'guest' ]`)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		cat := catalog.NewCatalog()
		exec := NewDDLExecutor(cat, nil, nil, 1)
		if err := exec.Execute(stmt); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecuteCreateTable(b *testing.B) {
	stmt, err := prql.ParseDDL(`create table users [ id: int64 primary_key, name: string not_null ]`)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		cat := catalog.NewCatalog()
		exec := NewDDLExecutor(cat, nil, nil, 1)
		if err := exec.Execute(stmt); err != nil {
			b.Fatal(err)
		}
	}
}
