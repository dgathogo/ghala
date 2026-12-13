package db

import (
	"strings"
	"testing"

	"ghala.dev/internal/vfs"
)

func queryExplainText(t *testing.T, r *Rows, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("explain failed: %v", err)
	}
	defer func() { _ = r.Close() }()
	if !r.Next() {
		t.Fatalf("expected explain row, err=%v", r.Err())
	}
	var s string
	if err := r.Scan(&s); err != nil {
		t.Fatalf("Scan explain: %v", err)
	}
	return s
}

func TestEngine_JoinReorderAndCostSelectionEndToEnd(t *testing.T) {
	ctx := t.Context()
	eng, err := Open(ctx, "join_cost_e2e.db", Options{
		FS:            vfs.NewMemFS(),
		PlanCacheSize: 32,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ddl := `
		create table depts { id = int primary_key, name = text not_null }
		create table items { id = int primary_key, dept_id = int not_null, score = int not_null }
		create index idx_items_score on items { score }
		create table tags { item_id = int not_null, tag = text not_null, primary_key { item_id, tag } }
		create table blocks { id = int primary_key, reason = text not_null }
	`
	if _, err := eng.Exec(ctx, ddl); err != nil {
		t.Fatalf("DDL: %v", err)
	}

	if err := eng.Update(ctx, func(wtx *WriteTx) error {
		deptSeed := `insert depts [{ id = 1, name = "eng" }, { id = 2, name = "ops" }, ` +
			`{ id = 3, name = "lab" }, { id = 4, name = "core" }]`
		if _, err := wtx.Exec(ctx, deptSeed); err != nil {
			return err
		}
		for i := 1; i <= 600; i++ {
			dept := (i % 4) + 1
			if _, err := wtx.Exec(ctx, `insert items [{ id = $1, dept_id = $2, score = $3 }]`, i, dept, i); err != nil {
				return err
			}
			for j := range 2 {
				tag := "a"
				if j == 1 {
					tag = "b"
				}
				if _, err := wtx.Exec(ctx, `insert tags [{ item_id = $1, tag = $2 }]`, i, tag); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 1. Large filtered items joining tiny 4-row depts picks HashJoin (not INLJ probing depts 500x).
	qHashTiny := `from items | filter score >= 80 | join depts (items.dept_id == depts.id) | select { items.id, depts.name }`
	rTiny, eTiny := eng.Query(ctx, "explain "+qHashTiny)
	expTiny := queryExplainText(t, rTiny, eTiny)
	if !strings.Contains(expTiny, "HashJoin") {
		t.Fatalf("expected HashJoin for items|score>=80 JOIN depts(4), got:\n%s", expTiny)
	}
	rows1, err := eng.Query(ctx, qHashTiny)
	if err != nil {
		t.Fatalf("Query qHashTiny: %v", err)
	}
	cnt1 := 0
	for rows1.Next() {
		cnt1++
	}
	_ = rows1.Close()
	if cnt1 != 521 {
		t.Fatalf("qHashTiny count = %d, want 521", cnt1)
	}

	// 2. 2-way JoinInner flip: tags (1200) joined with filtered small items (score >= 595 -> 6 rows)
	// flips small items onto Left and probes tags PK via INLJ!
	qFlip := `let small = (from items | filter score >= 595)
from tags | join small (tags.item_id == small.id) | aggregate { n = count }`
	rFlipExp, eFlipExp := eng.Query(ctx, "explain "+qFlip)
	expFlip := queryExplainText(t, rFlipExp, eFlipExp)
	if !strings.Contains(expFlip, "IndexNestedLoopJoin") {
		t.Fatalf("expected IndexNestedLoopJoin after 2-way flip, got:\n%s", expFlip)
	}
	// Left side of INLJ must scan items (not tags).
	idxItems := strings.Index(expFlip, "(items")
	idxTags := strings.Index(expFlip, "(tags")
	if idxItems < 0 || idxTags < 0 || idxItems > idxTags {
		t.Fatalf("expected items on Left (before tags) in flipped INLJ plan, got:\n%s", expFlip)
	}
	rFlip, rFlipErr := eng.Query(ctx, qFlip)
	if got := querySingleInt64(t, rFlip, rFlipErr); got != 12 {
		t.Fatalf("qFlip count = %d, want 12", got)
	}

	// 3. Anti-join against empty blocks (0 rows) chooses HashJoin(side=anti), NOT INLJ.
	qAnti := `from items | join side:left blocks (items.id == blocks.id) | filter blocks.id == null | aggregate { n = count }`
	rAntiExp, eAntiExp := eng.Query(ctx, "explain "+qAnti)
	expAnti := queryExplainText(t, rAntiExp, eAntiExp)
	if !strings.Contains(expAnti, "HashJoin(side=anti") {
		t.Fatalf("expected HashJoin(side=anti) against empty blocks, got:\n%s", expAnti)
	}
	rAnti, rAntiErr := eng.Query(ctx, qAnti)
	if got := querySingleInt64(t, rAnti, rAntiErr); got != 600 {
		t.Fatalf("qAnti count = %d, want 600", got)
	}

	// 4. PreparedStmt compiled before/after load runs cleanly and returns exact results.
	prepFlip, err := eng.Prepare(ctx, qFlip)
	if err != nil {
		t.Fatalf("Prepare qFlip: %v", err)
	}
	defer func() { _ = prepFlip.Close() }()
	pr, perr := prepFlip.Query(ctx)
	if got := querySingleInt64(t, pr, perr); got != 12 {
		t.Fatalf("PreparedStmt qFlip count = %d, want 12", got)
	}

	// Prepared selective join against empty table works before and after loading that table.
	prepPoint, err := eng.Prepare(
		ctx,
		`from blocks | filter id == $1 | join items (blocks.id == items.id) | select { blocks.reason, items.score }`,
	)
	if err != nil {
		t.Fatalf("Prepare prepPoint: %v", err)
	}
	defer func() { _ = prepPoint.Close() }()
	if _, err := eng.Exec(ctx, `insert blocks [{ id = 42, reason = "ok" }]`); err != nil {
		t.Fatalf("insert block 42: %v", err)
	}
	pr2, perr2 := prepPoint.Query(ctx, 42)
	if perr2 != nil {
		t.Fatalf("prepPoint.Query: %v", perr2)
	}
	defer func() { _ = pr2.Close() }()
	if !pr2.Next() {
		t.Fatalf("prepPoint expected 1 row, err=%v", pr2.Err())
	}
	var reason string
	var score int64
	if err := pr2.Scan(&reason, &score); err != nil {
		t.Fatalf("prepPoint Scan: %v", err)
	}
	if reason != "ok" || score != 42 {
		t.Fatalf("prepPoint = (%q, %d), want (ok, 42)", reason, score)
	}
}
