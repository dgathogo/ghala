package plan_test

import (
	"testing"

	"ghala.dev/internal/plan"
)

func TestPlan_LimitHintPropagation(t *testing.T) {
	cat := buildJoinTestCatalog(t)
	opt := func(q string) *plan.PhysicalPlan {
		t.Helper()
		p, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		return p
	}

	// 1. Direct take pushes exact LimitHint into PhysicalTableScan.
	p1 := opt(`from users | take 10`)
	ts1, ok := findNode[*plan.PhysicalTableScan](p1.Root)
	if !ok {
		t.Fatalf("expected TableScan:\n%s", p1.Explain())
	}
	if ts1.LimitHint != 10 || ts1.BatchSizeHint != 0 {
		t.Fatalf("take 10 hints = (%d, %d), want (10, 0)", ts1.LimitHint, ts1.BatchSizeHint)
	}

	// 2. Pushes through PhysicalProject (from select).
	p2 := opt(`from users | select { id, name } | take 10`)
	ts2, ok := findNode[*plan.PhysicalTableScan](p2.Root)
	if !ok || ts2.LimitHint != 10 || ts2.BatchSizeHint != 0 {
		t.Fatalf("select+take hints = %+v:\n%s", ts2, p2.Explain())
	}

	// 3. Offset + Limit window pushes Offset+Limit into TableScan.
	p3 := opt(`from users | take 5..14`)
	ts3, ok := findNode[*plan.PhysicalTableScan](p3.Root)
	if !ok || ts3.LimitHint != 14 || ts3.BatchSizeHint != 0 {
		t.Fatalf("take 5..14 hints = %+v, want LimitHint=14:\n%s", ts3, p3.Explain())
	}

	// 4. Residual Filter clears exact LimitHint and propagates adaptive BatchSizeHint.
	p4 := opt(`from users | filter age > 20 | take 10`)
	ts4, ok := findNode[*plan.PhysicalTableScan](p4.Root)
	if !ok || ts4.LimitHint != 0 || ts4.BatchSizeHint <= 0 || ts4.BatchSizeHint > 256 {
		t.Fatalf("filter+take hints = (%d, %d), want (0, 1..256):\n%s", ts4.LimitHint, ts4.BatchSizeHint, p4.Explain())
	}

	// 5. IndexScan sorted take gets exact LimitHint.
	p5 := opt(`from users | sort { org_id } | take 10`)
	is5, ok := findNode[*plan.PhysicalIndexScan](p5.Root)
	if !ok || is5.LimitHint != 10 || is5.BatchSizeHint != 0 {
		t.Fatalf("index sort+take hints = %+v, want LimitHint=10:\n%s", is5, p5.Explain())
	}

	// 6. Parameterized limit must NOT propagate LimitHint or BatchSizeHint.
	p6 := opt(`from users | take $1`)
	ts6, ok := findNode[*plan.PhysicalTableScan](p6.Root)
	if !ok || ts6.LimitHint != 0 || ts6.BatchSizeHint != 0 {
		t.Fatalf("param take hints = (%d, %d), want (0, 0)", ts6.LimitHint, ts6.BatchSizeHint)
	}

	// 7. Unbounded offset (take 5..) must NOT propagate LimitHint.
	p7 := opt(`from users | take 5..`)
	ts7, ok := findNode[*plan.PhysicalTableScan](p7.Root)
	if !ok || ts7.LimitHint != 0 || ts7.BatchSizeHint != 0 {
		t.Fatalf("take 5.. hints = (%d, %d), want (0, 0)", ts7.LimitHint, ts7.BatchSizeHint)
	}

	// 8. Join outer branch receives LimitHint=2; inner branch keeps LimitHint=0.
	p8 := opt(`from users | take 2 | join logs (users.id < logs.user_id) | select { users.id, logs.tag }`)
	scans8 := collectAllScans(p8.Root)
	if len(scans8) != 2 {
		t.Fatalf("expected 2 scans, got %d:\n%s", len(scans8), p8.Explain())
	}
	scanInfo := func(n plan.PhysicalNode) (tbl string, limit int64, batch int) {
		switch s := n.(type) {
		case *plan.PhysicalTableScan:
			return s.Table.Name, s.LimitHint, s.BatchSizeHint
		case *plan.PhysicalIndexScan:
			return s.Table.Name, s.LimitHint, s.BatchSizeHint
		default:
			t.Fatalf("unexpected scan node %T", n)
			return "", 0, 0
		}
	}
	lTbl, lLim, _ := scanInfo(scans8[0])
	rTbl, rLim, rBatch := scanInfo(scans8[1])
	if lTbl != "users" || lLim != 2 {
		t.Fatalf("join outer scan = %s LimitHint=%d, want users LimitHint=2", lTbl, lLim)
	}
	if rTbl != "logs" || rLim != 0 || rBatch != 0 {
		t.Fatalf("join inner scan hints = (%d, %d), want (0, 0)", rLim, rBatch)
	}

	// 9. Blocking Aggregate/TopN above scan clears LimitHint.
	p9 := opt(`from users | group { org_id } (aggregate { c = count }) | take 3`)
	scans9 := collectAllScans(p9.Root)
	if len(scans9) != 1 {
		t.Fatalf("expected 1 scan:\n%s", p9.Explain())
	}
	_, lim9, batch9 := scanInfo(scans9[0])
	if lim9 != 0 || batch9 != 0 {
		t.Fatalf("agg+take hints = (%d, %d), want (0, 0):\n%s", lim9, batch9, p9.Explain())
	}
	p10 := opt(`from users | sort { name } | take 3`)
	ts10, ok := findNode[*plan.PhysicalTableScan](p10.Root)
	if !ok || ts10.LimitHint != 0 || ts10.BatchSizeHint != 0 {
		t.Fatalf("topN hints = (%d, %d), want (0, 0):\n%s", ts10.LimitHint, ts10.BatchSizeHint, p10.Explain())
	}

	// 10. IndexUnion branch scans clear LimitHint and BatchSizeHint.
	p11 := opt(`from users | filter users.id == 1 || users.org_id == 2 | take 2`)
	iu, ok := findNode[*plan.PhysicalIndexUnion](p11.Root)
	if !ok {
		t.Fatalf("expected PhysicalIndexUnion:\n%s", p11.Explain())
	}
	for i, br := range iu.Branches {
		for _, s := range collectAllScans(br) {
			switch st := s.(type) {
			case *plan.PhysicalTableScan:
				if st.LimitHint != 0 || st.BatchSizeHint != 0 {
					t.Fatalf("IndexUnion branch %d TableScan hints = (%d, %d), want (0, 0)",
						i, st.LimitHint, st.BatchSizeHint)
				}
			case *plan.PhysicalIndexScan:
				if st.LimitHint != 0 || st.BatchSizeHint != 0 {
					t.Fatalf("IndexUnion branch %d IndexScan hints = (%d, %d), want (0, 0)",
						i, st.LimitHint, st.BatchSizeHint)
				}
			}
		}
	}
}
