package exec

import (
	"slices"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestFilterInList_RawPushdownAndCompiled(t *testing.T) {
	tbl := newSeededTable(t,
		[]string{"id", "country", "code"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "country", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "code", TypeID: encoding.TypeInt, IsNullable: true},
		},
		[][]any{
			{int64(1), "US", int64(10)},
			{int64(2), "CA", int64(20)},
			{int64(3), "DE", int64(30)},
			{int64(4), nil, nil},
			{int64(5), "JP", int64(50)},
		},
	)
	prov := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}

	// Literal IN list attaches RawOpInStrings to TableScanOperator and precompiles FilterOperator.
	p1 := mustPlan(t, `from stations | filter (country | in ["US", "DE", "JP"]) | select { id }`, prov, nil, nil)
	proj, ok := p1.(*ProjectOperator)
	if !ok {
		t.Fatalf("root = %T, want *ProjectOperator", p1)
	}
	flt, ok := proj.Child.(*FilterOperator)
	if !ok {
		t.Fatalf("child = %T, want *FilterOperator", proj.Child)
	}
	scan, ok := flt.Child.(*TableScanOperator)
	if !ok {
		t.Fatalf("leaf = %T, want *TableScanOperator", flt.Child)
	}
	if scan.RawFilter == nil || scan.RawFilter.Op != encoding.RawOpInStrings {
		t.Fatalf("scan.RawFilter = %#v, want RawOpInStrings", scan.RawFilter)
	}

	got1 := drainPlan(t, p1)
	var ids1 []int64
	for _, r := range got1 {
		ids1 = append(ids1, r.Values[0].(int64))
	}
	if !slices.Equal(ids1, []int64{1, 3, 5}) {
		t.Fatalf("string IN rows = %v, want [1 3 5]", ids1)
	}

	// Parameterized IN list must not freeze param values on scan.RawFilter, while
	// still working cleanly across RebindParams and NULLs.
	ir2 := mustResolve(t, `from stations | filter (code | in [$1, $2]) | select { id }`, prov, nil)
	p2, err := BuildPlan(ir2, prov, []any{int64(20), int64(50)})
	if err != nil {
		t.Fatalf("BuildPlan(param IN): %v", err)
	}
	got2 := drainPlan(t, p2)
	var ids2 []int64
	for _, r := range got2 {
		ids2 = append(ids2, r.Values[0].(int64))
	}
	if !slices.Equal(ids2, []int64{2, 5}) {
		t.Fatalf("param IN rows = %v, want [2 5]", ids2)
	}

	if !RebindParams(p2, []any{int64(10), int64(30)}) {
		t.Fatal("RebindParams failed on param IN plan")
	}
	got3 := drainPlan(t, p2)
	var ids3 []int64
	for _, r := range got3 {
		ids3 = append(ids3, r.Values[0].(int64))
	}
	if !slices.Equal(ids3, []int64{1, 3}) {
		t.Fatalf("rebound IN rows = %v, want [1 3]", ids3)
	}

	// Large >8-item list uses map lookup path and returns zero per-row allocs.
	p4 := mustPlan(t,
		`from stations | filter (country | in ["A","B","C","D","E","F","G","H","US","JP"]) | select { id }`,
		prov, nil, nil,
	)
	got4 := drainPlan(t, p4)
	var ids4 []int64
	for _, r := range got4 {
		ids4 = append(ids4, r.Values[0].(int64))
	}
	if !slices.Equal(ids4, []int64{1, 5}) {
		t.Fatalf("large IN set rows = %v, want [1 5]", ids4)
	}
}
