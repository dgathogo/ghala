package wal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/storage/iotest"
)

// buildWALBuffer appends the given (frame, payload) pairs into a single WAL buffer.
func buildWALBuffer(frames []struct {
	frame   *Frame
	payload []byte
},
) []byte {
	total := 0
	for _, f := range frames {
		total += f.frame.TotalSize()
	}
	buf := make([]byte, total)
	offset := 0
	for _, f := range frames {
		_ = f.frame.Encode(buf[offset:], f.payload)
		offset += f.frame.TotalSize()
	}
	return buf
}

// recoveryWithCommittedTxID builds a WAL containing a single Commit Mark for txID and
// returns the recovery state with that TxID committed.
func recoveryWithCommittedTxID(txID uint32) *Recovery {
	frame := NewFrame(1, txID, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	buf := make([]byte, WALFrameHeaderSize)
	_ = frame.Encode(buf, nil)
	return AnalyzeWAL(buf)
}

func TestWALRecovery_EmptyWAL(t *testing.T) {
	rec := AnalyzeWAL(make([]byte, 0))
	if rec.FrameCount() != 0 {
		t.Errorf("frame count = %d, expected 0", rec.FrameCount())
	}
	if rec.TruncatedOffset() != -1 {
		t.Errorf("truncated offset = %d, expected -1", rec.TruncatedOffset())
	}
	if rec.IsCommitted(1) {
		t.Error("no TxID should be committed in empty WAL")
	}
}

func TestWALRecovery_CommittedTxIDSet(t *testing.T) {
	// Tx 10: page write + commit -> committed
	// Tx 20: page write + abort -> not committed
	// Tx 30: page write only (crash, no commit) -> not committed
	frames := []struct {
		frame   *Frame
		payload []byte
	}{
		{frame: NewFrame(1, 10, 1, FrameTypePageWrite, 4), payload: []byte("abcd")},
		{frame: NewFrame(2, 10, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
		{frame: NewFrame(3, 20, 2, FrameTypePageWrite, 4), payload: []byte("efgh")},
		{frame: NewFrame(4, 20, InvalidPageIDMarker, FrameTypeAbortMark, 0), payload: nil},
		{frame: NewFrame(5, 30, 3, FrameTypePageWrite, 4), payload: []byte("ijkl")},
	}

	buf := buildWALBuffer(frames)
	rec := AnalyzeWAL(buf)

	if rec.FrameCount() != 5 {
		t.Errorf("frame count = %d, expected 5", rec.FrameCount())
	}
	if !rec.IsCommitted(10) {
		t.Error("Tx 10 should be committed")
	}
	if rec.IsCommitted(20) {
		t.Error("Tx 20 (aborted) should NOT be committed")
	}
	if rec.IsCommitted(30) {
		t.Error("Tx 30 (no commit mark) should NOT be committed")
	}
	if rec.TruncatedOffset() != -1 {
		t.Errorf("truncated offset = %d, expected -1", rec.TruncatedOffset())
	}
}

func TestWALRecovery_TruncateAtCorruptedFrame(t *testing.T) {
	frames := []struct {
		frame   *Frame
		payload []byte
	}{
		{frame: NewFrame(1, 10, 1, FrameTypePageWrite, 4), payload: []byte("abcd")},
		{frame: NewFrame(2, 10, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
		{frame: NewFrame(3, 20, 2, FrameTypePageWrite, 4), payload: []byte("efgh")},
	}

	buf := buildWALBuffer(frames)

	// Corrupt a byte in the third frame's payload (checksum mismatch)
	corruptOffset := 2*WALFrameHeaderSize + 4 // start of frame 3's payload
	buf[corruptOffset] ^= 0xFF

	rec := AnalyzeWAL(buf)

	// Frames 1-2 scanned, frame 3 corrupted -> truncate at frame 3's offset
	if rec.FrameCount() != 2 {
		t.Errorf("frame count = %d, expected 2", rec.FrameCount())
	}
	if rec.TruncatedOffset() != int64(2*WALFrameHeaderSize+4) {
		t.Errorf("truncated offset = %d, expected %d", rec.TruncatedOffset(), 2*WALFrameHeaderSize+4)
	}
	if !rec.IsCommitted(10) {
		t.Error("Tx 10 before corruption should be committed")
	}
}

func TestWALRecovery_ShouldReplayPageWrite(t *testing.T) {
	// Committed page write with LSN > page LSN -> replay
	committed := NewFrame(100, 10, 5, FrameTypePageWrite, 0)
	rec := recoveryWithCommittedTxID(10)

	if !rec.ShouldReplay(committed, 50) {
		t.Error("committed page write with LSN 100 > page LSN 50 should replay")
	}

	// Committed page write with LSN <= page LSN -> skip (newer state on disk)
	if rec.ShouldReplay(committed, 100) {
		t.Error("page write with LSN == page LSN should be skipped")
	}
	if rec.ShouldReplay(committed, 200) {
		t.Error("page write with LSN < page LSN should be skipped")
	}
}

func TestWALRecovery_ShouldReplayUncommitted(t *testing.T) {
	// Uncommitted page write -> discard (crash rollback)
	uncommitted := NewFrame(100, 99, 5, FrameTypePageWrite, 0)
	rec := recoveryWithCommittedTxID(10)

	if rec.ShouldReplay(uncommitted, 0) {
		t.Error("uncommitted page write should not replay")
	}
}

func TestWALRecovery_ShouldReplayNonDataFrame(t *testing.T) {
	// Commit/Abort marks are never replayed as data
	commitMark := NewFrame(100, 10, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	rec := recoveryWithCommittedTxID(10)

	if rec.ShouldReplay(commitMark, 0) {
		t.Error("commit mark should not be replayed as data")
	}
}

func TestWALRecovery_TornPayloadDoesNotPanic(t *testing.T) {
	// A PageWrite frame claiming PageSize bytes payload, but truncated
	// mid-payload with cap == len so slicing out of bounds panics.
	frame := NewFrame(1, 10, 1, FrameTypePageWrite, page.PageSize)
	full := make([]byte, frame.TotalSize())
	_ = frame.Encode(full, make([]byte, page.PageSize))

	torn := make([]byte, WALFrameHeaderSize+10)
	copy(torn, full)

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("AnalyzeWAL panicked on torn payload: %v", r)
		}
	}()

	rec := AnalyzeWAL(torn)
	if rec.FrameCount() != 0 {
		t.Errorf("frame count = %d, expected 0 for torn payload", rec.FrameCount())
	}
	if rec.TruncatedOffset() != 0 {
		t.Errorf("truncated offset = %d, expected 0", rec.TruncatedOffset())
	}
}

func TestWALRecovery_MaxLSN(t *testing.T) {
	frames := []struct {
		frame   *Frame
		payload []byte
	}{
		{frame: NewFrame(10, 1, 1, FrameTypePageWrite, 0), payload: nil},
		{frame: NewFrame(25, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
	}
	buf := buildWALBuffer(frames)
	rec := AnalyzeWAL(buf)
	if rec.MaxLSN() != 25 {
		t.Fatalf("expected max LSN 25, got %d", rec.MaxLSN())
	}
}

func TestWALRecovery_RecoverWALFile(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "recover_test.wal")

	// 1. Non-existent file returns clean recovery
	rec, err := RecoverWALFile(walPath)
	if err != nil {
		t.Fatalf("RecoverWALFile on missing file failed: %v", err)
	}
	if rec.TruncatedOffset() != -1 {
		t.Errorf("expected truncatedOffset -1, got %d", rec.TruncatedOffset())
	}

	// 2. File with valid frames + torn trailing bytes
	f1 := NewFrame(1, 10, 1, FrameTypePageWrite, 4)
	f2 := NewFrame(2, 10, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	validBuf := buildWALBuffer([]struct {
		frame   *Frame
		payload []byte
	}{
		{frame: f1, payload: []byte("data")},
		{frame: f2, payload: nil},
	})

	corruptData := append(validBuf, []byte("garbage-torn-write")...)
	if err := os.WriteFile(walPath, corruptData, 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	rec, err = RecoverWALFile(walPath)
	if err != nil {
		t.Fatalf("RecoverWALFile failed: %v", err)
	}
	if rec.FrameCount() != 2 {
		t.Errorf("expected 2 frames, got %d", rec.FrameCount())
	}
	if rec.TruncatedOffset() != int64(len(validBuf)) {
		t.Errorf("expected truncatedOffset %d, got %d", len(validBuf), rec.TruncatedOffset())
	}
	if !rec.IsCommitted(10) {
		t.Errorf("Tx 10 should be committed")
	}

	// Verify file was truncated on disk
	fi, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if fi.Size() != int64(len(validBuf)) {
		t.Errorf("file size on disk = %d, expected %d", fi.Size(), len(validBuf))
	}
}

func TestWALRecovery_Replay(t *testing.T) {
	// 1. Nil / short input handling
	if n, err := Replay(nil, nil); err != nil || n != 0 {
		t.Fatalf("Replay(nil, nil) = %d, %v; expected 0, nil", n, err)
	}
	fio := iotest.NewFaultIO()
	if n, err := Replay([]byte("short"), fio); err != nil || n != 0 {
		t.Fatalf("Replay(short, fio) = %d, %v; expected 0, nil", n, err)
	}

	// 2. Build a WAL with:
	// - Tx 1: committed, page 10 write (payload of page.PageSize)
	// - Tx 2: uncommitted, page 11 write
	// - Tx 3: committed, page 12 write (with LSN=3, but page 12 already has LSN=5 on disk)
	p10 := page.NewSlottedPage(page.PageTypeHeap)
	f1 := NewFrame(1, 1, 10, FrameTypePageWrite, page.PageSize)
	f1Commit := NewFrame(2, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)

	f2 := NewFrame(3, 2, 11, FrameTypePageWrite, page.PageSize) // uncommitted

	p12 := page.NewSlottedPage(page.PageTypeHeap)
	f3 := NewFrame(4, 3, 12, FrameTypePageWrite, page.PageSize)
	f3Commit := NewFrame(5, 3, InvalidPageIDMarker, FrameTypeCommitMark, 0)

	walBuf := buildWALBuffer([]struct {
		frame   *Frame
		payload []byte
	}{
		{frame: f1, payload: p10.Data()},
		{frame: f1Commit, payload: nil},
		{frame: f2, payload: make([]byte, page.PageSize)},
		{frame: f3, payload: p12.Data()},
		{frame: f3Commit, payload: nil},
	})

	// Pre-seed disk: page 12 already has LSN 10 (newer than frame LSN 4)
	existingP12 := page.NewSlottedPage(page.PageTypeHeap)
	existingP12.SetPageLSN(10)
	_ = fio.WritePage(12, existingP12.Data())

	replayed, err := Replay(walBuf, fio)
	if err != nil {
		t.Fatalf("Replay failed: %v", err)
	}
	if replayed != 1 {
		t.Fatalf("replayed count = %d, expected 1 (only page 10)", replayed)
	}

	// 3. Write failure propagates
	fioFail := iotest.NewFaultIO()
	fioFail.FailAllWrites = true
	_, err = Replay(walBuf, fioFail)
	if !errors.Is(err, iotest.ErrInjected) {
		t.Fatalf("expected ErrInjected, got %v", err)
	}
}

func TestWALRecovery_ReplayIsIdempotentAndHealsTornDiskPage(t *testing.T) {
	p10 := page.NewSlottedPage(page.PageTypeHeap)
	if _, err := p10.Insert([]byte("hello-world")); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	p10.StampChecksum()

	f1 := NewFrame(7, 1, 10, FrameTypePageWrite, page.PageSize)
	f2 := NewFrame(8, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	walBuf := buildWALBuffer([]struct {
		frame   *Frame
		payload []byte
	}{
		{frame: f1, payload: p10.Data()},
		{frame: f2, payload: nil},
	})

	walPath := filepath.Join(t.TempDir(), "idem.wal")
	if err := os.WriteFile(walPath, walBuf, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	fio := iotest.NewFaultIO()
	n1, err := ReplayFile(walPath, fio)
	if err != nil {
		t.Fatalf("ReplayFile pass 1: %v", err)
	}
	if n1 != 1 {
		t.Fatalf("pass 1 replayed = %d, want 1", n1)
	}

	firstImg := make([]byte, page.PageSize)
	if err := fio.ReadPage(10, firstImg); err != nil {
		t.Fatalf("ReadPage: %v", err)
	}
	sp, err := page.WrapSlottedPageValue(firstImg)
	if err != nil {
		t.Fatalf("WrapSlottedPageValue: %v", err)
	}
	if sp.PageLSN() != 7 {
		t.Fatalf("replayed PageLSN = %d, want 7", sp.PageLSN())
	}
	if err := sp.VerifyChecksum(); err != nil {
		t.Fatalf("VerifyChecksum after replay: %v", err)
	}

	n2, err := ReplayFile(walPath, fio)
	if err != nil {
		t.Fatalf("ReplayFile pass 2: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("pass 2 replayed = %d, want 0 (idempotent)", n2)
	}
	secondImg := make([]byte, page.PageSize)
	if err := fio.ReadPage(10, secondImg); err != nil {
		t.Fatalf("ReadPage 2: %v", err)
	}
	if !bytes.Equal(firstImg, secondImg) {
		t.Fatal("disk page changed during second WAL replay")
	}

	// Simulate a torn/corrupt on-disk page with bogus high LSN bytes -> Replay heals it.
	tornImg := make([]byte, page.PageSize)
	copy(tornImg, firstImg)
	tsp, _ := page.WrapSlottedPage(tornImg)
	tsp.SetPageLSN(99999) // without re-stamping checksum -> invalid CRC
	if err := fio.WritePage(10, tornImg); err != nil {
		t.Fatalf("WritePage torn: %v", err)
	}
	n3, err := Replay(walBuf, fio)
	if err != nil {
		t.Fatalf("Replay healing torn page: %v", err)
	}
	if n3 != 1 {
		t.Fatalf("healing replay count = %d, want 1", n3)
	}
	healed := make([]byte, page.PageSize)
	_ = fio.ReadPage(10, healed)
	if !bytes.Equal(firstImg, healed) {
		t.Fatal("torn on-disk page was not healed to exact committed WAL image")
	}
}

func TestAnalyzeWALFileReadOnly_DoesNotModifyFile(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.wal")
	rec, err := AnalyzeWALFileReadOnly(missing)
	if err != nil {
		t.Fatalf("AnalyzeWALFileReadOnly missing: %v", err)
	}
	if rec.FrameCount() != 0 {
		t.Fatalf("missing FrameCount = %d, want 0", rec.FrameCount())
	}

	walPath := filepath.Join(dir, "ro.wal")
	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	img := make([]byte, page.PageSize)
	if _, err := w.AppendPageWrite(1, 10, img); err != nil {
		t.Fatalf("AppendPageWrite: %v", err)
	}
	if err := w.Commit(1); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close writer: %v", err)
	}

	// Append torn trailing bytes and chmod 0444 to prove zero writes/truncation occur.
	f, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.Write([]byte{0xDE, 0xAD, 0xBE, 0xEF}); err != nil {
		_ = f.Close()
		t.Fatalf("write torn tail: %v", err)
	}
	_ = f.Close()
	if err := os.Chmod(walPath, 0o444); err != nil {
		t.Fatalf("chmod 0444: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(walPath, 0o600) })

	before, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("ReadFile before: %v", err)
	}

	roRec, err := AnalyzeWALFileReadOnly(walPath)
	if err != nil {
		t.Fatalf("AnalyzeWALFileReadOnly: %v", err)
	}
	if !roRec.IsCommitted(1) || roRec.FrameCount() == 0 {
		t.Fatalf("expected committed tx 1 in roRec, got frames=%d", roRec.FrameCount())
	}

	after, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("ReadFile after: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("AnalyzeWALFileReadOnly modified the WAL file on disk")
	}

	// Table-driven corrupt/short/uncommitted WAL cases must stop safely without modifying files.
	for _, tc := range []struct {
		name      string
		data      []byte
		wantCount int
	}{
		{"short header (<32B)", make([]byte, WALFrameHeaderSize-1), 0},
		{"corrupt header CRC", func() []byte {
			b := slices.Clone(before)
			b[WALFrameHeaderSize-1] ^= 0xFF
			return b
		}(), 0},
		{"uncommitted trailing tx", func() []byte {
			p2 := filepath.Join(dir, "uncomm.wal")
			w2, _ := OpenWriter(p2)
			_, _ = w2.AppendPageWrite(99, 7, img)
			_ = w2.Close()
			ub, _ := os.ReadFile(p2)
			return ub
		}(), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "corrupt_"+strings.ReplaceAll(tc.name, " ", "_")+".wal")
			if err := os.WriteFile(p, tc.data, 0o444); err != nil {
				t.Fatalf("write corrupt wal: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
			gotRec, aerr := AnalyzeWALFileReadOnly(p)
			if aerr != nil {
				t.Fatalf("AnalyzeWALFileReadOnly(%s): %v", tc.name, aerr)
			}
			if gotRec.FrameCount() != tc.wantCount {
				t.Fatalf("FrameCount = %d, want %d", gotRec.FrameCount(), tc.wantCount)
			}
			if gotRec.IsCommitted(99) {
				t.Fatal("uncommitted tx 99 must not be marked committed")
			}
			afterBytes, _ := os.ReadFile(p)
			if !bytes.Equal(tc.data, afterBytes) {
				t.Fatalf("AnalyzeWALFileReadOnly(%s) modified file", tc.name)
			}
		})
	}
}
