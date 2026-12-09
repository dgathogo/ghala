package plan_test

import (
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
)

func buildJoinTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  page.ID(2),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: false},
			{Name: "bio", Type: prql.TypeText, Nullable: true},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
			{Name: "age", Type: prql.TypeInt, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable users: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_users_org_age",
		TableName:  "users",
		RootPageID: page.ID(3),
		Unique:     false,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}, {ColumnName: "age"}},
	}); err != nil {
		t.Fatalf("AddIndex users org_age: %v", err)
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "orders",
		RootPageID:  page.ID(4),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "user_id", Type: prql.TypeInt, Nullable: false},
			{Name: "amount", Type: prql.TypeFloat, Nullable: false},
			{Name: "note", Type: prql.TypeText, Nullable: true},
			{Name: "active", Type: prql.TypeBool, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable orders: %v", err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_orders_uid",
		TableName:  "orders",
		RootPageID: page.ID(5),
		Unique:     false,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "user_id"}},
	}); err != nil {
		t.Fatalf("AddIndex orders uid: %v", err)
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "orgs",
		RootPageID:  page.ID(6),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "title", Type: prql.TypeText, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable orgs: %v", err)
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "logs",
		RootPageID:  page.ID(7),
		ClusteredPK: false,
		Columns: []catalog.ColumnDef{
			{Name: "tag", Type: prql.TypeText, Nullable: false},
			{Name: "user_id", Type: prql.TypeInt, Nullable: true},
			{Name: "payload", Type: prql.TypeBlob, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable logs: %v", err)
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return cat
}

func findNode[T plan.PhysicalNode](root plan.PhysicalNode) (T, bool) {
	var zero T
	if root == nil {
		return zero, false
	}
	if match, ok := root.(T); ok {
		return match, true
	}
	for _, ch := range root.Children() {
		if found, ok := findNode[T](ch); ok {
			return found, true
		}
	}
	return zero, false
}

func collectAllScans(node plan.PhysicalNode) []plan.PhysicalNode {
	if node == nil {
		return nil
	}
	var out []plan.PhysicalNode
	switch node.(type) {
	case *plan.PhysicalTableScan, *plan.PhysicalIndexScan, *plan.PhysicalVirtualScan, *plan.PhysicalValues:
		out = append(out, node)
	}
	for _, ch := range node.Children() {
		out = append(out, collectAllScans(ch)...)
	}
	return out
}

func TestPlanJoin_AllModesAndSources(t *testing.T) {
	cat := buildJoinTestCatalog(t)
	sides := []string{"inner", "left", "right", "full", "semi", "anti"}
	for _, side := range sides {
		q := `from users | join side:` + side + ` logs (users.id == logs.user_id)`
		p := compilePipeline(t, cat, q)
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("side %s OptimizeQuery: %v", side, err)
		}
		if side == "semi" || side == "anti" {
			if len(phys.Schema) != 5 {
				t.Fatalf("side %s schema len = %d, want 5 (left only)", side, len(phys.Schema))
			}
		} else if len(phys.Schema) != 8 {
			t.Fatalf("side %s schema len = %d, want 8 (left+right)", side, len(phys.Schema))
		}
		if !strings.Contains(phys.Explain(), "side="+side) {
			t.Fatalf("side %s Explain missing side=%s:\n%s", side, side, phys.Explain())
		}
	}

	// Subquery / CTE and inline Values relation on either side, plus virtual table.
	subQ := `
		let big_orders = (from orders | filter amount > 50.0)
		from [{ id = 1, label = "a" }] | join big_orders (this.id == big_orders.user_id) | select { label, big_orders.amount }
	`
	subPhys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, subQ),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("subquery/values join OptimizeQuery: %v", err)
	}
	if len(subPhys.Schema) != 2 {
		t.Fatalf("subquery/values join schema = %+v, want 2 cols", subPhys.Schema)
	}

	vtQ := `from users | join t = information_schema.tables (users.name == t.table_name) | select { users.id, t.table_name }`
	vtPhys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, vtQ),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("virtual table join OptimizeQuery: %v", err)
	}
	if _, ok := findNode[*plan.PhysicalVirtualScan](vtPhys.Root); !ok {
		t.Fatalf("expected PhysicalVirtualScan in:\n%s", vtPhys.Explain())
	}
}

func TestPlanJoin_OuterToInnerSimplification(t *testing.T) {
	cat := buildJoinTestCatalog(t)

	// LEFT -> INNER on strict null-rejecting conjuncts.
	for _, pred := range []string{
		`logs.tag == "err"`,
		`logs.user_id > 0`,
		`logs.tag != null`,
		`orders.active`,
	} {
		right := "logs"
		if strings.HasPrefix(pred, "orders.") {
			right = "orders"
		}
		q := `from users | join side:left ` + right + ` (users.id == ` + right + `.user_id) | filter ` + pred
		phys, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if !strings.Contains(phys.Explain(), "side=inner") {
			t.Fatalf("%q: expected simplification to inner, got:\n%s", q, phys.Explain())
		}
	}

	// LEFT must NOT simplify on non-null-rejecting predicates.
	for _, pred := range []string{
		`logs.user_id == null`,
		`(coalesce logs.user_id 1) > 0`,
		`(logs.tag == null || logs.tag == "ok")`,
		`(case [logs.tag == null => true, true => false])`,
	} {
		q := `from users | join side:left logs (users.id == logs.user_id) | filter ` + pred
		phys, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if strings.Contains(phys.Explain(), "side=inner") {
			t.Fatalf("%q: MUST NOT simplify to inner, got:\n%s", q, phys.Explain())
		}
	}

	// FULL -> LEFT, FULL -> RIGHT, FULL -> INNER.
	qFullLeft := `from users | join side:full logs (users.id == logs.user_id) | filter logs.tag == "ok"`
	pFullLeft, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qFullLeft),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pFullLeft.Explain(), "side=left") {
		t.Fatalf("FULL->LEFT got:\n%s", pFullLeft.Explain())
	}

	qFullRight := `from users | join side:full logs (users.id == logs.user_id) | filter users.age > 10`
	pFullRight, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qFullRight),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pFullRight.Explain(), "side=right") {
		t.Fatalf("FULL->RIGHT got:\n%s", pFullRight.Explain())
	}

	qFullInner := `from users | join side:full logs (users.id == logs.user_id) | filter (users.age > 10 && logs.tag == "ok")`
	pFullInner, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qFullInner),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pFullInner.Explain(), "side=inner") {
		t.Fatalf("FULL->INNER got:\n%s", pFullInner.Explain())
	}

	// RIGHT -> INNER on strict null-rejecting left filter; RIGHT stays right on l.id == null.
	qRightInner := `from logs | join side:right users (logs.user_id == users.id) | filter logs.tag == "err"`
	pRightInner, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qRightInner),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pRightInner.Explain(), "side=inner") {
		t.Fatalf("RIGHT->INNER got:\n%s", pRightInner.Explain())
	}

	qRightKeep := `from logs | join side:right users (logs.user_id == users.id) | filter logs.tag == null`
	pRightKeep, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qRightKeep),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pRightKeep.Explain(), "side=right") {
		t.Fatalf("RIGHT with == null MUST stay right:\n%s", pRightKeep.Explain())
	}
}

func TestPlanJoin_AntiJoinRecognition(t *testing.T) {
	cat := buildJoinTestCatalog(t)

	// NOT NULL column on right -> rewrites LEFT + filter r.col == null to JoinAnti!
	qAnti := `from users | join side:left orders (users.id == orders.user_id) | filter orders.id == null | select { users.id, users.name }`
	phys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qAnti),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(phys.Explain(), "side=anti") {
		t.Fatalf("expected anti-join rewrite, got:\n%s", phys.Explain())
	}

	// Nullable column on right that is NOT constrained non-null by join condition MUST NOT rewrite to anti!
	qNotAnti := `from users | join side:left orders (users.id == orders.user_id) | filter orders.note == null | select { users.id }`
	physNotAnti, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qNotAnti),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(physNotAnti.Explain(), "side=anti") {
		t.Fatalf("nullable orders.note == null MUST NOT rewrite to anti:\n%s", physNotAnti.Explain())
	}

	// Anti-join WITHOUT trailing select keeps L+R NULL-padded output schema, and nullable col constrained by equikey also rewrites to anti!
	qAntiNoSelect := `from users | join side:left logs (users.id == logs.user_id) | filter logs.user_id == null`
	pAntiNoSel, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qAntiNoSelect),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pAntiNoSel.Explain(), "side=anti") || len(pAntiNoSel.Schema) != 8 {
		t.Fatalf("anti without select: schema=%d, plan:\n%s", len(pAntiNoSel.Schema), pAntiNoSel.Explain())
	}
}

func TestPlanJoin_PushdownAndTOASTPruning(t *testing.T) {
	cat := buildJoinTestCatalog(t)

	// Left join: right-only condition in `on` pushes into right scan; left-only condition in `on` stays in Residual!
	qPush := `from users | join side:left orders (users.id == orders.user_id && orders.active == true && users.org_id == 1) | select { users.id, orders.amount }`
	phys, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qPush),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}

	// Verify TOAST/unused columns are pruned on BOTH sides:
	// users: only id (col 0) and org_id (col 3) are needed; name(1), bio(2), age(4) MUST be pruned!
	// orders: only user_id (col 1), amount (col 2), active (col 4) are needed; id(0), note(3) MUST be pruned!
	scans := collectAllScans(phys.Root)
	if len(scans) != 2 {
		t.Fatalf("expected 2 scans, got %d:\n%s", len(scans), phys.Explain())
	}
	for _, sc := range scans {
		switch s := sc.(type) {
		case *plan.PhysicalTableScan:
			if s.Table.Name == "users" && !slices.Equal(s.ProjectedCols, []uint16{0, 3}) {
				t.Fatalf("users ProjectedCols = %v, want [0 3] (skipping bio/name/age)", s.ProjectedCols)
			}
			if s.Table.Name == "orders" && !slices.Equal(s.ProjectedCols, []uint16{1, 2, 4}) {
				t.Fatalf("orders ProjectedCols = %v, want [1 2 4] (skipping id/note)", s.ProjectedCols)
			}
		case *plan.PhysicalIndexScan:
			// IndexScan seeks on user_id (col 1) via idx_orders_uid without needing col 1 in ProjectedCols;
			// only amount(2) and active(4) are decoded (skipping id(0) and note(3))!
			if s.Table.Name == "orders" && !slices.Equal(s.ProjectedCols, []uint16{2, 4}) {
				t.Fatalf("orders IndexScan ProjectedCols = %v, want [2 4]", s.ProjectedCols)
			}
		}
	}
}

func TestPlanJoin_PhysicalSelectionAndOrdering(t *testing.T) {
	cat := buildJoinTestCatalog(t)

	// 1. INLJ when left probes right ClusteredPK.
	qINLJ := `from orders | filter orders.id == 1 | join users (orders.user_id == users.id) | select { orders.id, users.name }`
	pINLJ, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qINLJ),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](pINLJ.Root); !ok {
		t.Fatalf("expected PhysicalIndexNestedLoopJoin, got:\n%s", pINLJ.Explain())
	}

	// 2. HashJoin when right has no index on join key, building on smaller bounded side.
	qHJ := `from [{ uid = 1 }, { uid = 2 }] | join logs (this.uid == logs.user_id) | select { logs.tag }`
	pHJ, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qHJ),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	hj, ok := findNode[*plan.PhysicalHashJoin](pHJ.Root)
	if !ok {
		t.Fatalf("expected PhysicalHashJoin, got:\n%s", pHJ.Explain())
	}
	if !hj.BuildLeft {
		t.Fatalf("expected BuildLeft=true for small Values left vs unbounded logs right, got:\n%s", pHJ.Explain())
	}

	// 3. NestedLoopJoin for non-equi inequality join.
	qNLJ := `from users | join logs (users.id < logs.user_id) | select { users.id, logs.tag }`
	pNLJ, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qNLJ),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findNode[*plan.PhysicalNestedLoopJoin](pNLJ.Root); !ok {
		t.Fatalf("expected PhysicalNestedLoopJoin, got:\n%s", pNLJ.Explain())
	}

	// 4. 3-way inner join reorders filtered orgs (id == 1) ahead of unbounded logs/users!
	q3 := `from logs | join users (logs.user_id == users.id) | join orgs (users.org_id == orgs.id) | filter orgs.id == 1 | select { logs.tag, orgs.title }`
	p3, err := plan.OptimizeQuery(compilePipeline(t, cat, q3), plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p3.Explain(), "pk=id=1") {
		t.Fatalf("expected pushed orgs.id == 1 bound in 3-way join:\n%s", p3.Explain())
	}
}

func TestPlanJoin_CoalesceNullRejectionAndEmptyFullJoin(t *testing.T) {
	cat := buildJoinTestCatalog(t)

	// 1. PRQL coalesce syntax (Binary TokenCoalesce) and direct Call("std.coalesce") MUST NOT
	// falsely claim null-rejection when an argument has !mustBeNull && mustNotBeTrue.
	for _, pred := range []string{
		`(coalesce (logs.tag == "ok" && users.id == 1) true)`,
		`(coalesce (logs.tag | in ["a", "b"]) true)`,
	} {
		qLeft := `from users | join side:left logs (users.id == logs.user_id) | filter ` + pred
		pLeft, err := plan.OptimizeQuery(
			compilePipeline(t, cat, qLeft),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("%q: %v", qLeft, err)
		}
		if !strings.Contains(pLeft.Explain(), "side=left") {
			t.Fatalf("%q: MUST stay side=left, got:\n%s", qLeft, pLeft.Explain())
		}

		// Same predicate in join On with filter logs.user_id == null MUST NOT rewrite to side=anti!
		qNotAnti := `from users | join side:left logs (` + pred + `) | filter logs.user_id == null`
		pNotAnti, err := plan.OptimizeQuery(
			compilePipeline(t, cat, qNotAnti),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("%q: %v", qNotAnti, err)
		}
		if strings.Contains(pNotAnti.Explain(), "side=anti") {
			t.Fatalf("%q: MUST NOT rewrite to side=anti, got:\n%s", qNotAnti, pNotAnti.Explain())
		}
	}

	// Direct IR Call("std.coalesce") cases:
	// users schema: id(0), name(1), bio(2), org_id(3), age(4)
	// logs schema: tag(5), user_id(6), payload(7)
	uCols, _ := cat.Schema("users")
	lCols, _ := cat.Schema("logs")
	stdCoalescePreds := []prql.Expr{
		&prql.Call{
			Func: "std.coalesce",
			Type: prql.TypeBool,
			Args: []prql.CallArg{
				{
					Value: &prql.Binary{
						Op: token.TokenAnd,
						Left: &prql.Binary{
							Op:    token.TokenEq,
							Left:  &prql.ColumnRef{Index: 5, Name: "logs.tag", Type: prql.TypeText},
							Right: &prql.Literal{Value: "ok", Type: prql.TypeText},
							Type:  prql.TypeBool,
						},
						Right: &prql.Binary{
							Op:    token.TokenEq,
							Left:  &prql.ColumnRef{Index: 0, Name: "users.id", Type: prql.TypeInt},
							Right: &prql.Literal{Value: int64(1), Type: prql.TypeInt},
							Type:  prql.TypeBool,
						},
						Type: prql.TypeBool,
					},
				},
				{Value: &prql.Literal{Value: true, Type: prql.TypeBool}},
			},
		},
		&prql.Call{
			Func: "std.coalesce",
			Type: prql.TypeBool,
			Args: []prql.CallArg{
				{
					Value: &prql.Call{
						Func: "std.in",
						Type: prql.TypeBool,
						Args: []prql.CallArg{
							{Value: &prql.Array{Items: []prql.Expr{
								&prql.Literal{Value: "a", Type: prql.TypeText},
								&prql.Literal{Value: "b", Type: prql.TypeText},
							}}},
							{Value: &prql.ColumnRef{Index: 5, Name: "logs.tag", Type: prql.TypeText}},
						},
					},
				},
				{Value: &prql.Literal{Value: true, Type: prql.TypeBool}},
			},
		},
	}
	for i, pred := range stdCoalescePreds {
		pipeLeft := &prql.Pipeline{
			Source:  "users",
			Columns: uCols,
			Transforms: []prql.Transform{
				&prql.Join{
					Table: "logs",
					Side:  prql.JoinLeft,
					On: &prql.Binary{
						Op:    token.TokenEq,
						Left:  &prql.ColumnRef{Index: 0, Name: "users.id", Type: prql.TypeInt},
						Right: &prql.ColumnRef{Index: 6, Name: "logs.user_id", Type: prql.TypeInt},
						Type:  prql.TypeBool,
					},
					Columns: lCols,
				},
				&prql.Filter{Predicate: pred},
			},
		}
		pLeft, err := plan.OptimizeQuery(pipeLeft, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("std.coalesce left #%d: %v", i, err)
		}
		if !strings.Contains(pLeft.Explain(), "side=left") {
			t.Fatalf("std.coalesce left #%d MUST stay side=left, got:\n%s", i, pLeft.Explain())
		}

		pipeNotAnti := &prql.Pipeline{
			Source:  "users",
			Columns: uCols,
			Transforms: []prql.Transform{
				&prql.Join{
					Table:   "logs",
					Side:    prql.JoinLeft,
					On:      pred,
					Columns: lCols,
				},
				&prql.Filter{Predicate: &prql.IsNull{
					Expr: &prql.ColumnRef{Index: 6, Name: "logs.user_id", Type: prql.TypeInt},
				}},
			},
		}
		pNotAnti, err := plan.OptimizeQuery(pipeNotAnti, plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}})
		if err != nil {
			t.Fatalf("std.coalesce not-anti #%d: %v", i, err)
		}
		if strings.Contains(pNotAnti.Explain(), "side=anti") {
			t.Fatalf("std.coalesce #%d MUST NOT rewrite to side=anti, got:\n%s", i, pNotAnti.Explain())
		}
	}

	// Both sides empty in FULL JOIN folds to PhysicalEmpty.
	qFullEmpty := `from u = (from users | filter false) | join side:full l = (from logs | filter false) (u.id == l.user_id)`
	pFullEmpty, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qFullEmpty),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pFullEmpty.Root.(*plan.PhysicalEmpty); !ok {
		t.Fatalf(
			"FULL JOIN with both sides empty = %T, want *PhysicalEmpty:\n%s",
			pFullEmpty.Root,
			pFullEmpty.Explain(),
		)
	}
}
