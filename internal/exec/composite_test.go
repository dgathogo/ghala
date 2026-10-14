package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
)

// Contract tests for composite equality with SQL null semantics: a NULL parent
// or leaf makes the comparison unknown.

func TestCompareComposites_Equality(t *testing.T) {
	compA := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: int64(94105)},
	}
	compB := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: int64(94105)},
	}
	compDiff := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Other St", 2: int64(94105)},
	}
	compWithNull := &composite.Record{
		TypeID: 100,
		Fields: map[catalog.FieldID]any{1: "Main St", 2: nil},
	}

	// Equal values -> equal
	res, unknown := CompareComposites(compA, compB)
	if unknown || res != 0 {
		t.Errorf("compA == compB: got res=%d, unknown=%v; want res=0, unknown=false", res, unknown)
	}

	// Different values -> not equal
	res, unknown = CompareComposites(compA, compDiff)
	if unknown || res == 0 {
		t.Errorf("compA == compDiff: got res=%d, unknown=%v; want non-zero", res, unknown)
	}

	// A NULL leaf -> unknown (SQL semantics)
	if _, unknown = CompareComposites(compA, compWithNull); !unknown {
		t.Error("compA vs compWithNull: expected unknown=true")
	}

	// A NULL parent -> unknown
	if _, unknown = CompareComposites(nil, compA); !unknown {
		t.Error("nil vs compA: expected unknown=true")
	}
	if _, unknown = CompareComposites(nil, nil); !unknown {
		t.Error("nil vs nil: expected unknown=true")
	}
}
