package wal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

func buildStampedPageFrameData(t *testing.T, tag string) []byte {
	t.Helper()
	sp := page.NewSlottedPage(page.PageTypeHeap)
	if _, err := sp.Insert([]byte(tag)); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	sp.StampChecksum()
	return sp.Data()
}

func TestWALFault_TornFramesAndBitFlipsAcrossBoundaries(t *testing.T) {
	img1 := buildStampedPageFrameData(t, "committed-tx-1")
	img2 := buildStampedPageFrameData(t, "committed-tx-2")

	tx1Frames := buildWALBuffer([]struct {
		frame   *Frame
		payload []byte
	}{
		{frame: NewFrame(1, 1, 10, FrameTypePageWrite, page.PageSize), payload: img1},
		{frame: NewFrame(2, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
	})
	tx2PageWrite := buildWALBuffer([]struct {
		frame   *Frame
		payload []byte
	}{
		{frame: NewFrame(3, 2, 11, FrameTypePageWrite, page.PageSize), payload: img2},
	})
	tx2Commit := buildWALBuffer([]struct {
		frame   *Frame
		payload []byte
	}{
		{frame: NewFrame(4, 2, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
	})

	fullWAL := append(append(bytes.Clone(tx1Frames), tx2PageWrite...), tx2Commit...)

	cases := []struct {
		name         string
		truncateAt   int
		wantTruncOff int64
		wantPage11   bool
	}{
		{name: "torn_pagewrite_header", truncateAt: len(tx1Frames) + 12, wantTruncOff: int64(len(tx1Frames))},
		{
			name:         "torn_pagewrite_payload",
			truncateAt:   len(tx1Frames) + WALFrameHeaderSize + 1024,
			wantTruncOff: int64(len(tx1Frames)),
		},
		{
			name:         "torn_commit_mark_header",
			truncateAt:   len(tx1Frames) + len(tx2PageWrite) + 16,
			wantTruncOff: int64(len(tx1Frames) + len(tx2PageWrite)),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			walPath := filepath.Join(t.TempDir(), tc.name+".wal")
			buf := make([]byte, tc.truncateAt)
			copy(buf, fullWAL[:tc.truncateAt])
			if err := os.WriteFile(walPath, buf, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			rec, err := RecoverWALFile(walPath)
			if err != nil {
				t.Fatalf("RecoverWALFile: %v", err)
			}
			if rec.TruncatedOffset() != tc.wantTruncOff {
				t.Fatalf("TruncatedOffset = %d, want %d", rec.TruncatedOffset(), tc.wantTruncOff)
			}
			if !rec.IsCommitted(1) || rec.IsCommitted(2) {
				t.Fatalf("committed tx1=%v tx2=%v, want true/false", rec.IsCommitted(1), rec.IsCommitted(2))
			}

			fio := iotest.NewFaultIO()
			n, err := rec.RedoFile(walPath, fio)
			if err != nil {
				t.Fatalf("RedoFile: %v", err)
			}
			if n != 1 {
				t.Fatalf("RedoFile count = %d, want 1", n)
			}
			out := make([]byte, page.PageSize)
			if err := fio.ReadPage(10, out); err != nil {
				t.Fatalf("ReadPage(10): %v", err)
			}
			if err := fio.ReadPage(11, out); !errors.Is(err, storage.ErrShortRead) {
				t.Fatalf("uncommitted page 11 read = %v, want ErrShortRead", err)
			}

			// Opening Writer truncates the log cleanly and keeps writing from valid LSN 2.
			w, err := OpenWriter(walPath)
			if err != nil {
				t.Fatalf("OpenWriter: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close writer: %v", err)
			}
		})
	}

	t.Run("bit_flip_in_wal_frame_stops_cleanly_at_bad_frame", func(t *testing.T) {
		corrupt := make([]byte, len(fullWAL))
		copy(corrupt, fullWAL)
		// Flip bit inside tx2PageWrite's CRC / payload.
		corrupt[len(tx1Frames)+WALFrameHeaderSize+50] ^= 0x04

		rec := AnalyzeWAL(corrupt)
		if rec.TruncatedOffset() != int64(len(tx1Frames)) {
			t.Fatalf("TruncatedOffset = %d, want %d", rec.TruncatedOffset(), len(tx1Frames))
		}
		if !rec.IsCommitted(1) || rec.IsCommitted(2) {
			t.Fatalf("committed tx1=%v tx2=%v, want true/false", rec.IsCommitted(1), rec.IsCommitted(2))
		}
	})
}

func TestWALFault_PowerLossSimAndCheckpointerErrors(t *testing.T) {
	t.Run("crashsim_power_loss_drops_and_tears_pending_writes_healed_by_wal", func(t *testing.T) {
		sim := iotest.NewCrashSimIO()
		p10V1 := buildStampedPageFrameData(t, "v1")
		if err := sim.WritePage(10, p10V1); err != nil {
			t.Fatalf("WritePage v1: %v", err)
		}
		if err := sim.Sync(); err != nil {
			t.Fatalf("Sync v1: %v", err)
		}

		// Commit v2 to WAL frames, write unsynced v2 onto base storage, then simulate power loss
		// that drops or tears pending base pages.
		p10V2 := buildStampedPageFrameData(t, "v2")
		p11V2 := buildStampedPageFrameData(t, "p11-v2")
		if err := sim.WritePage(10, p10V2); err != nil {
			t.Fatalf("pending WritePage 10: %v", err)
		}
		if err := sim.WritePage(11, p11V2); err != nil {
			t.Fatalf("pending WritePage 11: %v", err)
		}

		walBuf := buildWALBuffer([]struct {
			frame   *Frame
			payload []byte
		}{
			{frame: NewFrame(5, 1, 10, FrameTypePageWrite, page.PageSize), payload: p10V2},
			{frame: NewFrame(6, 1, 11, FrameTypePageWrite, page.PageSize), payload: p11V2},
			{frame: NewFrame(7, 1, InvalidPageIDMarker, FrameTypeCommitMark, 0), payload: nil},
		})

		crashed := sim.SimulatePowerLoss(99, 0.5, 0.5)
		if _, err := Replay(walBuf, crashed); err != nil {
			t.Fatalf("Replay over crashed snapshot: %v", err)
		}

		for _, tc := range []struct {
			id   page.ID
			want []byte
		}{
			{id: 10, want: []byte("v2")},
			{id: 11, want: []byte("p11-v2")},
		} {
			got := make([]byte, page.PageSize)
			if err := crashed.ReadPage(tc.id, got); err != nil {
				t.Fatalf("ReadPage(%d): %v", tc.id, err)
			}
			sp, err := page.WrapSlottedPageValue(got)
			if err != nil {
				t.Fatalf("Wrap(%d): %v", tc.id, err)
			}
			if err := sp.VerifyChecksum(); err != nil {
				t.Fatalf("VerifyChecksum(%d): %v", tc.id, err)
			}
			slot0, err := sp.Get(0)
			if err != nil || !bytes.Equal(slot0, tc.want) {
				t.Fatalf("page %d slot 0 = %q (%v), want %q", tc.id, slot0, err, tc.want)
			}
		}
	})

	t.Run("checkpointer_enospc_and_eio_do_not_advance_checkpoint_lsn", func(t *testing.T) {
		walPath := filepath.Join(t.TempDir(), "cp_fault.wal")
		w, err := OpenWriter(walPath)
		if err != nil {
			t.Fatalf("OpenWriter: %v", err)
		}
		defer func() { _ = w.Close() }()

		p10 := buildStampedPageFrameData(t, "cp-row")
		if _, err := w.AppendPageWrite(1, 10, p10); err != nil {
			t.Fatalf("AppendPageWrite: %v", err)
		}
		if _, err := w.WriteCommitMark(1); err != nil {
			t.Fatalf("WriteCommitMark: %v", err)
		}

		src := newMapDirtySource()
		src.Mark(10, p10)

		fio := iotest.NewFaultIO()
		hdr := storage.NewDefaultHeader0()
		_ = fio.WritePage(0, make([]byte, page.PageSize))
		cp, err := NewCheckpointer(w, fio, src, &hdr)
		if err != nil {
			t.Fatalf("NewCheckpointer: %v", err)
		}

		// ENOSPC on WritePage during checkpoint must leave CheckpointLSN at 0 and keep dirty page queued.
		fio.FailAllWrites = true
		fio.WritePageErr = syscall.ENOSPC
		if ran, cerr := cp.MaybeCheckpoint(true); cerr == nil || !errors.Is(cerr, syscall.ENOSPC) || ran {
			t.Fatalf("MaybeCheckpoint ENOSPC = (%v, %v), want (false, ENOSPC)", ran, cerr)
		}
		fio.FailAllWrites = false
		if cp.CheckpointLSN() != 0 {
			t.Fatalf("CheckpointLSN = %d after ENOSPC, want 0", cp.CheckpointLSN())
		}
		if len(src.DirtyPages()) == 0 {
			t.Fatal("dirty page cleared despite failed checkpoint write")
		}

		// EIO on Sync during checkpoint also keeps CheckpointLSN at 0 and retains dirty pages for retry.
		fio.SyncFailures = 1
		fio.SyncErr = syscall.EIO
		if ran, cerr := cp.MaybeCheckpoint(true); cerr == nil || !errors.Is(cerr, syscall.EIO) || ran {
			t.Fatalf("MaybeCheckpoint EIO = (%v, %v), want (false, EIO)", ran, cerr)
		}
		if cp.CheckpointLSN() != 0 {
			t.Fatalf("CheckpointLSN = %d after EIO sync, want 0", cp.CheckpointLSN())
		}
		if len(src.DirtyPages()) == 0 {
			t.Fatal("dirty page cleared despite failed checkpoint sync")
		}

		// Recovery retry succeeds once fault clears.
		if ran, cerr := cp.MaybeCheckpoint(true); cerr != nil || !ran {
			t.Fatalf("MaybeCheckpoint retry = (%v, %v), want (true, nil)", ran, cerr)
		}
		if cp.CheckpointLSN() != w.LSN() {
			t.Fatalf("CheckpointLSN = %d after retry, want %d", cp.CheckpointLSN(), w.LSN())
		}
	})
}
