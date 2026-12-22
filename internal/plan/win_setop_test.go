package plan_test

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
)

func hasWindowNode(n plan.PhysicalNode) *plan.PhysicalWindow {
	if n == nil {
		return nil
	}
	if w, ok := n.(*plan.PhysicalWindow); ok {
		return w
	}
	for _, ch := range n.Children() {
		if w := hasWindowNode(ch); w != nil {
			return w
		}
	}
	return nil
}

func hasSetOpNode(n plan.PhysicalNode) *plan.PhysicalSetOp {
	if n == nil {
		return nil
	}
	if s, ok := n.(*plan.PhysicalSetOp); ok {
		return s
	}
	for _, ch := range n.Children() {
		if s := hasSetOpNode(ch); s != nil {
			return s
		}
	}
	return nil
}

func collectPhysicalScans(n plan.PhysicalNode) []plan.PhysicalNode {
	if n == nil {
		return nil
	}
	switch n.(type) {
	case *plan.PhysicalTableScan, *plan.PhysicalIndexScan, *plan.PhysicalValues:
		return []plan.PhysicalNode{n}
	}
	var out []plan.PhysicalNode
	for _, ch := range n.Children() {
		out = append(out, collectPhysicalScans(ch)...)
	}
	return out
}

func scanProjectedCols(n plan.PhysicalNode) []uint16 {
	switch s := n.(type) {
	case *plan.PhysicalTableScan:
		return s.ProjectedCols
	case *plan.PhysicalIndexScan:
		return s.ProjectedCols
	case *plan.PhysicalValues:
		return s.ProjectedCols
	default:
		return nil
	}
}

func TestPlanWindow_PartitionKeyPushdownAndShortCircuit(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// Partition-key conjunct (org_id == 5) pushes below Window+Sort into IndexScan;
	// window-result conjunct (rn <= 2) stays above Window.
	q := `from users | group { org_id } (sort { age } | derive { rn = row_number } | filter (org_id == 5 && rn <= 2))`
	phys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, q),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery: %v", err)
	}
	topFilter, ok := phys.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("root = %T, want *plan.PhysicalFilter:\n%s", phys.Root, phys.Explain())
	}
	win, ok := topFilter.Input.(*plan.PhysicalWindow)
	if !ok {
		t.Fatalf("filter input = %T, want *plan.PhysicalWindow:\n%s", topFilter.Input, phys.Explain())
	}
	idxScan, ok := win.Input.(*plan.PhysicalIndexScan)
	if !ok {
		t.Fatalf("window input = %T, want *plan.PhysicalIndexScan (pushed org_id==5 + age sort):\n%s",
			win.Input, phys.Explain())
	}
	if len(idxScan.KeyBounds) != 1 || idxScan.KeyBounds[0].ColumnName != "org_id" {
		t.Fatalf("expected org_id KeyBound, got %+v", idxScan.KeyBounds)
	}

	// Short-circuit safety: (1 / (org_id - 5)) > 0 after rn > 1 MUST NOT push below Window.
	qSC := `from users | group { org_id } (derive { rn = row_number } | filter (org_id == 5 && rn > 1 && (1 / (org_id - 5)) > 0))`
	physSC, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qSC),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery short-circuit: %v", err)
	}
	topSC, ok := physSC.Root.(*plan.PhysicalFilter)
	if !ok {
		t.Fatalf("short-circuit root = %T, want *plan.PhysicalFilter:\n%s", physSC.Root, physSC.Explain())
	}
	if _, ok := topSC.Predicate.(*ir.Binary); !ok {
		t.Fatalf("expected residual Binary AND above window, got %T", topSC.Predicate)
	}
	winSC := hasWindowNode(physSC.Root)
	if winSC == nil {
		t.Fatalf("expected PhysicalWindow:\n%s", physSC.Explain())
	}
	if _, isIdx := winSC.Input.(*plan.PhysicalIndexScan); !isIdx {
		t.Fatalf("expected org_id==5 pushed to IndexScan, got %T:\n%s", winSC.Input, physSC.Explain())
	}

	// Composite post-window expression: `diff = age - lag age` emits Window + Select.
	// Partition key filter `org_id == 2` pushes through BOTH Select and Window.
	qComp := `from users | group { org_id } (sort { id } | derive { diff = age - (lag age) } | filter (org_id == 2 && diff > 0))`
	physComp, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qComp),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery composite: %v", err)
	}
	winComp := hasWindowNode(physComp.Root)
	if winComp == nil {
		t.Fatalf("expected PhysicalWindow:\n%s", physComp.Explain())
	}
	if scans := collectPhysicalScans(winComp.Input); len(scans) != 1 {
		t.Fatalf("expected 1 scan below window, got %d", len(scans))
	} else if _, isIdx := scans[0].(*plan.PhysicalIndexScan); !isIdx {
		t.Fatalf("expected IndexScan from pushed org_id==2 below composite window, got %T:\n%s",
			scans[0], physComp.Explain())
	}

	// Unpartitioned window filter MUST stay above PhysicalWindow.
	qUnpart := `from users | sort { id } | derive { rn = row_number } | filter id == 1`
	physUnpart, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qUnpart),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery unpartitioned: %v", err)
	}
	if _, ok := physUnpart.Root.(*plan.PhysicalFilter); !ok {
		t.Fatalf("unpartitioned filter must stay above Window, got %T:\n%s", physUnpart.Root, physUnpart.Explain())
	}

	// Overwritten partition key column MUST NOT push.
	qOverwrite := `from users | group { org_id } (derive { org_id = count org_id } | filter org_id == 3)`
	physOW, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qOverwrite),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery overwrite: %v", err)
	}
	if _, ok := physOW.Root.(*plan.PhysicalFilter); !ok {
		t.Fatalf("overwritten partition key filter must stay above Window, got %T:\n%s",
			physOW.Root, physOW.Explain())
	}
}

func TestPlanWindow_ColumnPruningAndTOASTSkipping(t *testing.T) {
	cat := buildAggTestCatalog(t)
	// users columns: 0=id, 1=bio(text/TOAST), 2=age, 3=avatar(blob/TOAST), 4=org_id, 5=score, 6=role.
	q := `from users | group { org_id } (sort { id } | window rolling:2 (derive { s = sum age })) | select { id, s }`
	phys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, q),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery: %v", err)
	}
	scans := collectPhysicalScans(phys.Root)
	if len(scans) != 1 {
		t.Fatalf("scans = %d, want 1", len(scans))
	}
	proj := scanProjectedCols(scans[0])
	// Need id(0), age(2), org_id(4); MUST skip bio(1), avatar(3), score(5), role(6).
	wantProj := []uint16{0, 2, 4}
	if !slices.Equal(proj, wantProj) {
		t.Fatalf("ProjectedCols = %v, want %v (TOAST columns bio/avatar must be pruned):\n%s",
			proj, wantProj, phys.Explain())
	}
	if len(phys.Schema) != 2 || phys.Schema[0].Name != "id" || phys.Schema[1].Name != "s" {
		t.Fatalf("output schema = %+v, want [id, s]", phys.Schema)
	}
}

func TestPlanWindow_EmptyInput(t *testing.T) {
	cat := buildAggTestCatalog(t)
	for _, q := range []string{
		`from users | filter (id > 10 && id < 5) | group { org_id } (derive { rn = row_number })`,
		`from users | filter (id > 10 && id < 5) | derive { rn = row_number }`,
	} {
		phys, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		if _, isEmpty := phys.Root.(*plan.PhysicalEmpty); !isEmpty {
			t.Fatalf("%q: root = %T, want *plan.PhysicalEmpty:\n%s", q, phys.Root, phys.Explain())
		}
	}
}

func TestPlanSetOp_SchemaAlignmentAndByName(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// int + float widening, null + text reconciliation.
	pWiden := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{
				{Name: "a", Type: ir.TypeInt},
				{Name: "b", Type: ir.TypeNull},
			},
			Rows: [][]ir.Expr{
				{&ir.Literal{Value: int64(1), Type: ir.TypeInt}, &ir.Literal{Value: nil, Type: ir.TypeNull}},
			},
		},
		Columns: []ir.Column{
			{Name: "a", Type: ir.TypeInt},
			{Name: "b", Type: ir.TypeNull},
		},
		Transforms: []ir.Transform{
			&ir.SetOp{
				Kind: "append",
				Relation: &ir.Pipeline{
					Relation: &ir.Relation{
						Columns: []ir.Column{
							{Name: "a", Type: ir.TypeFloat},
							{Name: "b", Type: ir.TypeText},
						},
						Rows: [][]ir.Expr{
							{
								&ir.Literal{Value: 2.5, Type: ir.TypeFloat},
								&ir.Literal{Value: "ok", Type: ir.TypeText},
							},
						},
					},
					Columns: []ir.Column{
						{Name: "a", Type: ir.TypeFloat},
						{Name: "b", Type: ir.TypeText},
					},
				},
			},
		},
	}
	phys, err := plan.OptimizeQuery(pWiden, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery widen: %v", err)
	}
	if len(phys.Schema) != 2 || phys.Schema[0].Type != ir.TypeFloat || phys.Schema[1].Type != ir.TypeText {
		t.Fatalf("widened schema = %+v, want [float, text]", phys.Schema)
	}

	// Type mismatch returns ErrInvalidPlan.
	pMismatch := compilePipeline(t, cat, `from users | select { id, bio } | append (from users | select { bio, id })`)
	if _, err := plan.OptimizeQuery(
		pMismatch,
		plan.OptimizeOptions{Catalog: cat},
	); !errors.Is(
		err,
		plan.ErrInvalidPlan,
	) {
		t.Fatalf("type mismatch err = %v, want ErrInvalidPlan", err)
	}

	// Column count mismatch returns ErrInvalidPlan.
	pCountMismatch := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{Name: "id", Type: ir.TypeInt}},
		},
		Columns: []ir.Column{{Name: "id", Type: ir.TypeInt}},
		Transforms: []ir.Transform{
			&ir.SetOp{
				Kind: "remove",
				Relation: &ir.Pipeline{
					Relation: &ir.Relation{
						Columns: []ir.Column{{Name: "id", Type: ir.TypeInt}, {Name: "age", Type: ir.TypeInt}},
					},
					Columns: []ir.Column{{Name: "id", Type: ir.TypeInt}, {Name: "age", Type: ir.TypeInt}},
				},
			},
		},
	}
	if _, err := plan.OptimizeQuery(
		pCountMismatch,
		plan.OptimizeOptions{Catalog: cat},
	); !errors.Is(
		err,
		plan.ErrInvalidPlan,
	) {
		t.Fatalf("count mismatch err = %v, want ErrInvalidPlan", err)
	}

	// append by:name aligns columns by name and widens.
	pByName := compilePipeline(
		t,
		cat,
		`from users | select { id, age } | append by:name (from users | select { score, id })`,
	)
	physBN, err := plan.OptimizeQuery(pByName, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery by:name: %v", err)
	}
	so := hasSetOpNode(physBN.Root)
	if so == nil || !so.ByName {
		t.Fatalf("expected PhysicalSetOp{ByName: true}, got:\n%s", physBN.Explain())
	}
	if len(physBN.Schema) != 3 {
		t.Fatalf("by:name schema len = %d, want 3 (id, age, score)", len(physBN.Schema))
	}
	if !slices.Equal(so.LeftMap, []int{0, 1, -1}) || !slices.Equal(so.RightMap, []int{1, -1, 0}) {
		t.Fatalf("by:name maps = (%v, %v), want ([0,1,-1], [1,-1,0])", so.LeftMap, so.RightMap)
	}
}

func TestPlanSetOp_PruningInvariant(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// Append allows pruning unreferenced columns from BOTH branches (skipping TOAST bio/avatar).
	qAppend := `from users | select { id, age, bio } | append (from users | select { id, age, bio }) | select { id }`
	physApp, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qAppend),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery append prune: %v", err)
	}
	for i, sc := range collectPhysicalScans(physApp.Root) {
		if got := scanProjectedCols(sc); !slices.Equal(got, []uint16{0}) {
			t.Fatalf("append scan %d ProjectedCols = %v, want [0] (bio/age pruned)", i, got)
		}
	}

	// Remove and Intersect MUST NEVER drop equality-determining columns even when upstream Select projects subset.
	for _, opName := range []string{"remove", "intersect"} {
		q := `from users | select { id, age, bio } | ` + opName + ` (from users | select { id, age, bio }) | select { id }`
		phys, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery %s prune: %v", opName, err)
		}
		scans := collectPhysicalScans(phys.Root)
		if len(scans) != 2 {
			t.Fatalf("%s scans = %d, want 2", opName, len(scans))
		}
		for i, sc := range scans {
			if got := scanProjectedCols(sc); !slices.Equal(got, []uint16{0, 1, 2}) {
				t.Fatalf("%s scan %d ProjectedCols = %v, want [0, 1, 2] (must preserve equality cols!)",
					opName, i, got)
			}
		}
	}
}

func TestPlanSetOp_EmptyPropagation(t *testing.T) {
	cat := buildAggTestCatalog(t)
	cases := []struct {
		query     string
		wantEmpty bool
		wantSetOp bool
	}{
		// Append(Empty, R) -> R
		{
			`from users | filter (id > 10 && id < 5) | select { id, age } | append (from users | select { id, age })`,
			false,
			false,
		},
		// Append(L, Empty) -> L
		{
			`from users | select { id, age } | append (from users | filter (id > 10 && id < 5) | select { id, age })`,
			false,
			false,
		},
		// Remove(Empty, R) -> Empty
		{
			`from users | filter (id > 10 && id < 5) | select { id, age } | remove (from users | select { id, age })`,
			true,
			false,
		},
		// Remove(L, Empty) -> L
		{
			`from users | select { id, age } | remove (from users | filter (id > 10 && id < 5) | select { id, age })`,
			false,
			false,
		},
		// Intersect(Empty, R) -> Empty
		{
			`from users | filter (id > 10 && id < 5) | select { id, age } | intersect (from users | select { id, age })`,
			true,
			false,
		},
		// Intersect(L, Empty) -> Empty
		{
			`from users | select { id, age } | intersect (from users | filter (id > 10 && id < 5) | select { id, age })`,
			true,
			false,
		},
	}
	for _, tc := range cases {
		phys, err := plan.OptimizeQuery(
			compilePipeline(t, cat, tc.query),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", tc.query, err)
		}
		_, isEmpty := phys.Root.(*plan.PhysicalEmpty)
		if isEmpty != tc.wantEmpty {
			t.Errorf("%q: isEmpty=%v, want %v\n%s", tc.query, isEmpty, tc.wantEmpty, phys.Explain())
		}
		if hasSO := hasSetOpNode(phys.Root) != nil; hasSO != tc.wantSetOp {
			t.Errorf("%q: hasSetOp=%v, want %v\n%s", tc.query, hasSO, tc.wantSetOp, phys.Explain())
		}
	}
}

func TestPlanSetOp_FilterPushdown(t *testing.T) {
	cat := buildAggTestCatalog(t)

	// Pure conjuncts push into BOTH branches for append, remove, intersect.
	for _, opName := range []string{"append", "remove", "intersect"} {
		q := `from users | select { id, org_id } | ` + opName + ` (from users | select { id, org_id }) | filter id == 7`
		phys, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(%s): %v", opName, err)
		}
		so, ok := phys.Root.(*plan.PhysicalSetOp)
		if !ok {
			t.Fatalf("%s root = %T, want *plan.PhysicalSetOp (filter pushed):\n%s",
				opName, phys.Root, phys.Explain())
		}
		scans := collectPhysicalScans(so)
		if len(scans) != 2 {
			t.Fatalf("%s scans = %d, want 2", opName, len(scans))
		}
		for i, sc := range scans {
			ts, ok := sc.(*plan.PhysicalTableScan)
			if !ok || ts.RowKeyRange == nil || !ts.RowKeyRange.IsExact {
				t.Fatalf("%s scan %d = %T (range=%+v), want exact TableScan PK bound", opName, i, sc, ts)
			}
		}
	}

	// append by:name filter on right-only column collapses Left to Empty -> eliminates Append.
	qBN := `from users | select { id } | append by:name (from users | select { id, bio }) | filter bio == "alice"`
	physBN, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qBN),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery by:name filter: %v", err)
	}
	if hasSetOpNode(physBN.Root) != nil {
		t.Fatalf("expected Left branch to fold to Empty and eliminate Append, got:\n%s", physBN.Explain())
	}
	if !strings.Contains(physBN.Explain(), "alice") {
		t.Fatalf("expected pushed bio==\"alice\" in plan, got:\n%s", physBN.Explain())
	}

	// Widened int + float filter pushdown: safe small comparison pushes into both branches,
	// while arithmetic / >= 2^53 stays above SetOp.
	pWidenFilter := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{Name: "x", Type: ir.TypeInt}},
			Rows:    [][]ir.Expr{{&ir.Literal{Value: int64(10), Type: ir.TypeInt}}},
		},
		Columns: []ir.Column{{Name: "x", Type: ir.TypeInt}},
		Transforms: []ir.Transform{
			&ir.SetOp{
				Kind: "append",
				Relation: &ir.Pipeline{
					Relation: &ir.Relation{
						Columns: []ir.Column{{Name: "x", Type: ir.TypeFloat}},
						Rows:    [][]ir.Expr{{&ir.Literal{Value: 10.5, Type: ir.TypeFloat}}},
					},
					Columns: []ir.Column{{Name: "x", Type: ir.TypeFloat}},
				},
			},
			&ir.Filter{
				Predicate: &ir.Binary{
					Op:    token.TokenGt,
					Left:  &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeFloat},
					Right: &ir.Literal{Value: 5.5, Type: ir.TypeFloat},
					Type:  ir.TypeBool,
				},
			},
		},
	}
	physWF, err := plan.OptimizeQuery(pWidenFilter, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery widen filter: %v", err)
	}
	if _, ok := physWF.Root.(*plan.PhysicalSetOp); !ok {
		t.Fatalf("expected safe widened comparison to push below SetOp, got:\n%s", physWF.Explain())
	}
}

func TestSetOp_WidenedIntComparisonBoundaries(t *testing.T) {
	cat := buildTestCatalog(t)
	makeWiden := func(pred ir.Expr) *ir.Pipeline {
		return &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{{Name: "x", Type: ir.TypeInt}, {Name: "y", Type: ir.TypeInt}},
				Rows: [][]ir.Expr{{
					&ir.Literal{Value: int64(10), Type: ir.TypeInt},
					&ir.Literal{Value: int64(5), Type: ir.TypeInt},
				}},
			},
			Columns: []ir.Column{{Name: "x", Type: ir.TypeInt}, {Name: "y", Type: ir.TypeInt}},
			Transforms: []ir.Transform{
				&ir.SetOp{
					Kind: "append",
					Relation: &ir.Pipeline{
						Relation: &ir.Relation{
							Columns: []ir.Column{{Name: "x", Type: ir.TypeFloat}, {Name: "y", Type: ir.TypeInt}},
							Rows: [][]ir.Expr{{
								&ir.Literal{Value: 10.5, Type: ir.TypeFloat},
								&ir.Literal{Value: int64(5), Type: ir.TypeInt},
							}},
						},
						Columns: []ir.Column{{Name: "x", Type: ir.TypeFloat}, {Name: "y", Type: ir.TypeInt}},
					},
				},
				&ir.Filter{Predicate: pred},
			},
		}
	}
	xRef := func() *ir.ColumnRef { return &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeFloat} }
	yRef := func() *ir.ColumnRef { return &ir.ColumnRef{Index: 1, Name: "y", Type: ir.TypeInt} }
	fLit := func(v float64) *ir.Literal { return &ir.Literal{Value: v, Type: ir.TypeFloat} }

	for _, tc := range []struct {
		name     string
		pred     ir.Expr
		wantPush bool
	}{
		{"eq_2pow53_stay", &ir.Binary{Op: token.TokenEq, Left: xRef(), Right: fLit(1 << 53), Type: ir.TypeBool}, false},
		{
			"eq_neg2pow53_stay",
			&ir.Binary{Op: token.TokenEq, Left: xRef(), Right: fLit(-(1 << 53)), Type: ir.TypeBool},
			false,
		},
		{"eq_nan_stay", &ir.Binary{Op: token.TokenEq, Left: xRef(), Right: fLit(math.NaN()), Type: ir.TypeBool}, false},
		{
			"eq_pos_inf_stay",
			&ir.Binary{Op: token.TokenEq, Left: xRef(), Right: fLit(math.Inf(1)), Type: ir.TypeBool},
			false,
		},
		{
			"arith_stay",
			&ir.Binary{
				Op: token.TokenGt,
				Left: &ir.Binary{
					Op:    token.TokenPlus,
					Left:  xRef(),
					Right: &ir.Literal{Value: int64(1), Type: ir.TypeInt},
					Type:  ir.TypeFloat,
				},
				Right: fLit(5),
				Type:  ir.TypeBool,
			},
			false,
		},
		{"col_vs_col_stay", &ir.Binary{Op: token.TokenEq, Left: xRef(), Right: yRef(), Type: ir.TypeBool}, false},
		{
			"param_stay",
			&ir.Binary{Op: token.TokenEq, Left: xRef(), Right: &ir.Param{Index: 0, Type: ir.TypeFloat}, Type: ir.TypeBool},
			false,
		},
		{
			"int_lit_push",
			&ir.Binary{Op: token.TokenGt, Left: xRef(), Right: &ir.Literal{Value: int64(5), Type: ir.TypeInt}, Type: ir.TypeBool},
			true,
		},
		{"flipped_lit_push", &ir.Binary{Op: token.TokenLt, Left: fLit(5.5), Right: xRef(), Type: ir.TypeBool}, true},
		{"is_null_push", &ir.IsNull{Expr: xRef(), Not: true}, true},
		{
			"std_eq_push",
			&ir.Call{Func: "std.eq", Args: []ir.CallArg{{Value: xRef()}, {Value: fLit(10.0)}}, Type: ir.TypeBool},
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phys, err := plan.OptimizeQuery(
				makeWiden(tc.pred),
				plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
			)
			if err != nil {
				t.Fatalf("OptimizeQuery(%s): %v", tc.name, err)
			}
			_, topFilter := phys.Root.(*plan.PhysicalFilter)
			if tc.wantPush && topFilter {
				t.Fatalf("%s expected push below SetOp, got:\n%s", tc.name, phys.Explain())
			}
			if !tc.wantPush && !topFilter {
				t.Fatalf("%s expected PhysicalFilter above SetOp, got:\n%s", tc.name, phys.Explain())
			}
		})
	}
}
