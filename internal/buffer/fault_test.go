package buffer

import (
	"errors"
	"syscall"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

type batchFaultIO struct {
	*iotest.FaultIO
}

func (b *batchFaultIO) ReadPages(start page.ID, dst []byte) (int, error) {
	pages := len(dst) / page.PageSize
	read := 0
	for i := range pages {
		off := i * page.PageSize
		if err := b.ReadPage(start+page.ID(i), dst[off:off+page.PageSize]); err != nil {
			if read > 0 && errors.Is(err, storage.ErrShortRead) {
				return read, nil
			}
			return read, err
		}
		read++
	}
	return read, nil
}

func writeStampedHeapPage(t *testing.T, io storage.IO, id page.ID, payload []byte) {
	t.Helper()
	sp := page.NewSlottedPage(page.PageTypeHeap)
	if len(payload) > 0 {
		if _, err := sp.Insert(payload); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	sp.StampChecksum()
	if err := io.WritePage(id, sp.Data()); err != nil {
		t.Fatalf("WritePage(%d): %v", id, err)
	}
}

func TestPool_FaultInjection_BitFlipEIOAndENOSPC(t *testing.T) {
	t.Run("bit_flip_checksum_mismatch_fetch_and_readahead", func(t *testing.T) {
		fio := iotest.NewFaultIO()
		writeStampedHeapPage(t, fio, 10, []byte("page-10-valid"))
		writeStampedHeapPage(t, fio, 11, []byte("page-11-valid"))
		writeStampedHeapPage(t, fio, 12, []byte("page-12-corrupt"))
		if err := fio.CorruptBit(10, 4000, 0); err != nil {
			t.Fatalf("CorruptBit 10: %v", err)
		}
		if err := fio.CorruptBit(12, 4000, 2); err != nil {
			t.Fatalf("CorruptBit 12: %v", err)
		}

		bio := &batchFaultIO{FaultIO: fio}
		pool, err := NewPool(bio, 4)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}

		// FetchPage must reject corrupt page 10 with ErrChecksumMismatch and leave no resident/pinned frame.
		if _, err := pool.FetchPage(10); !errors.Is(err, page.ErrChecksumMismatch) {
			t.Fatalf("FetchPage(10) err = %v, want ErrChecksumMismatch", err)
		}
		if _, err := pool.PinCount(10); !errors.Is(err, ErrPageNotInPool) {
			t.Fatalf("PinCount(10) after failed fetch = %v, want ErrPageNotInPool", err)
		}

		// FetchPageWithReadAhead on target corrupt page 12 fails with ErrChecksumMismatch;
		// valid neighbor 11 read ahead stays unpinned and clean.
		if _, err := pool.FetchPageWithReadAhead(11, 4); err != nil {
			t.Fatalf("FetchPageWithReadAhead(11): %v", err)
		}
		_ = pool.UnpinPage(11, false)
		if n, err := pool.PinCount(11); err != nil || n != 0 {
			t.Fatalf("PinCount(11) = %d, %v; want 0, nil", n, err)
		}
		if _, err := pool.FetchPageWithReadAhead(12, 4); !errors.Is(err, page.ErrChecksumMismatch) {
			t.Fatalf("FetchPageWithReadAhead(12) err = %v, want ErrChecksumMismatch", err)
		}
	})

	t.Run("read_eio_leaves_zero_leaked_pins", func(t *testing.T) {
		fio := iotest.NewFaultIO()
		writeStampedHeapPage(t, fio, 5, []byte("ok"))
		fio.ReadPageFailOn = []int{1}
		fio.ReadPageErr = syscall.EIO

		pool, err := NewPool(fio, 2)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		if _, err := pool.FetchPage(5); !errors.Is(err, syscall.EIO) {
			t.Fatalf("FetchPage(5) err = %v, want EIO", err)
		}
		if _, err := pool.PinCount(5); !errors.Is(err, ErrPageNotInPool) {
			t.Fatalf("PinCount(5) after EIO = %v, want ErrPageNotInPool", err)
		}
		// Subsequent read succeeds once transient EIO passes.
		f, err := pool.FetchPage(5)
		if err != nil {
			t.Fatalf("FetchPage(5) retry: %v", err)
		}
		if f == nil {
			t.Fatal("expected valid frame on retry")
		}
		_ = pool.UnpinPage(5, false)
	})

	t.Run("enospc_flush_and_eviction_preserve_dirty_frames_for_retry", func(t *testing.T) {
		fio := iotest.NewFaultIO()
		writeStampedHeapPage(t, fio, 1, []byte("p1"))
		writeStampedHeapPage(t, fio, 2, []byte("p2"))

		// Allow pages < 20 initially, fail writes to page >= 20 with ENOSPC.
		fio.MaxPages = 20
		pool, err := NewPool(fio, 1)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		f, err := pool.NewPageWithID(20)
		if err != nil {
			t.Fatalf("NewPageWithID(20): %v", err)
		}
		_, _ = page.InitSlottedPage(f.Data(), page.PageTypeHeap)
		if err := pool.UnpinPage(20, true); err != nil {
			t.Fatalf("UnpinPage(20): %v", err)
		}

		// FlushPage and eviction-induced FetchPage(1) both fail with ENOSPC while preserving dirty frame 20.
		if err := pool.FlushPage(20); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("FlushPage(20) err = %v, want ENOSPC", err)
		}
		if _, err := pool.FetchPage(1); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("FetchPage(1) during ENOSPC eviction err = %v, want ENOSPC", err)
		}
		dirty := pool.DirtyPageIDs()
		if len(dirty) != 1 || dirty[0] != 20 {
			t.Fatalf("dirty pages after ENOSPC = %v, want [20]", dirty)
		}

		// Once disk space is freed (MaxPages lifted), flush and eviction succeed.
		fio.MaxPages = 0
		if err := pool.FlushPage(20); err != nil {
			t.Fatalf("FlushPage(20) retry: %v", err)
		}
		if _, err := pool.FetchPage(1); err != nil {
			t.Fatalf("FetchPage(1) retry: %v", err)
		}
		_ = pool.UnpinPage(1, false)
	})

	t.Run("readahead_skips_free_page_for_reuse", func(t *testing.T) {
		fio := iotest.NewFaultIO()
		writeStampedHeapPage(t, fio, 10, []byte("live-row"))
		freeSP := page.NewSlottedPage(page.PageTypeFree)
		freeSP.StampChecksum()
		if err := fio.WritePage(11, freeSP.Data()); err != nil {
			t.Fatalf("WritePage free 11: %v", err)
		}

		bio := &batchFaultIO{FaultIO: fio}
		pool, err := NewPool(bio, 8)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}

		f, err := pool.FetchPageWithReadAhead(10, 4)
		if err != nil {
			t.Fatalf("FetchPageWithReadAhead(10): %v", err)
		}
		_ = pool.UnpinPage(10, false)
		if f == nil {
			t.Fatal("expected resident frame for page 10")
		}

		if _, err := pool.PinCount(11); !errors.Is(err, ErrPageNotInPool) {
			t.Fatalf("free page 11 PinCount err = %v, want ErrPageNotInPool", err)
		}
		reused, err := pool.NewPageWithID(11)
		if err != nil {
			t.Fatalf("NewPageWithID(11) after readahead: %v", err)
		}
		if reused == nil {
			t.Fatal("expected reused frame for page 11")
		}
		_ = pool.UnpinPage(11, true)
	})
}
