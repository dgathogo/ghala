package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// FuzzResolve asserts Resolve either returns a pipeline or an error for
// arbitrary input — never a panic or hang. Inputs that fail to parse are
// skipped, so the fuzzer concentrates on the resolution stage.
func FuzzResolve(f *testing.F) {
	seeds := []string{
		"",
		"from users",
		"from users | filter status == \"active\"",
		"from users | select { id, name, location.city }",
		"from users | select !{ age, location.zip }",
		"from users | derive { x = id + 1 }",
		"from users | sort { -id, name } | take 5",
		"from users | join side:left profiles (this.id == that.user_id)",
		"from users | join profiles (==user_id)",
		"from users | join profiles (true)",
		"from users | filter (id | in 1..10)",
		"from users | filter (name | in [\"a\", \"b\"])",
		"from users | derive me = this",
		"from users | filter that.id == 1",
		"from [{a = 1}, {a = 2}] | select { a }",
		"from (from users | filter id == 1) | select { id }",
		"from users | filter id == $id",
		"from users | filter id == $1",
		"from users | filter nope == 1",
		"from users | filter this.id == that.id",
		"from users | select { x = f\"id={id}\" }",
		"from users | derive { arr = [1, 2], tup = { a = 1 } }",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		stmt, err := parser.ParsePipeline(string(data))
		if err != nil {
			return
		}
		p, err := Resolve(stmt, usersProvider())
		if err != nil {
			return
		}
		if p == nil {
			t.Fatal("Resolve returned nil pipeline and nil error")
		}
	})
}
