package exec

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/table"
)

func buildBoundedRangeTable(t *testing.T) *table.Table {
	t.Helper()
	rows := make([][]any, 0, 10)
	for i := 1; i <= 10; i++ {
		rows = append(rows, []any{int64(i * 10), int64(i), "r"})
	}
	tbl := newSeededTable(t,
		[]string{"k", "sub", "tag"},
		[]table.ColumnMeta{
			{Name: "k", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "sub", TypeID: encoding.TypeInt},
			{Name: "tag", TypeID: encoding.TypeVarchar},
		},
		rows,
	)
	var nextID uint32 = 900
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "pk_items", Columns: []string{"k"}, IsUnique: true}
	scanned, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for _, r := range scanned {
		key, ok, kerr := table.IndexKeyForRow(tbl, nil, meta, r.Values)
		if kerr != nil || !ok {
			t.Fatalf("IndexKeyForRow: ok=%v err=%v", ok, kerr)
		}
		if err := tree.Insert(key, r.RowID); err != nil {
			t.Fatalf("tree.Insert: %v", err)
		}
	}
	tbl.RegisterIndex(meta, tree)
	return tbl
}

func TestIndexScan_BoundedRangeModesAndRebind(t *testing.T) {
	tbl := buildBoundedRangeTable(t)
	provider := &rangeTestProvider{tables: map[string]*table.Table{"items": tbl}}

	cases := []struct {
		name  string
		query string
		want  []int64
	}{
		{
			name:  "closed [20, 50]",
			query: `from items | filter k >= 20 && k <= 50 | select { k }`,
			want:  []int64{20, 30, 40, 50},
		},
		{
			name:  "open (20, 50)",
			query: `from items | filter k > 20 && k < 50 | select { k }`,
			want:  []int64{30, 40},
		},
		{
			name:  "half-open [20, 50)",
			query: `from items | filter k >= 20 && k < 50 | select { k }`,
			want:  []int64{20, 30, 40},
		},
		{
			name:  "half-open (20, 50]",
			query: `from items | filter 20 < k && k <= 50 | select { k }`,
			want:  []int64{30, 40, 50},
		},
		{
			name:  "flipped upper first",
			query: `from items | filter k <= 40 && k >= 20 | select { k }`,
			want:  []int64{20, 30, 40},
		},
		{
			name:  "inverted empty",
			query: `from items | filter k >= 60 && k <= 20 | select { k }`,
			want:  nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := mustPlan(t, tc.query, provider, nil, nil)
			if _, ok := plan.(*FilterOperator); ok {
				t.Fatalf("expected two-sided range to push without residual FilterOperator; got %T", plan)
			}
			res := drainPlan(t, plan)
			var got []int64
			for _, r := range res {
				got = append(got, r.Values[0].(int64))
			}
			slices.Sort(got)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	// Verify IsRebindable and RebindParams update both lower and upper bounds.
	plan := mustPlan(
		t,
		`from items | filter k >= $1 && k <= $2 | select { k }`,
		provider,
		nil,
		[]any{int64(20), int64(30)},
	)
	if !IsRebindable(plan) {
		t.Fatal("expected bounded IndexScan plan to be rebindable")
	}
	res1 := drainPlan(t, plan)
	if len(res1) != 2 {
		t.Fatalf("first bind len = %d, want 2", len(res1))
	}
	if !RebindParams(plan, []any{int64(50), int64(80)}) {
		t.Fatal("RebindParams failed on bounded range")
	}
	res2 := drainPlan(t, plan)
	var got2 []int64
	for _, r := range res2 {
		got2 = append(got2, r.Values[0].(int64))
	}
	slices.Sort(got2)
	want2 := []int64{50, 60, 70, 80}
	if !reflect.DeepEqual(got2, want2) {
		t.Fatalf("rebound got %v, want %v", got2, want2)
	}
}

func TestIndexScan_BoundedRangeCompositePrefixAndOverlay(t *testing.T) {
	cat := catalog.NewCatalog()
	tbl := buildBoundedRangeTable(t)
	var nextID uint32 = 1200
	compTree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	compMeta := table.IndexMeta{Name: "idx_sub_k", Columns: []string{"sub", "k"}}
	scanned, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for _, r := range scanned {
		key, ok, kerr := table.IndexKeyForRow(tbl, cat, compMeta, r.Values)
		if kerr != nil || !ok {
			t.Fatalf("IndexKeyForRow: ok=%v err=%v", ok, kerr)
		}
		if err := compTree.Insert(key, r.RowID); err != nil {
			t.Fatalf("compTree.Insert: %v", err)
		}
	}
	// Replace single-column index with composite leading-prefix index only.
	tbl.DropIndex("pk_items")
	tbl.RegisterIndex(compMeta, compTree)

	ws := table.NewWorkspace(cat)
	ovProvider := table.StagedProvider(&rangeTestProvider{tables: map[string]*table.Table{"items": tbl}}, ws)
	view, err := ovProvider.GetTable("items")
	if err != nil {
		t.Fatalf("GetTable: %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(35), int64(3), "staged"}}, cat); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}

	plan := mustPlan(t, `from items | filter sub >= 2 && sub <= 4 | select { k }`, ovProvider, nil, nil)
	res := drainPlan(t, plan)
	var got []int64
	for _, r := range res {
		got = append(got, r.Values[0].(int64))
	}
	slices.Sort(got)
	want := []int64{20, 30, 35, 40}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("composite prefix + overlay got %v, want %v", got, want)
	}
	_ = context.Background()
}

type rangeTestProvider struct {
	tables map[string]*table.Table
}

func (p *rangeTestProvider) GetTable(name string) (table.View, error) {
	return p.tables[name], nil
}

func (p *rangeTestProvider) GetPhysical(name string) (*table.Table, error) {
	return p.tables[name], nil
}
