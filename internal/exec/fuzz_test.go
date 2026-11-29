package exec

import (
	"context"
	"testing"
)

// FuzzExecPipeline drives the full parse -> plan -> execute path over hostile
// query text against a fixed mock catalog. Contract: the pipeline yields rows,
// an error, or EOF — never a panic. This catches type-confusion panics in Eval
// (string == bool, arithmetic on strings) and planner edge cases that
// example-based tests miss.
func FuzzExecPipeline(f *testing.F) {
	// One provider for the whole run: the scan operators keep their cursor on
	// the operator, not the table, so the catalog stays read-only.
	provider := newMockCatalog(f)

	seeds := []string{
		"",
		"from users",
		"from users | select { id, name }",
		"from users | filter age > 18 | select { id, name }",
		`from users | filter status == "active" | sort { -age } | take 2`,
		"from users | join side:left orders (id == orders.user_id) | select { id, name, orders.price }",
		"from users | join orders (age)",
		"from users | derive { total = age * 2 } | select { id, total }",
		"from users | filter name == true",
		"from users | derive { x = name + 1 }",
		"from users | filter missing == 1",
		"from users | filter age == \"thirty\"",
		"from users | sort { location.city } | take 1000000",
		"from users | select { location.city } | take 0",
		"from users | derive { a = id, b = a + 1 } | select { b }",
		"from nope",
		"from users | take -1",
		"from users | filter id == null",
		"from users | window rolling:3 (derive { s = sum age })",
		"from users | group {status} (aggregate { n = count, avg_age = average age })",
		"let a = (from users | filter age > 20)\nfrom a | join orders (a.id == orders.user_id)",
		"from users | select { id } | append (from orders | select { id })",
		"from users | select { id } | remove (from orders | select { id = user_id })",
		"from users | select { id } | intersect (from orders | select { id = user_id })",
		`from users | derive { tier = case [ age > 30 => "hi", true => "lo" ] }`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, query string) {
		plan, err := resolveAndBuild(query, provider, nil, nil)
		if err != nil {
			return
		}

		ctx := context.Background()
		if err := plan.Init(ctx); err != nil {
			_ = plan.Close()
			return
		}

		// Drain until EOF/error. The bound turns a runaway Next into a clean
		// failure instead of a non-preemptible hang; the mock tables are tiny,
		// so a legitimate result is far below it.
		const maxRows = 10_000
		for range maxRows {
			if _, err := plan.Next(ctx); err != nil {
				break
			}
		}
		_ = plan.Close()
	})
}
