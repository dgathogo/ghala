package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Contract: when a page write fails mid-replay, wal.Replay must return
// the error (not swallow it) and report the pages persisted before the failure,
// so callers can refuse to continue from a partially recovered file.

func TestCatalogWAL_ReplayWriteFailurePropagates(t *testing.T) {
	tmpDir := t.TempDir()
	walPath := filepath.Join(tmpDir, "fault.db.wal")

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	cat := NewCatalog()
	txID := uint32(404)
	if _, err := cat.AddTableDDL(w, nil, txID, "faulty", 40, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
	}, false); err != nil {
		t.Fatalf("AddTableDDL failed: %v", err)
	}

	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL failed: %v", err)
	}

	// Fail the second page write: the first page must already be persisted.
	fio := iotest.NewFaultIO()
	fio.WritePageFailOn = []int{2}
	replayed, err := wal.Replay(walData, fio)
	if !errors.Is(err, iotest.ErrInjected) {
		t.Fatalf("expected injected write failure to propagate, got %v", err)
	}
	if replayed != 1 {
		t.Fatalf("expected 1 page persisted before failure, got %d", replayed)
	}
}
