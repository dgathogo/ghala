package wal

// Tests in this file validate the AppendPageWrite contract: a page-write
// frame is constructed and appended in one step, carries the caller's
// transaction ID, page ID, and full page image as payload, returns the
// assigned LSN, refuses an image larger than one page instead of truncating
// it, and reports a closed writer.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func openPageWriteWriter(t *testing.T, name string) (*Writer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w, path
}

// readFirstFrame decodes the first frame in the WAL file and returns it with
// its payload.
func readFirstFrame(t *testing.T, path string) (*Frame, []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read WAL file: %v", err)
	}
	var frame Frame
	if err := frame.Decode(data); err != nil {
		t.Fatalf("decode first frame: %v", err)
	}
	payload := data[WALFrameHeaderSize : WALFrameHeaderSize+int(frame.PayloadLength())]
	return &frame, payload
}

func TestAppendPageWrite_FrameIdentity(t *testing.T) {
	w, path := openPageWriteWriter(t, "identity.wal")

	img := make([]byte, page.PageSize)
	img[0] = 0xAB
	img[page.PageSize-1] = 0xCD

	lsn, err := w.AppendPageWrite(7, page.ID(42), img)
	if err != nil {
		t.Fatalf("AppendPageWrite: %v", err)
	}
	if lsn != 1 {
		t.Fatalf("first LSN = %d, want 1", lsn)
	}

	frame, payload := readFirstFrame(t, path)
	if !frame.IsPageWrite() {
		t.Fatalf("frame type = %d, want a page write", frame.FrameType())
	}
	if frame.TxID() != 7 {
		t.Errorf("frame txID = %d, want 7", frame.TxID())
	}
	if frame.PageID() != page.ID(42) {
		t.Errorf("frame pageID = %d, want 42", frame.PageID())
	}
	if frame.LSN() != lsn {
		t.Errorf("frame LSN = %d, want the returned %d", frame.LSN(), lsn)
	}
	if !bytes.Equal(payload, img) {
		t.Error("frame payload must be the full page image")
	}

	// LSNs advance across successive page writes.
	second, err := w.AppendPageWrite(7, page.ID(43), img)
	if err != nil {
		t.Fatalf("second AppendPageWrite: %v", err)
	}
	if second != lsn+1 {
		t.Errorf("second LSN = %d, want %d", second, lsn+1)
	}
}

func TestAppendPageWrite_RejectsOversizedImage(t *testing.T) {
	w, _ := openPageWriteWriter(t, "oversize.wal")

	lsnBefore := w.LSN()
	if _, err := w.AppendPageWrite(1, page.ID(1), make([]byte, page.PageSize+1)); err == nil {
		t.Fatal("an image larger than one page must be rejected, not truncated")
	}
	if w.LSN() != lsnBefore {
		t.Errorf("a rejected append must not consume an LSN: before %d, after %d", lsnBefore, w.LSN())
	}
}

func TestAppendPageWrite_ClosedWriter(t *testing.T) {
	w, _ := openPageWriteWriter(t, "closed.wal")
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := w.AppendPageWrite(1, page.ID(1), make([]byte, page.PageSize)); !errors.Is(err, ErrWALClosed) {
		t.Fatalf("AppendPageWrite on closed writer: got %v, want ErrWALClosed", err)
	}
}
