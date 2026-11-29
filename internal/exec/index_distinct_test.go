package exec

import (
	"slices"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestIndexDistinct_LooseScanSortElisionAndOverlayFallback(t *testing.T) {
	rows := make([][]any, 0, 200)
	countries := []string{"BR", "US", "DE", "JP"}
	for i := range 200 {
		rows = append(rows, []any{int64(i + 1), countries[i%len(countries)], "extra"})
	}
	tbl := newSeededTable(t,
		[]string{"id", "country", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "country", TypeID: encoding.TypeVarchar},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
		rows,
	)
	var nextID uint32 = 8800
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "idx_stations_country", Columns: []string{"country"}}
	scanned, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for _, r := range scanned {
		k, ok, kerr := table.IndexKeyForRow(tbl, nil, meta, r.Values)
		if kerr != nil || !ok {
			t.Fatalf("IndexKeyForRow: ok=%v err=%v", ok, kerr)
		}
		if err := tree.Insert(k, r.RowID); err != nil {
			t.Fatalf("tree.Insert: %v", err)
		}
	}
	tbl.RegisterIndex(meta, tree)
	prov := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}

	// Ascending distinct with elided SortOperator.
	qAsc := `from stations | group {country} (take 1) | sort {country} | select { country }`
	pAsc := mustPlan(t, qAsc, prov, nil, nil)
	projAsc, ok := pAsc.(*ProjectOperator)
	if !ok {
		t.Fatalf("asc root = %T, want *ProjectOperator", pAsc)
	}
	idAsc, ok := projAsc.Child.(*IndexDistinctOperator)
	if !ok || !idAsc.ElidedSort || idAsc.Desc {
		t.Fatalf("expected ascending IndexDistinctOperator with ElidedSort, got %#v", projAsc.Child)
	}
	explain, err := ExplainPlan(mustResolve(t, qAsc, prov, nil), prov, nil)
	if err != nil {
		t.Fatalf("ExplainPlan: %v", err)
	}
	if !strings.Contains(explain, "IndexDistinct(") || strings.Contains(explain, "Sort") {
		t.Fatalf("expected IndexDistinct with elided Sort in explain:\n%s", explain)
	}

	gotAsc := drainPlan(t, pAsc)
	var valsAsc []string
	for _, r := range gotAsc {
		valsAsc = append(valsAsc, r.Values[0].(string))
	}
	if !slices.Equal(valsAsc, []string{"BR", "DE", "JP", "US"}) {
		t.Fatalf("asc distinct = %v, want [BR DE JP US]", valsAsc)
	}

	// Descending distinct.
	qDesc := `from stations | group {country} (take 1) | sort {-country} | select { country }`
	pDesc := mustPlan(t, qDesc, prov, nil, nil)
	gotDesc := drainPlan(t, pDesc)
	var valsDesc []string
	for _, r := range gotDesc {
		valsDesc = append(valsDesc, r.Values[0].(string))
	}
	if !slices.Equal(valsDesc, []string{"US", "JP", "DE", "BR"}) {
		t.Fatalf("desc distinct = %v, want [US JP DE BR]", valsDesc)
	}

	// Overlay fallback inside a staged write transaction sees uncommitted rows.
	ws := table.NewWorkspace(nil)
	stagedProv := table.StagedProvider(prov, ws)
	view, err := stagedProv.GetTable("stations")
	if err != nil {
		t.Fatalf("GetTable(staged): %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(999), "AU", "new"}}, nil); err != nil {
		t.Fatalf("staged InsertRows: %v", err)
	}
	pTx := mustPlan(t, qAsc, stagedProv, nil, nil)
	gotTx := drainPlan(t, pTx)
	var valsTx []string
	for _, r := range gotTx {
		valsTx = append(valsTx, r.Values[0].(string))
	}
	if !slices.Equal(valsTx, []string{"AU", "BR", "DE", "JP", "US"}) {
		t.Fatalf("staged distinct = %v, want [AU BR DE JP US]", valsTx)
	}
}
