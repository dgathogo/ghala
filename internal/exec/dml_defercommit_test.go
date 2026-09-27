package exec

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Contract tests for deferred WAL commits:
//
// With DeferCommit set, a DML statement appends its page-write frame but does
// NOT write the terminal commit mark — the enclosing transaction's own
// Commit/Rollback terminates the frames. Without it, the commit mark is
// written immediately (implicit-statement semantics).

func TestDMLExecutor_DeferCommit(t *testing.T) {
	tableData := NewTableDataWithMeta(
		[]string{"id"},
		[]ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
	)
	provider := &MockTableProvider{tables: map[string]*TableData{"t": tableData}}

	for _, tc := range []struct {
		name        string
		deferCommit bool
	}{
		{"implicit statement commits immediately", false},
		{"deferred statement leaves commit to the transaction", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			walPath := filepath.Join(t.TempDir(), "txwal")
			w, err := wal.OpenWriter(walPath)
			if err != nil {
				t.Fatalf("OpenWriter failed: %v", err)
			}
			defer w.Close()

			tableData.Rows = nil
			tableData.Heaps = nil
			tableData.HeapIDs = nil

			const txID = uint32(7)
			dml := NewDMLExecutor(provider, w, txID)
			dml.DeferCommit = tc.deferCommit

			stmt, err := prql.ParseDML("insert t [ { id: 1 } ]")
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if _, err := dml.Execute(stmt); err != nil {
				t.Fatalf("Execute failed: %v", err)
			}

			data, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatalf("read WAL failed: %v", err)
			}
			rec := wal.AnalyzeWAL(data)
			if rec.IsCommitted(txID) == tc.deferCommit {
				t.Fatalf("committed=%v, want %v", rec.IsCommitted(txID), !tc.deferCommit)
			}
			if rec.FrameCount() < 1 {
				t.Fatal("expected at least the page-write frame to be appended")
			}
		})
	}
}

func TestTableData_RebuildPage(t *testing.T) {
	tableData := NewTableDataWithMeta(
		[]string{"id", "name"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
		},
	)
	tableData.Rows = [][]any{{int64(1), "one"}, {int64(2), "two"}}

	tableData.RebuildPage()
	if len(tableData.Heaps) == 0 {
		t.Fatal("RebuildPage left no heap page")
	}
	slots := 0
	for _, hp := range tableData.Heaps {
		slots += int(hp.SlotCount())
	}
	if slots != 2 {
		t.Fatalf("rebuilt heap chain holds %d slots, want 2", slots)
	}

	// Rebuilding from an empty table yields an empty chain.
	tableData.Rows = nil
	tableData.RebuildPage()
	slots = 0
	for _, hp := range tableData.Heaps {
		slots += int(hp.SlotCount())
	}
	if slots != 0 {
		t.Fatalf("rebuilt empty heap chain holds %d slots, want 0", slots)
	}
}

func TestDMLExecutor_DeferCommitUpdateAndDelete(t *testing.T) {
	tableData := NewTableDataWithMeta(
		[]string{"id"},
		[]ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
	)
	provider := &MockTableProvider{tables: map[string]*TableData{"t": tableData}}

	for _, tc := range []struct {
		name  string
		query string
	}{
		{"update", "from t | filter id == 1 | update { id: 9 }"},
		{"delete", "from t | filter id == 1 | delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			walPath := filepath.Join(t.TempDir(), "txwal")
			w, err := wal.OpenWriter(walPath)
			if err != nil {
				t.Fatalf("OpenWriter failed: %v", err)
			}
			defer w.Close()

			tableData.Rows = [][]any{{int64(1)}}
			tableData.Heaps = nil
			tableData.HeapIDs = nil

			const txID = uint32(9)
			dml := NewDMLExecutor(provider, w, txID)
			dml.DeferCommit = true

			stmt, err := prql.ParseDML(tc.query)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if _, err := dml.Execute(stmt); err != nil {
				t.Fatalf("Execute failed: %v", err)
			}

			data, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatalf("read WAL failed: %v", err)
			}
			if rec := wal.AnalyzeWAL(data); rec.IsCommitted(txID) {
				t.Fatalf("deferred %s must not write a commit mark", tc.name)
			}
		})
	}
}
