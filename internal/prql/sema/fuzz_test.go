package sema

import (
	"testing"
	"unicode/utf8"

	"ghala.dev/internal/prql/syntax"
)

// FuzzResolveExpr asserts ResolveExpr either returns an expression or an error
// for any parseable expression — never a panic or hang. ResolveExpr is the
// exported entry used for expressions outside a pipeline (e.g. DML assignment
// values) and is otherwise only reached indirectly through Resolve.
func FuzzResolveExpr(f *testing.F) {
	seeds := []string{
		"",
		"1",
		"id + 1",
		`name == "x"`,
		"location.city",
		"location.zip > 100",
		"this",
		"this.id",
		"that.id",
		"$1",
		"$id",
		"nope",
		"[1, 2, 3]",
		"{a = 1, b = 2}",
		"id | in 1..10",
		`f"id={id}"`,
		"null == null",
		"id == null",
		"a ?? b",
		"a ** b ** c",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		expr, err := syntax.ParseExpr(string(data))
		if err != nil {
			return
		}
		resolved, err := ResolveExpr(expr, usersProvider()["users"])
		if err != nil {
			return
		}
		if resolved == nil {
			t.Fatal("ResolveExpr returned nil expression and nil error")
		}
	})
}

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
		"from users | window rolling:3 (derive { s = sum age })",
		"from users | group {status} (aggregate { n = count, avg_age = average age })",
		"let a = (from users | filter age > 20)\nfrom a | join orders (a.id == orders.user_id)",
		"from users | append users",
		"from users | remove users",
		"from users | intersect users",
		`from users | derive { tier = case [ age > 30 => "hi", true => "lo" ] }`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		stmt, err := syntax.ParsePipeline(string(data))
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

func FuzzParseSeparator(f *testing.F) {
	f.Add("")
	f.Add(",")
	f.Add(";")
	f.Add("\t")
	f.Add("||")
	f.Add("\"")
	f.Add("\n")
	f.Add("\x00")
	f.Add("\xff")
	f.Add("\uFFFD")

	f.Fuzz(func(t *testing.T, s string) {
		r, err := parseCSVSeparator(s)
		if err != nil {
			return
		}
		if s == "" {
			if r != ',' {
				t.Fatalf("empty separator = %q, want ','", r)
			}
			return
		}
		if r == 0 || r == utf8.RuneError || !utf8.ValidRune(r) || r == '"' || r == '\r' || r == '\n' {
			t.Fatalf("parseCSVSeparator(%q) returned invalid separator %U", s, r)
		}
	})
}
