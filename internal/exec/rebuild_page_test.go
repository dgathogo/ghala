package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/telemetry"
)

// RebuildPage re-serializes a table's rows into its heap chain for transaction
// rollback. A row that fails re-serialization is a corruption signal: it must
// be counted as an error and skipped, leaving the remaining rows intact.
func TestRebuildPage_CountsSerializationFailure(t *testing.T) {
	td := table.NewTableWithMeta(
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt}},
	)
	td.Rows = [][]any{{int64(1)}, {"not-an-int"}}

	before := telemetry.Default.Snapshot().ErrorsTotal
	RebuildPage(td)
	if snap := telemetry.Default.Snapshot(); snap.ErrorsTotal <= before {
		t.Fatal("expected serialization failure to be counted")
	}
	slots := 0
	for _, hp := range td.Heaps {
		slots += int(hp.SlotCount())
	}
	if slots != 1 {
		t.Fatalf("chain holds %d slots, want 1 (the serializable row)", slots)
	}
}
