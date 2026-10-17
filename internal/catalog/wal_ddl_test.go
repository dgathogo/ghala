package catalog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Tests in this file validate the following requirements:
//
// "Shadow Page Catalog Atomicity & DDL Crash Safety
//  WAL-Routed DDL: All catalog mutations (DDL) are routed through the standard WAL
//  mechanism (Page Write frames + Commit Mark). This avoids the assumption that an 8-byte
//  OS-level pwrite is atomic across all filesystems. Crash recovery replays WAL frames
//  to reconstruct the correct catalog state.
//  On startup: The engine opens the WAL first and replays all committed frames. It then
//  reads Page 0 to locate the Catalog Root Page ID."

func TestCatalogWAL_AddTableCommittedAndPersisted(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	walPath := filepath.Join(tmpDir, "test.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	// Initialize catalog and save initial system tables
	cat := NewCatalog()
	if err := cat.Save(fm); err != nil {
		t.Fatalf("cat.Save failed: %v", err)
	}

	// Add table via DDL routed through WAL
	txID := uint32(101)
	tbl, err := cat.AddTableDDL(w, fm, txID, "customers", 20, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddTableDDL failed: %v", err)
	}
	if tbl == nil || tbl.TableID <= SysEnumsTableID {
		t.Fatalf("invalid table returned: %+v", tbl)
	}

	// Verify WAL file has frames: Page Write for SysTablesPageID, Page Write for SysColumnsPageID, Commit Mark
	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL file failed: %v", err)
	}

	rec := wal.AnalyzeWAL(walData)
	if !rec.IsCommitted(txID) {
		t.Fatalf("transaction %d should be marked committed in WAL", txID)
	}
	if rec.FrameCount() < 3 {
		t.Fatalf("expected at least 3 frames (Page 2, Page 3, Commit), got %d", rec.FrameCount())
	}

	// Verify table can be loaded directly from main DB file
	loadedCat, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	custTbl, ok := loadedCat.GetTableByName("customers")
	if !ok {
		t.Fatalf("customers table not found in loaded catalog")
	}
	if custTbl.RootPageID != 20 {
		t.Errorf("rootPageID = %d, expected 20", custTbl.RootPageID)
	}
}

func TestCatalogWAL_CrashRecoveryReplaysCommittedDDL(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "crash.db")
	walPath := filepath.Join(tmpDir, "crash.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	// Initial catalog state on disk
	cat := NewCatalog()
	if err := cat.Save(fm); err != nil {
		t.Fatalf("cat.Save failed: %v", err)
	}

	// Add table DDL passing io=nil to simulate crash BEFORE writing to main DB file
	txID := uint32(202)
	_, err = cat.AddTableDDL(w, nil, txID, "audit_log", 30, []ColumnDef{
		{Name: "event_id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "action", TypeID: encoding.TypeVarchar, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddTableDDL with nil io failed: %v", err)
	}

	// Main DB file does NOT yet have the "audit_log" table
	staleCat, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog on stale file failed: %v", err)
	}
	if _, ok := staleCat.GetTableByName("audit_log"); ok {
		t.Fatalf("stale file should NOT contain audit_log before recovery")
	}

	// Perform recovery: read WAL and replay into main DB file
	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL failed: %v", err)
	}

	replayed, err := wal.Replay(walData, fm)
	if err != nil {
		t.Fatalf("wal.Replay failed: %v", err)
	}
	if replayed < 2 {
		t.Errorf("expected at least 2 replayed pages (Page 2 & 3), got %d", replayed)
	}

	// Now reload catalog from main DB file: "audit_log" MUST be present!
	recoveredCat, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog after recovery failed: %v", err)
	}

	logTbl, ok := recoveredCat.GetTableByName("audit_log")
	if !ok {
		t.Fatalf("audit_log table NOT found after recovery replay!")
	}
	if logTbl.RootPageID != 30 {
		t.Errorf("audit_log rootPageID = %d, expected 30", logTbl.RootPageID)
	}
}

func TestCatalogWAL_CrashRecoveryDiscardsUncommittedDDL(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "uncommitted.db")
	walPath := filepath.Join(tmpDir, "uncommitted.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	cat := NewCatalog()
	if err := cat.Save(fm); err != nil {
		t.Fatalf("cat.Save failed: %v", err)
	}

	// Write SysTablesPageID frame for uncommitted transaction 999 WITHOUT writing Commit Mark
	uncommittedTxID := uint32(999)
	pages, err := cat.SerializePages()
	if err != nil {
		t.Fatalf("SerializePages failed: %v", err)
	}

	sp := pages[SysTablesPageID]
	frame := wal.NewFrame(
		0,
		uncommittedTxID,
		page.ID(SysTablesPageID),
		wal.FrameTypePageWrite,
		page.PageSize,
	)
	if _, err := w.AppendFrame(frame, sp.Data()); err != nil {
		t.Fatalf("AppendFrame failed: %v", err)
	}
	// NO w.Commit(uncommittedTxID) called!

	// Run recovery replay
	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL failed: %v", err)
	}

	replayed, err := wal.Replay(walData, fm)
	if err != nil {
		t.Fatalf("wal.Replay failed: %v", err)
	}
	if replayed != 0 {
		t.Errorf("expected 0 replayed pages for uncommitted transaction, got %d", replayed)
	}
}

func TestCatalogWAL_LSNCheckSkipsOlderWALFrames(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "lsn_check.db")
	walPath := filepath.Join(tmpDir, "lsn_check.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	cat := NewCatalog()
	pages, _ := cat.SerializePages()

	// Simulate page on disk having LSN 50
	sp := pages[SysTablesPageID]
	sp.SetPageLSN(50)
	if err := fm.WritePage(page.ID(SysTablesPageID), sp.Data()); err != nil {
		t.Fatalf("WritePage failed: %v", err)
	}

	// Write WAL frame with older LSN (e.g. LSN 10) and commit it
	txID := uint32(303)
	olderSP := pages[SysTablesPageID]
	olderFrame := wal.NewFrame(
		0,
		txID,
		page.ID(SysTablesPageID),
		wal.FrameTypePageWrite,
		page.PageSize,
	)
	_, _ = w.AppendFrame(olderFrame, olderSP.Data())
	_ = w.Commit(txID)

	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL failed: %v", err)
	}

	// Replay must skip the frame because disk LSN (50) >= frame LSN (~1)
	replayed, err := wal.Replay(walData, fm)
	if err != nil {
		t.Fatalf("wal.Replay failed: %v", err)
	}
	if replayed != 0 {
		t.Errorf("expected 0 replayed pages because disk state is newer, got %d", replayed)
	}
}

func TestCatalogWAL_TornWALBuffer(t *testing.T) {
	// Truncated WAL buffer with cap == len
	tornWAL := make([]byte, 10)
	replayed, err := wal.Replay(tornWAL, nil)
	if err != nil {
		t.Errorf("wal.Replay should handle torn buffer without error, got %v", err)
	}
	if replayed != 0 {
		t.Errorf("replayed = %d, expected 0", replayed)
	}
}
