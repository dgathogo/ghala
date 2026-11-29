package exec

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestOrderedCursorAscDescAndEmptyLeaves(t *testing.T) {
	var nextID uint32 = 9100
	tree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	// Insert enough keys to span multiple leaves, then delete a contiguous block
	// to ensure empty leaves are skipped in both directions.
	const total = 600
	for i := range total {
		rid := page.NewRowID(page.ID(10+i/10), uint16(i%10+1))
		key := index.EncodeInt64KeyBytes(make([]byte, 8), int64(i+1))
		if err := tree.Insert(key, rid); err != nil {
			t.Fatalf("Insert(%d): %v", i, err)
		}
	}
	for i := 150; i < 400; i++ {
		key := index.EncodeInt64KeyBytes(make([]byte, 8), int64(i+1))
		if err := tree.Delete(key); err != nil {
			t.Fatalf("Delete(%d): %v", i, err)
		}
	}

	var asc []uint16
	curAsc := tree.NewOrderedCursor(false)
	for {
		rid, ok, err := curAsc.Next()
		if err != nil {
			t.Fatalf("curAsc.Next: %v", err)
		}
		if !ok {
			break
		}
		asc = append(asc, rid.SlotIndex())
	}
	if len(asc) != total-250 {
		t.Fatalf("asc count = %d, want %d", len(asc), total-250)
	}

	var desc []uint16
	curDesc := tree.NewOrderedCursor(true)
	for {
		rid, ok, err := curDesc.Next()
		if err != nil {
			t.Fatalf("curDesc.Next: %v", err)
		}
		if !ok {
			break
		}
		desc = append(desc, rid.SlotIndex())
	}
	slices.Reverse(desc)
	if !slices.Equal(asc, desc) {
		t.Fatalf("reversed desc does not match asc")
	}
}

func TestStreamingOrderIndexRawFilterAndOverlay(t *testing.T) {
	const total = 600
	rows := make([][]any, 0, total)
	countries := []string{"DE", "US", "FR", "GB", "JP", "BR"}
	for i := range total {
		rows = append(rows, []any{
			int64(i + 1),
			countries[i%len(countries)],
			"Station " + strconv.Itoa(i+1),
		})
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

	var nextPK uint32 = 9500
	pkTree := index.NewTree(nextPK, func() (uint32, error) {
		nextPK++
		return nextPK, nil
	})
	pkMeta := table.IndexMeta{Name: "pk_stations", Columns: []string{"id"}}

	var nextName uint32 = 9800
	nameTree := index.NewTree(nextName, func() (uint32, error) {
		nextName++
		return nextName, nil
	})
	nameMeta := table.IndexMeta{Name: "idx_stations_name", Columns: []string{"name"}}

	scanned, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for _, r := range scanned {
		pk, ok, kerr := table.IndexKeyForRow(tbl, nil, pkMeta, r.Values)
		if kerr != nil || !ok {
			t.Fatalf("pk IndexKeyForRow: ok=%v err=%v", ok, kerr)
		}
		if err := pkTree.Insert(pk, r.RowID); err != nil {
			t.Fatalf("pk Insert: %v", err)
		}
		nk, ok, kerr := table.IndexKeyForRow(tbl, nil, nameMeta, r.Values)
		if kerr != nil || !ok {
			t.Fatalf("name IndexKeyForRow: ok=%v err=%v", ok, kerr)
		}
		if err := nameTree.Insert(nk, r.RowID); err != nil {
			t.Fatalf("name Insert: %v", err)
		}
	}
	tbl.RegisterIndex(pkMeta, pkTree)
	tbl.RegisterIndex(nameMeta, nameTree)

	prov := &MockTableProvider{tables: map[string]*table.Table{"stations": tbl}}

	// 1. No secondary index on country + bounded take -> streaming order scan with early stop.
	qIn := `from stations | filter (in ["DE", "US"] country) | sort {id} | select {id, country} | take 5`
	pIn := mustPlan(t, qIn, prov, nil, nil)
	ordIn := findOrderScan(pIn)
	if ordIn == nil || !ordIn.Streaming || ordIn.RawFilter == nil || ordIn.Limit != 5 {
		t.Fatalf("expected streaming filtered IndexOrderScanOperator, got %#v", ordIn)
	}
	gotIn := drainPlan(t, pIn)
	var idsIn []int64
	for _, r := range gotIn {
		idsIn = append(idsIn, r.Values[0].(int64))
	}
	wantIn := []int64{1, 2, 7, 8, 13}
	if !slices.Equal(idsIn, wantIn) {
		t.Fatalf("ascending in ids = %v, want %v", idsIn, wantIn)
	}
	if ordIn.candidatesDecoded > 10 {
		t.Fatalf("expected early stop on decoded rows, got candidatesDecoded=%d", ordIn.candidatesDecoded)
	}

	// 2. Large prefix range on secondary index (> 2*limit) switches to pk streaming order scan.
	qPrefix := `from stations | filter (text.starts_with "Station 1" name) | sort {-id} | select {id, name} | take 4`
	pPrefix := mustPlan(t, qPrefix, prov, nil, nil)
	ordPrefix := findOrderScan(pPrefix)
	if ordPrefix == nil || !ordPrefix.Streaming || !ordPrefix.Desc || ordPrefix.RawFilter == nil {
		t.Fatalf("expected descending streaming IndexOrderScanOperator, got %#v", ordPrefix)
	}
	gotPrefix := drainPlan(t, pPrefix)
	var idsPrefix []int64
	for _, r := range gotPrefix {
		idsPrefix = append(idsPrefix, r.Values[0].(int64))
	}
	wantPrefix := []int64{199, 198, 197, 196}
	if !slices.Equal(idsPrefix, wantPrefix) {
		t.Fatalf("descending prefix ids = %v, want %v", idsPrefix, wantPrefix)
	}
	if explain, err := ExplainPlan(mustResolve(t, qPrefix, prov, nil), prov, nil); err != nil {
		t.Fatalf("ExplainPlan: %v", err)
	} else if !strings.Contains(explain, "IndexOrderScan") || strings.Contains(explain, "Sort") {
		t.Fatalf("expected IndexOrderScan without Sort in explain:\n%s", explain)
	}

	// 3. Rebindability checks (rebindable for parameterized filter; non-rebindable for parameterized limit).
	qParamFilter := `from stations | filter (text.starts_with $1 name) | sort {id} | select {id, name} | take 3`
	pParam := mustPlan(t, qParamFilter, prov, nil, []any{"Station 2"})
	if !IsRebindable(pParam) {
		t.Fatalf("expected streaming IndexOrderScan plan with literal take bound to be rebindable")
	}
	if !RebindParams(pParam, []any{"Station 3"}) {
		t.Fatalf("RebindParams failed")
	}
	gotRebound := drainPlan(t, pParam)
	var idsRebound []int64
	for _, r := range gotRebound {
		idsRebound = append(idsRebound, r.Values[0].(int64))
	}
	if !slices.Equal(idsRebound, []int64{3, 30, 31}) {
		t.Fatalf("rebound prefix ids = %v, want [3 30 31]", idsRebound)
	}

	qParamLimit := `from stations | filter (text.starts_with "Station 2" name) | sort {id} | take $1`
	pParamLimit := mustPlan(t, qParamLimit, prov, nil, []any{int64(3)})
	if IsRebindable(pParamLimit) {
		t.Fatalf("expected parameterized take bound plan to be non-rebindable")
	}

	// 4. Staged workspace overlay sees deleted & inserted rows in order.
	ws := table.NewWorkspace(nil)
	stagedProv := table.StagedProvider(prov, ws)
	view, err := stagedProv.GetTable("stations")
	if err != nil {
		t.Fatalf("GetTable(staged): %v", err)
	}
	var rid1 page.RowID
	for _, r := range scanned {
		if r.Values[0].(int64) == 1 {
			rid1 = r.RowID
			break
		}
	}
	if _, _, err := view.DeleteRows([]page.RowID{rid1}, nil); err != nil {
		t.Fatalf("DeleteRows: %v", err)
	}
	if _, _, _, err := view.InsertRows([][]any{{int64(0), "DE", "Station 0"}}, nil); err != nil {
		t.Fatalf("InsertRows: %v", err)
	}
	pTx := mustPlan(t, qIn, stagedProv, nil, nil)
	gotTx := drainPlan(t, pTx)
	var idsTx []int64
	for _, r := range gotTx {
		idsTx = append(idsTx, r.Values[0].(int64))
	}
	wantTx := []int64{0, 2, 7, 8, 13}
	if !slices.Equal(idsTx, wantTx) {
		t.Fatalf("staged in ids = %v, want %v", idsTx, wantTx)
	}
}

func findOrderScan(op Operator) *IndexOrderScanOperator {
	for op != nil {
		switch o := op.(type) {
		case *IndexOrderScanOperator:
			return o
		case *LimitOperator:
			op = o.Child
		case *ProjectOperator:
			op = o.Child
		case *FilterOperator:
			op = o.Child
		default:
			return nil
		}
	}
	return nil
}
