package stmt

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/typemap"
)

func newStmtFuzzFixture(tb testing.TB) (*catalog.Catalog, *MockTableProvider) {
	tb.Helper()
	cat := catalog.NewCatalog()
	usersCols := []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true, IsUnique: true, IsNullable: false},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "age", TypeID: encoding.TypeInt, IsNullable: true, Check: "age >= 0"},
		{Name: "email", TypeID: encoding.TypeVarchar, IsUnique: true, IsNullable: true},
	}
	uSchema, err := cat.AddTable("users", 10, usersCols)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := cat.AddIndex("idx_users_email", uSchema.TableID, 11, true, false, []string{"email"}); err != nil {
		tb.Fatal(err)
	}

	ordersCols := []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true, IsUnique: true, IsNullable: false},
		{
			Name:       "uid",
			TypeID:     encoding.TypeInt,
			IsNullable: false,
			ForeignKey: &catalog.ForeignKey{
				RefTable:  "users",
				RefColumn: "id",
				OnDelete:  catalog.DeleteCascade,
			},
		},
	}
	if _, err := cat.AddTable("orders", 20, ordersCols); err != nil {
		tb.Fatal(err)
	}

	users := newSeededTable(tb,
		[]string{"id", "name", "age", "email"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "age", TypeID: encoding.TypeInt, IsNullable: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
		[][]any{
			{int64(1), "Alice", int64(30), "alice@example.com"},
			{int64(2), "Bob", int64(25), "bob@example.com"},
		},
	)

	orders := newSeededTable(tb,
		[]string{"id", "uid"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "uid", TypeID: encoding.TypeInt},
		},
		[][]any{
			{int64(100), int64(1)},
		},
	)

	return cat, &MockTableProvider{
		tables: map[string]*table.Table{
			"users":  users,
			"orders": orders,
		},
	}
}

// FuzzStatementExec compiles arbitrary PRQL statements and executes any valid
// DDL or DML statement against a seeded catalog and workspace. Contract: no
// panic or hang, and failed DML execution must leave the committed base tables
// completely unchanged.
func FuzzStatementExec(f *testing.F) {
	seeds := []string{
		"",
		`create table extra { id = int primary_key, v = text not_null }`,
		`create enum Role { admin = 0, guest = 1 }`,
		`create type Pt { x = int, y = int }`,
		`create index idx_u_age on users { age }`,
		`create text index idx_u_name on users { name }`,
		`drop index idx_users_email`,
		`drop table orders`,
		`alter table users add column bio text`,
		`insert users [ { id = 3, name = "Carol", age = 22, email = "c@x" } ]`,
		`insert users [ { id = 1, name = "Dup", age = -5, email = "alice@example.com" } ]`,
		`insert users [ { id = 1, name = "Alice2", age = 31, email = "alice@example.com" } ] on conflict id do update { name = excluded.name, age = excluded.age }`,
		`from users | filter id == 1 | update { age = age + 1 }`,
		`from users | filter id == 1 | update { age = -1 }`,
		`from users | filter id == 1 | delete`,
		`insert orders [ { id = 101, uid = 999 } ]`,
		`from users | filter id == 2 | update { name = "Bobby" } returning { id, name }`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, query string) {
		cat, prov := newStmtFuzzFixture(t)
		stmts, err := prql.Compile(query, typemap.NewSchemaProvider(prov, cat))
		if err != nil {
			return
		}

		ddlExec := NewDDLExecutor(cat, nil, nil, 1)
		ddlExec.Provider = prov
		dmlExec, _ := stagedDMLWithCatalog(prov, cat)

		usersBefore, _ := table.ScanAll(prov.tables["users"])
		for _, s := range stmts {
			switch st := s.(type) {
			case *prql.CreateTableStmt, *prql.CreateEnumStmt, *prql.CreateTypeStmt,
				*prql.CreateIndexStmt, *prql.DropStmt, *prql.AlterTableStmt:
				_ = ddlExec.Execute(st)
			case *prql.InsertStmt, *prql.UpdateStmt, *prql.DeleteStmt:
				if _, derr := dmlExec.Execute(st); derr != nil {
					usersAfter, _ := table.ScanAll(prov.tables["users"])
					if len(usersAfter) != len(usersBefore) {
						t.Fatalf("failed DML mutated committed users rows: before=%d after=%d (err=%v)",
							len(usersBefore), len(usersAfter), derr)
					}
					return
				}
			}
		}
	})
}
