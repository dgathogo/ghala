package exec

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/jsonb"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestEvalJSONGetFilterProjectAndBorrow(t *testing.T) {
	var big strings.Builder
	big.WriteString(`{"kind": "large", "items": [`)
	for j := range 200 {
		if j > 0 {
			big.WriteByte(',')
		}
		fmt.Fprintf(&big, `{"idx": %d, "val": "payload-%05d"}`, j, j)
	}
	big.WriteString(`]}`)

	small1, err := jsonb.Encode([]byte(`{"id": 1, "kind": "small", "tags": ["a", "b"]}`))
	if err != nil {
		t.Fatalf("Encode small1: %v", err)
	}
	small2, err := jsonb.Encode([]byte(`{"id": 25, "kind": "small", "tags": ["c"]}`))
	if err != nil {
		t.Fatalf("Encode small2: %v", err)
	}
	bigBin, err := jsonb.Encode([]byte(big.String()))
	if err != nil {
		t.Fatalf("Encode bigBin: %v", err)
	}

	tbl := newSeededTable(t,
		[]string{"id", "payload"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "payload", TypeID: encoding.TypeJSONB},
		},
		[][]any{
			{int64(1), small1},
			{int64(2), small2},
			{int64(3), bigBin},
		},
	)
	var nextID uint32 = 9300
	pkTree := index.NewTree(nextID, func() (uint32, error) {
		nextID++
		return nextID, nil
	})
	meta := table.IndexMeta{Name: "pk_docs", Columns: []string{"id"}}
	scanned, err := table.ScanAll(tbl)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	for _, r := range scanned {
		k, ok, kerr := table.IndexKeyForRow(tbl, nil, meta, r.Values)
		if kerr != nil || !ok {
			t.Fatalf("IndexKeyForRow: ok=%v err=%v", ok, kerr)
		}
		if err := pkTree.Insert(k, r.RowID); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	tbl.RegisterIndex(meta, pkTree)
	prov := &MockTableProvider{tables: map[string]*table.Table{"bench_docs": tbl}}

	q := `from bench_docs | sort {id} | filter (json.get "$.kind" payload) == "large" || (json.get "$.id" payload) <= 20 | derive { kind = json.get "$.kind" payload, item = json.get "$.items[150].val" payload } | select { id, kind, item }`
	plan := mustPlan(t, q, prov, nil, nil)
	if !EnableStreamingJSONBBorrow(plan) {
		t.Fatalf("expected EnableStreamingJSONBBorrow to accept filter+project over IndexOrderScan")
	}
	got := drainPlanRows(t, plan)
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2: %v", len(got), got)
	}
	if got[0][0].(int64) != 1 || got[0][1].(string) != "small" || got[0][2] != nil {
		t.Fatalf("row 0 = %v, want [1 small <nil>]", got[0])
	}
	if got[1][0].(int64) != 3 || got[1][1].(string) != "large" || got[1][2].(string) != "payload-00150" {
		t.Fatalf("row 1 = %v, want [3 large payload-00150]", got[1])
	}

	// Text JSON document also works with json.get.
	v := callText(t, "std.json.get", textLit("$.a[1]"), textLit(`{"a":[10,20]}`))
	if v != int64(20) {
		t.Fatalf("text doc json.get = %#v, want 20", v)
	}
	if n := callText(t, "std.json.get", textLit("$.missing"), &prql.Literal{Value: nil}); n != nil {
		t.Fatalf("null doc json.get = %#v, want nil", n)
	}
}
