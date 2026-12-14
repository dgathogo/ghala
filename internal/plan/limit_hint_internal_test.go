package plan

import (
	"math"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql"
)

func TestPropagateLimitHints_NestedOffsetAndOverflow(t *testing.T) {
	scan := &PhysicalTableScan{
		Table:   &catalog.TableDef{Name: "t"},
		Columns: []prql.Column{{Name: "id", Type: prql.TypeInt}},
	}

	// 1. Outer Limit(offset=2, limit=3) (needs 5) over Inner Limit(offset=10, limit=20)
	// must propagate 10 + min(20, 5) = 15, NOT min(30, 5) = 5!
	nested := &PhysicalLimit{
		HasLimit: true,
		Offset:   2,
		Limit:    3,
		Input: &PhysicalLimit{
			HasLimit: true,
			Offset:   10,
			Limit:    20,
			Input:    scan,
		},
	}
	propagateLimitHints(nested)
	if scan.LimitHint != 15 || scan.BatchSizeHint != 0 {
		t.Fatalf("nested Limit+Offset hints = (%d, %d), want (15, 0)", scan.LimitHint, scan.BatchSizeHint)
	}

	// 2. Huge Limit above Filter must clamp to BatchSizeHint=256 without int64 multiplication wrap.
	scan.LimitHint = 0
	scan.BatchSizeHint = 0
	huge := &PhysicalLimit{
		HasLimit: true,
		Limit:    math.MaxInt64,
		Input: &PhysicalFilter{
			Input: scan,
		},
	}
	propagateLimitHints(huge)
	if scan.LimitHint != 0 || scan.BatchSizeHint != 256 {
		t.Fatalf("huge Limit+Filter hints = (%d, %d), want (0, 256)", scan.LimitHint, scan.BatchSizeHint)
	}
}

func TestLiteralToRecordValueJSON(t *testing.T) {
	litA := &prql.Literal{Type: prql.TypeJSON, Value: `{"b":2,"a":1}`}
	litB := &prql.Literal{Type: prql.TypeJSON, Value: []byte(`{"a": 1, "b": 2}`)}
	if _, err := literalToRecordValue(litA); err != nil {
		t.Fatalf("literalToRecordValue string JSON: %v", err)
	}
	if _, err := literalToRecordValue(litB); err != nil {
		t.Fatalf("literalToRecordValue []byte JSON: %v", err)
	}
	if !exprEqual(litA, litB) {
		t.Fatalf("expected JSON literals with reordered keys to be exprEqual")
	}
}
