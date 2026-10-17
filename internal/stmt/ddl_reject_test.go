package stmt

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract tests covering the DDL executor's rejection branches:
//
//   - A CREATE ENUM whose member value falls outside the 16-bit member range
//     is refused by the executor as well as by the front-end, rather than
//     silently truncated.
//   - Dropping an unknown table fails with the catalog's table-not-found
//     sentinel.
//   - Creating a table twice fails; creating a table with an unresolvable
//     column type fails without mutating the catalog.

func TestDDLExecutor_CreateEnumOutOfRangeValueRefused(t *testing.T) {
	cat := catalog.NewCatalog()
	ddl := NewDDLExecutor(cat, nil, nil, 1)

	stmt := &prql.CreateEnumStmt{
		Name: "wide",
		Members: []prql.EnumMember{
			{Name: "big", Value: 40000},
		},
	}
	if err := ddl.Execute(stmt); err == nil {
		t.Fatal("out-of-range member value accepted by the executor")
	}
	if _, ok := cat.GetEnumTypeByName("wide"); ok {
		t.Fatal("rejected enum was still registered")
	}
}

func TestDDLExecutor_DropUnknownTableFailsWithSentinel(t *testing.T) {
	cat := catalog.NewCatalog()
	ddl := NewDDLExecutor(cat, nil, nil, 1)

	stmt := compileDDL(t, cat, `drop table nothere`)
	if err := ddl.Execute(stmt); !errors.Is(err, catalog.ErrTableNotFound) {
		t.Fatalf("drop unknown table = %v, want ErrTableNotFound", err)
	}
}

func TestDDLExecutor_CreateTableRejections(t *testing.T) {
	cat := catalog.NewCatalog()
	ddl := NewDDLExecutor(cat, nil, nil, 1)

	first := compileDDL(t, cat, `create table users { id = int primary_key }`)
	if err := ddl.Execute(first); err != nil {
		t.Fatalf("first create: %v", err)
	}

	if err := ddl.Execute(first); !errors.Is(err, catalog.ErrTableAlreadyExists) {
		t.Fatalf("duplicate create = %v, want ErrTableAlreadyExists", err)
	}

	unknownType := compileDDL(t, cat, `create table broken { x = not_a_type }`)
	if err := ddl.Execute(unknownType); err == nil {
		t.Fatal("unresolvable column type accepted")
	}
	if _, ok := cat.GetTableByName("broken"); ok {
		t.Fatal("rejected table was still registered")
	}
}
