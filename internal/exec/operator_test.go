package exec

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
)

func TestExplainNode_JSONAndFormat(t *testing.T) {
	node := ExplainNode{
		Name:   "Limit",
		Detail: "limit=5",
		Children: []ExplainNode{
			{
				Name:   "TableScan",
				Detail: "items",
				Stats: &OperatorStats{
					RowsIn:       10,
					RowsOut:      5,
					ChunksOut:    1,
					PagesRead:    2,
					AllocBytes:   256,
					PeakMemBytes: 128,
					Duration:     42 * time.Millisecond,
				},
			},
		},
	}

	b, err := json.Marshal(node)
	if err != nil {
		t.Fatalf("json.Marshal(ExplainNode): %v", err)
	}
	js := string(b)
	for _, want := range []string{
		`"name":"Limit"`,
		`"detail":"limit=5"`,
		`"name":"TableScan"`,
		`"rows_in":10`,
		`"rows_out":5`,
		`"chunks_out":1`,
		`"pages_read":2`,
		`"alloc_bytes":256`,
		`"peak_mem_bytes":128`,
		`"duration_ns":42000000`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("expected %q in JSON:\n%s", want, js)
		}
	}
	if strings.Contains(js, `"Duration"`) {
		t.Fatalf("did not expect raw Duration field in JSON:\n%s", js)
	}

	noStats := ExplainNode{Name: "EmptyOp"}
	nb, err := json.Marshal(noStats)
	if err != nil {
		t.Fatalf("json.Marshal(noStats): %v", err)
	}
	if string(nb) != `{"name":"EmptyOp"}` {
		t.Fatalf("unexpected empty ExplainNode JSON: %s", nb)
	}

	wantText := "Limit(limit=5)\n  TableScan(items)"
	if got := node.Format(false); got != wantText {
		t.Fatalf("Format(false) = %q, want %q", got, wantText)
	}
	wantAnalyze := "Limit(limit=5)\n" +
		"  TableScan(items) [rows_in=10, rows_out=5, chunks=1, pages=2, alloc=256, peak_mem=128, time=42ms]"
	if got := node.Format(true); got != wantAnalyze {
		t.Fatalf("Format(true) = %q, want %q", got, wantAnalyze)
	}
}
