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
		`from users | filter (text.search "abc")`,
		`backup to "snap.ghala"`,
		"explain analyze from users",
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
