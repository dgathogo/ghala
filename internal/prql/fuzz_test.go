package prql

import "testing"

// FuzzFacade asserts every public entry point returns a result or an error for
// arbitrary input — never a panic or hang. The facade is thin, but it is the
// package's public contract, so it is fuzzed directly rather than only through
// the subpackages.
func FuzzFacade(f *testing.F) {
	seeds := []string{
		"",
		"from users",
		"from users | filter id == 1 | select { id, name } | take 5",
		"from users | filter id == $1 | update { name = $2 }",
		"from users | filter id == $1 | delete",
		"create table t { id = int primary_key, name = text not_null }",
		"create enum E { a = 0, b = 1 }",
		"create type T { x = int }",
		"create index idx on t { x }",
		"drop table t",
		"drop index idx",
		"insert t [ { id = 1 } ]",
		"checkpoint",
		"flush indexes",
		"begin",
		"commit",
		"rollback",
		"begin insert t [ { id = 1 } ] commit",
		"a == 1",
		"prql target:sql.postgres\nfrom t",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)
		_, _ = Compile(input, nil)
		_, _ = CompilePipeline(input, nil)
		stmts, err := ParseStatements(input)
		if err == nil {
			for _, stmt := range stmts {
				_, _ = Lower(stmt, nil)
			}
		}
	})
}
