package catalog

// Tests in this file validate the LogPagesDDL contract: the single
// implementation of the catalog DDL durability protocol for any set of sys
// pages. It serializes the catalog, appends one Page Write frame per
// requested page, stamps each page's replay-barrier LSN, commits the
// transaction (fsync), and flushes the framed pages to base storage only
// when an IO handle is provided — with a nil handle the base file stays
// untouched and durability rests entirely on WAL replay.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/wal"
)

func openLogPagesFixture(t *testing.T) (*Catalog, *wal.Writer, storage.IO, string, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	walPath := filepath.Join(dir, "test.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager: %v", err)
	}
	t.Cleanup(func() { _ = fm.Close() })

	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	cat := NewCatalog()
	if err := cat.Save(fm); err != nil {
		t.Fatalf("cat.Save: %v", err)
	}
	return cat, w, fm, dbPath, walPath
}

// decodeFirstPageWrite decodes the first frame in the WAL file, requiring it
// to be a page write, and returns the frame.
func decodeFirstPageWrite(t *testing.T, walPath string) *wal.Frame {
	t.Helper()
	data, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL file: %v", err)
	}
	var frame wal.Frame
	if err := frame.Decode(data); err != nil {
		t.Fatalf("decode first frame: %v", err)
	}
	if !frame.IsPageWrite() {
		t.Fatalf("first frame type = %d, want a page write", frame.FrameType())
	}
	return &frame
}

func TestLogPagesDDL_SinglePageCommittedAndPersisted(t *testing.T) {
	cat, w, fm, _, walPath := openLogPagesFixture(t)

	if _, err := cat.AddEnumType("Tier", []string{"bronze", "silver", "gold"}); err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}

	txID := uint32(301)
	if err := cat.LogPagesDDL(w, fm, txID, SysEnumsPageID); err != nil {
		t.Fatalf("LogPagesDDL: %v", err)
	}

	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL file: %v", err)
	}
	rec := wal.AnalyzeWAL(walData)
	if !rec.IsCommitted(txID) {
		t.Fatalf("transaction %d should be marked committed in WAL", txID)
	}
	if rec.FrameCount() != 2 {
		t.Fatalf("frame count = %d, want 2 (one page write + one commit mark)", rec.FrameCount())
	}
	if frame := decodeFirstPageWrite(t, walPath); frame.PageID() != page.ID(SysEnumsPageID) {
		t.Errorf("frame pageID = %d, want %d", frame.PageID(), SysEnumsPageID)
	}

	loaded, err := LoadCatalog(fm)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	if _, ok := loaded.GetEnumTypeByName("Tier"); !ok {
		t.Error("enum not found in the base file after LogPagesDDL with a non-nil IO")
	}
}

func TestLogPagesDDL_NilIOLeavesBaseFileToRecovery(t *testing.T) {
	cat, w, fm, dbPath, walPath := openLogPagesFixture(t)

	if _, err := cat.AddEnumType("Tier", []string{"bronze", "silver", "gold"}); err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}

	txID := uint32(302)
	if err := cat.LogPagesDDL(w, nil, txID, SysEnumsPageID); err != nil {
		t.Fatalf("LogPagesDDL: %v", err)
	}

	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL file: %v", err)
	}
	if !wal.AnalyzeWAL(walData).IsCommitted(txID) {
		t.Fatalf("transaction %d should be marked committed in WAL", txID)
	}

	// Reopen the base file with a fresh handle: the fixture's handle holds
	// the exclusive file lock.
	_ = fm.Close()
	reopened, err := storage.OpenFileManager(dbPath, os.O_RDWR)
	if err != nil {
		t.Fatalf("reopen base file: %v", err)
	}
	defer reopened.Close()

	loaded, err := LoadCatalog(reopened)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	if _, ok := loaded.GetEnumTypeByName("Tier"); ok {
		t.Error("enum must not be in the base file when LogPagesDDL got a nil IO; durability rests on WAL replay")
	}
}

func TestLogPagesDDL_FlushedImageCarriesFrameLSN(t *testing.T) {
	cat, w, fm, _, walPath := openLogPagesFixture(t)

	if _, err := cat.AddEnumType("Tier", []string{"bronze", "silver", "gold"}); err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}

	txID := uint32(303)
	if err := cat.LogPagesDDL(w, fm, txID, SysEnumsPageID); err != nil {
		t.Fatalf("LogPagesDDL: %v", err)
	}

	frameLSN := decodeFirstPageWrite(t, walPath).LSN()

	buf := make([]byte, page.PageSize)
	if err := fm.ReadPage(page.ID(SysEnumsPageID), buf); err != nil {
		t.Fatalf("ReadPage: %v", err)
	}
	stamped := binary.LittleEndian.Uint64(buf[16:24])
	if stamped != frameLSN {
		t.Errorf("flushed page LSN = %d, want the frame's %d (replay barrier)", stamped, frameLSN)
	}
}

func TestLogPagesDDL_TwoPagesOneCommit(t *testing.T) {
	cat, w, fm, _, walPath := openLogPagesFixture(t)

	if _, err := cat.AddTable("users", 20, []ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	txID := uint32(304)
	if err := cat.LogPagesDDL(w, fm, txID, SysTablesPageID, SysColumnsPageID); err != nil {
		t.Fatalf("LogPagesDDL: %v", err)
	}

	walData, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL file: %v", err)
	}
	rec := wal.AnalyzeWAL(walData)
	if !rec.IsCommitted(txID) {
		t.Fatalf("transaction %d should be marked committed in WAL", txID)
	}
	if rec.FrameCount() != 3 {
		t.Fatalf("frame count = %d, want 3 (two page writes + one commit mark)", rec.FrameCount())
	}
}

type syncCountingIO struct {
	storage.IO
	syncs  int
	writes int
}

func (s *syncCountingIO) WritePage(id page.ID, data []byte) error {
	s.writes++
	return s.IO.WritePage(id, data)
}

func (s *syncCountingIO) Sync() error {
	s.syncs++
	return s.IO.Sync()
}

func TestLogPagesDDL_DeferBaseSync(t *testing.T) {
	cat, w, fm, _, _ := openLogPagesFixture(t)
	spy := &syncCountingIO{IO: fm}

	// Default contract: LogPagesDDL syncs the base file.
	if _, err := cat.AddEnumType("Color", []string{"red", "blue"}); err != nil {
		t.Fatalf("AddEnumType 1: %v", err)
	}
	if err := cat.LogPagesDDL(w, spy, 401, SysEnumsPageID); err != nil {
		t.Fatalf("LogPagesDDL default: %v", err)
	}
	if spy.writes != 1 || spy.syncs != 1 {
		t.Fatalf("default mode writes=%d syncs=%d, want 1/1", spy.writes, spy.syncs)
	}

	// Deferred base sync (process-crash): still writes base pages, skips base Sync().
	cat.SetDeferBaseSync(true)
	if _, err := cat.AddEnumType("Shape", []string{"circle", "square"}); err != nil {
		t.Fatalf("AddEnumType 2: %v", err)
	}
	if err := cat.LogPagesDDL(w, spy, 402, SysEnumsPageID); err != nil {
		t.Fatalf("LogPagesDDL deferred: %v", err)
	}
	if spy.writes != 2 || spy.syncs != 1 {
		t.Fatalf("deferred mode writes=%d syncs=%d, want 2/1", spy.writes, spy.syncs)
	}
}
