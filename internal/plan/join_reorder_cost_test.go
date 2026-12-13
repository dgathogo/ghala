package plan_test

import (
	"math"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
)

func findTableScanName(node plan.PhysicalNode) string {
	scans := collectAllScans(node)
	if len(scans) == 0 {
		return ""
	}
	switch s := scans[0].(type) {
	case *plan.PhysicalTableScan:
		return s.Table.Name
	case *plan.PhysicalIndexScan:
		return s.Table.Name
	default:
		return ""
	}
}

func TestPlanJoin_TwoWayInnerReorderAndCostModel(t *testing.T) {
	cat := buildJoinTestCatalog(t)

	// 1. 2-way JoinInner driving-leaf flip: orders (large) joined to filtered users (age == 99 filtered -> smaller).
	// Even without stats, estLogicalCard(orders) = 10000 > estLogicalCard(users|filter) = 1000,
	// so 2-way reorder puts filtered users on Left and probes orders via idx_orders_uid!
	qFlipAgg := `let small = (from users | filter age > 90)
from orders | join small (orders.user_id == small.id) | aggregate { n = count }`
	pFlipAgg, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qFlipAgg),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery flip agg: %v", err)
	}
	inlj, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](pFlipAgg.Root)
	if !ok {
		t.Fatalf("expected INLJ after 2-way reorder, got:\n%s", pFlipAgg.Explain())
	}
	if leftTbl := findTableScanName(inlj.Left); leftTbl != "users" {
		t.Fatalf("INLJ Left table = %q, want %q:\n%s", leftTbl, "users", pFlipAgg.Explain())
	}
	if rightTbl := findTableScanName(inlj.Right); rightTbl != "orders" {
		t.Fatalf("INLJ Right table = %q, want %q:\n%s", rightTbl, "orders", pFlipAgg.Explain())
	}

	// 2. Column order preservation when selecting columns after 2-way flip without explicit re-projection.
	qFlipSchema := `let small = (from users | filter age > 90)
from orders | join small (orders.user_id == small.id)`
	pFlipSchema, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qFlipSchema),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery flip schema: %v", err)
	}
	// orders has 5 cols first, then small (users) has 5 cols -> total 10 cols with orders.id first.
	if len(pFlipSchema.Schema) != 10 {
		t.Fatalf("flipped join schema len = %d, want 10", len(pFlipSchema.Schema))
	}
	if pFlipSchema.Schema[0].Name != "id" || pFlipSchema.Schema[1].Name != "user_id" ||
		pFlipSchema.Schema[5].Name != "small.id" || pFlipSchema.Schema[6].Name != "small.name" {
		t.Fatalf("flipped join schema order corrupted: %+v", pFlipSchema.Schema)
	}

	// 3. Non-inner joins MUST NOT flip Left and Right.
	for _, side := range []string{"left", "semi", "anti"} {
		qSide := `let small = (from orgs | filter id == 1)
from users | join side:` + side + ` small (users.org_id == small.id)`
		pSide, serr := plan.OptimizeQuery(
			compilePipeline(t, cat, qSide),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if serr != nil {
			t.Fatalf("OptimizeQuery side:%s: %v", side, serr)
		}
		if hj, ok := findNode[*plan.PhysicalHashJoin](pSide.Root); ok {
			if leftTbl := findTableScanName(hj.Left); leftTbl != "users" {
				t.Fatalf("side:%s flipped Left to %q:\n%s", side, leftTbl, pSide.Explain())
			}
		} else if inj, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](pSide.Root); ok {
			if leftTbl := findTableScanName(inj.Left); leftTbl != "users" {
				t.Fatalf("side:%s flipped INLJ Left to %q:\n%s", side, leftTbl, pSide.Explain())
			}
		}
	}

	// 4. Cost model with Stats:
	statsMap := map[string]plan.TableStats{
		"orders": {RowCount: 5000, LeafPages: 120, Depth: 2},
		"users":  {RowCount: 5000, LeafPages: 140, Depth: 2},
		"orgs":   {RowCount: 4, LeafPages: 1, Depth: 1},
		"logs":   {RowCount: 0, LeafPages: 1, Depth: 1},
	}
	statsProvider := func(tbl *catalog.TableDef) (plan.TableStats, bool) {
		st, ok := statsMap[tbl.Name]
		return st, ok
	}

	// 4a. Large filtered users (5000, indexed on org_id) joining tiny 4-row orgs:
	// Inner join reorders orgs(4) to Left and probes idx_users_org_age only 4 times (INLJ)!
	qTinyInner := `from users | filter age >= 20 | join orgs (users.org_id == orgs.id) | select { users.id, orgs.title }`
	pTinyInner, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qTinyInner),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery tiny inner: %v", err)
	}
	inljTiny, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](pTinyInner.Root)
	if !ok || findTableScanName(inljTiny.Left) != "orgs" {
		t.Fatalf("expected INLJ with orgs(4) reordered to Left probing users, got:\n%s", pTinyInner.Explain())
	}

	// 4a-bis. Unindexed large table (logs=5000) joining tiny 4-row orgs:
	// Reorders orgs(4) to Left and picks HashJoin(BuildLeft=true)!
	statsMap["logs"] = plan.TableStats{RowCount: 5000, LeafPages: 80, Depth: 2}
	qTinyHash := `from logs | filter user_id >= 0 | join orgs (logs.user_id == orgs.id) | select { logs.tag, orgs.title }`
	pTinyHash, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qTinyHash),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery tiny hash: %v", err)
	}
	hjTiny, ok := findNode[*plan.PhysicalHashJoin](pTinyHash.Root)
	if !ok || !hjTiny.BuildLeft || findTableScanName(hjTiny.Left) != "orgs" {
		t.Fatalf("expected HashJoin(BuildLeft=true) with orgs on Left, got:\n%s", pTinyHash.Explain())
	}

	// 4b. Left join (cannot flip) from large users (5000) into tiny orgs (4):
	// Cost model must decline INLJ and pick HashJoin building on 4-row orgs!
	qLeftTiny := `from users | join side:left orgs (users.org_id == orgs.id) | select { users.id, orgs.title }`
	pLeftTiny, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qLeftTiny),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery left tiny inner: %v", err)
	}
	hjLeft, ok := findNode[*plan.PhysicalHashJoin](pLeftTiny.Root)
	if !ok || hjLeft.BuildLeft {
		t.Fatalf("expected HashJoin(BuildLeft=false) for left join into orgs=4, got:\n%s", pLeftTiny.Explain())
	}

	// 4c. Small outer (orders | filter id == 1) into large indexed inner (users = 5000): picks INLJ.
	qPointOuter := `from orders | filter orders.id == 1 | join users (orders.user_id == users.id) | select { orders.id, users.name }`
	pPointOuter, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qPointOuter),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery point outer: %v", err)
	}
	if _, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](pPointOuter.Root); !ok {
		t.Fatalf("expected INLJ for 1-row outer -> 5000-row users, got:\n%s", pPointOuter.Explain())
	}

	// 4d. Empty inner table (RowCount == 0) with selective 1-row outer STILL picks INLJ (PreparedStmt before load!).
	statsMap["users"] = plan.TableStats{RowCount: 0, LeafPages: 1, Depth: 1}
	qPrepEmpty := `from orders | filter orders.id == $1 | join users (orders.user_id == users.id) | ` +
		`select { orders.id, users.name }`
	pPrepEmpty, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qPrepEmpty),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery empty inner selective outer: %v", err)
	}
	if _, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](pPrepEmpty.Root); !ok {
		t.Fatalf("expected INLJ for selective outer even when inner RowCount==0, got:\n%s", pPrepEmpty.Explain())
	}

	// 4e. Large outer (orders = 5000) anti-joining empty tiny inner (users = 0): picks HashJoin(side=anti), NOT INLJ!
	qAntiEmpty := `from orders | join side:left users (orders.user_id == users.id) | filter users.id == null | aggregate { n = count }`
	pAntiEmpty, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qAntiEmpty),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery anti empty inner: %v", err)
	}
	hjAnti, ok := findNode[*plan.PhysicalHashJoin](pAntiEmpty.Root)
	if !ok || !strings.Contains(pAntiEmpty.Explain(), "side=anti") {
		t.Fatalf("expected HashJoin(side=anti) when inner RowCount==0 and large outer, got:\n%s", pAntiEmpty.Explain())
	}
	_ = hjAnti

	// 4f. Equal-size large tables (5000 x 5000) with Stats picks HashJoin over 5000 INLJ probes.
	statsMap["users"] = plan.TableStats{RowCount: 5000, LeafPages: 140, Depth: 2}
	qLargeEqual := `from orders | join users (orders.user_id == users.id) | select { orders.id, users.name }`
	pLargeEqual, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qLargeEqual),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery large equal: %v", err)
	}
	if hjEq, ok := findNode[*plan.PhysicalHashJoin](pLargeEqual.Root); !ok {
		t.Fatalf("expected HashJoin for 5000x5000 unselective join with Stats, got:\n%s", pLargeEqual.Explain())
	} else if findTableScanName(hjEq.Left) != "orders" {
		// Equal-card 2-way JoinInner must deterministically keep orders on Left!
		t.Fatalf("equal-card 2-way JoinInner reordered away from orders:\n%s", pLargeEqual.Explain())
	}

	// 4g. Extreme Depth / RowCount must not int64-overflow INLJ cost calculation into selecting INLJ over HashJoin.
	statsMap["orders"] = plan.TableStats{RowCount: math.MaxInt64 / 2, LeafPages: math.MaxInt64 / 4, Depth: 32}
	statsMap["users"] = plan.TableStats{
		RowCount:  math.MaxInt64 / 2,
		LeafPages: math.MaxInt64 / 4,
		Depth:     math.MaxInt / 2,
	}
	pOverflow, err := plan.OptimizeQuery(
		compilePipeline(t, cat, `from orders | filter orders.id == 1 | join users (orders.user_id == users.id)`),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery overflow depth (1-row outer): %v", err)
	}
	// Even with absurdly large Depth returned by a custom provider, Depth is clamped so 1-row outer still probes via INLJ (not negative-wrapped or wrong).
	if _, ok := findNode[*plan.PhysicalIndexNestedLoopJoin](pOverflow.Root); !ok {
		t.Fatalf("expected clamped Depth to keep INLJ for 1-row outer, got:\n%s", pOverflow.Explain())
	}

	// With large outer and huge Depth, perProbe must remain positive so HashJoin still wins (no int64 wrap!).
	pOverflowLarge, err := plan.OptimizeQuery(
		compilePipeline(t, cat, qLargeEqual),
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}, Stats: statsProvider},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery overflow depth (large outer): %v", err)
	}
	if _, ok := findNode[*plan.PhysicalHashJoin](pOverflowLarge.Root); !ok {
		t.Fatalf("expected HashJoin (no int64 wrap on Depth/RowCount), got:\n%s", pOverflowLarge.Explain())
	}

	// 5. Join On referencing RowRef must never reorder Left and Right in 2-way JoinInner.
	qRowRef := `let small = (from users | filter age > 90)
from orders | join small (orders.user_id == small.id)`
	pRowRef := compilePipeline(t, cat, qRowRef)
	// Inject a synthetic RowRef condition into Join to ensure flattenInnerJoin preserves order.
	for i, tr := range pRowRef.Transforms {
		if jt, ok := tr.(*prql.Join); ok {
			jt.On = &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Name: "user_id", Index: 1},
				Right: &prql.RowRef{Which: "this"},
			}
			pRowRef.Transforms[i] = jt
		}
	}
	pRowRefOpt, err := plan.OptimizeQuery(
		pRowRef,
		plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
	)
	if err != nil {
		t.Fatalf("OptimizeQuery RowRef: %v", err)
	}
	if nlj, ok := findNode[*plan.PhysicalNestedLoopJoin](pRowRefOpt.Root); !ok ||
		findTableScanName(nlj.Left) != "orders" {
		t.Fatalf("expected RowRef 2-way join to stay non-flipped on NestedLoopJoin, got:\n%s", pRowRefOpt.Explain())
	}
}
