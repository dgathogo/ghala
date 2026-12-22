package prql

import (
	"strings"
	"testing"

	"ghala.dev/internal/prql/ir"
)

// FuzzFacade asserts every public entry point returns a result or an error for
// arbitrary input — never a panic or hang.
func FuzzFacade(f *testing.F) {
	seeds := []string{
		"",
		"from users",
		"from users | filter id == 1 | select { id, name } | take 5",
		"from users | filter id == $1 | update { name = $2 }",
		"from users | filter id == $1 | delete",
		"create table t { id = int primary_key, name = text not_null }",
		"create enum E { a = 0, b = 1 }",
		"create type T = { x = int }",
		"create index idx on t { x }",
		"drop table t",
		"drop index idx",
		"insert t [ { id = 1 } ]",
		"checkpoint",
		"vacuum",
		"begin",
		"commit",
		"rollback",
		"begin insert t [ { id = 1 } ] commit",
		"savepoint s1",
		"rollback to s1",
		`insert t [ { id = 1, name = "a" } ] on conflict id do update { name = excluded.name }`,
		`create text index idx_name on t { name }`,
		`create table child { id = int primary_key, pid = int references t(id) on delete cascade }`,
		`from users | window rolling:3 (derive { s = sum age })`,
		`from users | group {status} (aggregate { n = count, avg_age = average age })`,
		"let a = (from users | filter age > 20)\nfrom a | join orders (a.id == orders.user_id)",
		"from users | append other",
		"from users | remove other",
		"from users | intersect other",
		`from users | derive { tier = case [ age > 30 => "hi", true => "lo" ] }`,
		`backup to "snap.ghala"`,
		"explain analyze from users",
		"a == 1",
		`f"{coalesce b \"{b}\"}"`,
		`f"""{coalesce b \'a"b\'}"""`,
		"f\"{\\x23 \\\"}\n1}\"",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 4096 {
			data = data[:4096]
		}
		input := string(data)
		_, _ = Compile(input, nil)
		_, _ = CompilePipeline(input, nil)
		_, _ = CompileQuery(input, nil)
		_, _ = CompileExpr(input, nil)
		_, _ = CompileDefaultExpr(input, ir.TypeInt, "", nil)
		_, _ = CompileTableExpr(input, "t", nil, nil)
		_, _ = RenameColumnInExpr(input, "oldcol", "newcol")
		norm := NormalizeQueryWithLimit(input, 128)
		if len(norm) > 128 {
			t.Fatalf("NormalizeQueryWithLimit exceeded cap: %d > 128", len(norm))
		}
		sc := NewStatementScanner(strings.NewReader(input), 256)
		for sc.Scan() {
			if len(sc.Text()) > 256 {
				t.Fatalf("StatementScanner exceeded cap: %d > 256", len(sc.Text()))
			}
		}
		stmts, err := ParseStatements(input)
		if err == nil {
			for _, stmt := range stmts {
				_, _ = Lower(stmt, nil)
			}
		}
	})
}
