package plan_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
)

func TestPlan_RowRefSideSpanNotPushedLeft(t *testing.T) {
	cat := buildJoinTestCatalog(t)
	// Post-join filter referencing `this` (RowRef spanning both sides) must not push into left input.
	qInner := `from users | join logs (users.id == logs.user_id) | filter this != null`
	physInner, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qInner),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery inner: %v", err)
	}
	if !strings.Contains(physInner.Explain(), "residual=this != null") {
		t.Fatalf("expected inner join residual=this != null (not pushed left), got:\n%s", physInner.Explain())
	}

	qLeft := `from users | join side:left logs (users.id == logs.user_id) | filter this != null`
	physLeft, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qLeft),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery left: %v", err)
	}
	if _, isFilter := physLeft.Root.(*plan.PhysicalFilter); !isFilter {
		t.Fatalf("expected top-level PhysicalFilter above left join for RowRef `this`, got:\n%s", physLeft.Explain())
	}
}

func TestPlan_ThreeValuedFilterErrorPreservation(t *testing.T) {
	cat := buildJoinTestCatalog(t)
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"null_and_divzero", `from users | filter (null && (1 / 0 == 0))`},
		{"not_null_and_divzero", `from users | filter (!null && (1 / 0 == 0))`},
		{"gt_null_and_divzero", `from users | filter (users.age > null && (1 / users.age == 0))`},
		{
			"or_gt_null_and_divzero",
			`from users | filter ((users.age > null || users.age < null) && (1 / users.age == 0))`,
		},
		{
			"gt_null_or_pk_and_divzero",
			`from users | filter (users.age > null && (users.id == 1 || users.id == 2) && (1 / users.age == 0))`,
		},
		{
			"or_gt_null_pk_and_divzero",
			`from users | filter ((users.age > null || users.id == 1) && (1 / users.age == 0))`,
		},
		{
			"setop_gt_null_and_divzero",
			`from users | select { id, age } | append (from users | select { id, age }) | filter (age > null && (1 / age == 0))`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phys, err := plan.OptimizeQuery(
				compilePipeline(t, cat, tc.query),
				plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
			)
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", tc.name, err)
			}
			if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); isEmpty {
				t.Fatalf("%s must not collapse to PhysicalEmpty; got:\n%s", tc.name, phys.Explain())
			}
			if tc.name == "gt_null_or_pk_and_divzero" && strings.Contains(phys.Explain(), "IndexUnion") {
				t.Fatalf("%s must not pick IndexUnion; got:\n%s", tc.name, phys.Explain())
			}
			if tc.name == "or_gt_null_pk_and_divzero" && strings.Contains(phys.Explain(), "pk=") {
				t.Fatalf("%s must not narrow to PK scan; got:\n%s", tc.name, phys.Explain())
			}
		})
	}

	// Guaranteed TriFalse before a fallible RHS MUST still fold to PhysicalEmpty.
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"notnull_id_eq_null_and_divzero", `from users | filter (users.id == null && (1 / users.id == 0))`},
		{"null_and_false_and_divzero", `from users | filter (null && false && (1 / 0 == 0))`},
		{"unknown_then_false_and_divzero", `from users | filter ((users.age > null) && (users.id == null) && (1 / users.age == 0))`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phys, err := plan.OptimizeQuery(
				compilePipeline(t, cat, tc.query),
				plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
			)
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", tc.name, err)
			}
			if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); !isEmpty {
				t.Fatalf("%s should collapse to PhysicalEmpty; got:\n%s", tc.name, phys.Explain())
			}
		})
	}

	// Sequential filters where the second predicate can error must NOT merge into one && predicate.
	qSeq := `from users | filter users.age > 0 | filter (1 / users.age == 0)`
	phys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qSeq),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery seq: %v", err)
	}
	outer, ok := phys.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("expected outer PhysicalFilter, got:\n%s", phys.Explain())
	}
	if _, ok := outer.Input.(*plan.PhysicalFilter); !ok {
		t.Fatalf("expected stacked inner PhysicalFilter (not merged with &&), got:\n%s", phys.Explain())
	}
}

func TestPlan_ViewExpansionBudget(t *testing.T) {
	b := catalog.NewBuilder(1, 0)
	if err := b.AddTable(catalog.TableDef{
		Name:       "base",
		RootPageID: 2,
		Columns:    []catalog.ColumnDef{{ColumnID: 1, Name: "id", Type: ir.TypeInt, PrimaryKey: true}},
	}); err != nil {
		t.Fatal(err)
	}
	// Construct a diamond DAG of 10 views where each v_k appends v_{k-1} twice (2^10 - 1 = 1023 expansions).
	prev := "base"
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("v%d", i)
		q := fmt.Sprintf("from %s | select { id } | append (from %s | select { id })", prev, prev)
		if err := b.AddView(catalog.ViewDef{
			Name:           name,
			CanonicalQuery: q,
			Columns:        []ir.Column{{Name: "id", Type: ir.TypeInt}},
		}); err != nil {
			t.Fatal(err)
		}
		prev = name
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	_, err = plan.OptimizeQuery(
		compilePipeline(t, cat, "from v10"),
		plan.OptimizeOptions{Catalog: cat},
	)
	if !errors.Is(err, plan.ErrCyclicPlan) || !strings.Contains(err.Error(), "total view expansions") {
		t.Fatalf("diamond view DAG err = %v, want ErrCyclicPlan (total view expansions)", err)
	}
}
