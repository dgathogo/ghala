package epoch

import (
	"bytes"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Tests Lock-Free Page Directory, Dual-Buffer Atomic Pointer Swap, and
// Epoch-Based Memory Reclamation for Copy-on-Write (CoW) page updates.

func TestPageDirectory_AtomicPointerSwap(t *testing.T) {
	reclaimer := NewReclaimer(16)
	defer reclaimer.Close()

	pd := NewDirectory(100, reclaimer)

	bufA := reclaimer.Allocate()
	bufA[0] = 0xAA
	bufA[page.PageSize-1] = 0xAA

	// Set initial page 1 to Version A
	pd.Store(1, bufA)

	loaded := pd.Load(1)
	if loaded == nil || loaded[0] != 0xAA || loaded[page.PageSize-1] != 0xAA {
		t.Fatalf("failed to load initial page buffer")
	}

	// Prepare Version B
	bufB := reclaimer.Allocate()
	bufB[0] = 0xBB
	bufB[page.PageSize-1] = 0xBB

	// Atomically swap 1 from Version A to Version B
	swapped := pd.CompareAndSwap(1, bufA, bufB)
	if !swapped {
		t.Fatalf("CompareAndSwap failed")
	}

	loadedB := pd.Load(1)
	if loadedB == nil || loadedB[0] != 0xBB || loadedB[page.PageSize-1] != 0xBB {
		t.Fatalf("failed to load swapped page buffer B")
	}
}

func TestReclaimer_MemorySafetyAndCanary(t *testing.T) {
	reclaimer := NewReclaimer(8)
	defer reclaimer.Close()

	pd := NewDirectory(10, reclaimer)
	cow := NewCoWManager(pd, reclaimer)

	// Initialize page 5 with initial data
	initBuf := reclaimer.Allocate()
	copy(initBuf[:4], []byte("INIT"))
	pd.Store(5, initBuf)

	// Reader 1 enters epoch
	readerID, epoch := reclaimer.Enter()
	rBuf := pd.Load(5)
	if string(rBuf[:4]) != "INIT" {
		t.Fatalf("reader 1 saw unexpected data: %s", string(rBuf[:4]))
	}

	// Writer performs CoW update
	oldBuf, newBuf, err := cow.BeginCoW(5)
	if err != nil {
		t.Fatalf("BeginCoW failed: %v", err)
	}
	copy(newBuf[:4], []byte("VER2"))
	cow.CommitCoW(5, oldBuf, newBuf)

	// Old buffer should NOT be reclaimed yet because Reader 1 is still active in old epoch
	reclaimed := reclaimer.Reclaim()
	if reclaimed != 0 {
		t.Fatalf("expected 0 reclaimed buffers while reader is active, got %d", reclaimed)
	}

	// Reader 1 should still safely see its buffer unchanged
	if string(rBuf[:4]) != "INIT" {
		t.Fatalf("active reader buffer corrupted: %s", string(rBuf[:4]))
	}

	// Reader 1 exits
	reclaimer.Exit(readerID)

	// Now reclaim should free the retired buffer and clear it (memclr)
	reclaimed = reclaimer.Reclaim()
	if reclaimed != 1 {
		t.Fatalf("expected 1 reclaimed buffer after reader exited, got %d", reclaimed)
	}

	// The retired buffer must have been zeroed (memclr)
	zeroBuf := [page.PageSize]byte{}
	if !bytes.Equal(oldBuf[:], zeroBuf[:]) {
		t.Fatalf("reclaimed buffer was not cleared before returning to pool")
	}
	_ = epoch
}

func TestCoW_ConcurrentReadersAndWriters(t *testing.T) {
	// Stress test: 32 concurrent readers continuously reading via atomic.Pointer.Load()
	// and a concurrent writer updating pages via CoW pointer swaps.
	reclaimer := NewReclaimer(64)
	defer reclaimer.Close()

	pd := NewDirectory(16, reclaimer)
	cow := NewCoWManager(pd, reclaimer)

	const numPages = 8
	for i := range page.ID(numPages) {
		buf := reclaimer.Allocate()
		buf[0] = byte(i)
		buf[page.PageSize-1] = byte(i)
		pd.Store(i, buf)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	var readOps atomic.Uint64
	var writeOps atomic.Uint64

	// 32 Readers
	for range 32 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}

				readerID, _ := reclaimer.Enter()
				for i := range page.ID(numPages) {
					pBuf := pd.Load(i)
					if pBuf != nil {
						// Invariant: first byte must equal last byte (atomicity check)
						first := pBuf[0]
						last := pBuf[page.PageSize-1]
						if first != last {
							t.Errorf("atomic torn page observed: first=%d last=%d", first, last)
						}
					}
					readOps.Add(1)
				}
				reclaimer.Exit(readerID)
				runtime.Gosched()
			}
		})
	}

	// 1 Writer (Single-Writer / Multiple-Readers per SPEC)
	wg.Go(func() {
		val := byte(1)
		for {
			select {
			case <-stop:
				return
			default:
			}

			for i := range page.ID(numPages) {
				oldBuf, newBuf, err := cow.BeginCoW(i)
				if err == nil && newBuf != nil {
					newBuf[0] = val
					newBuf[page.PageSize-1] = val
					if cow.CommitCoW(i, oldBuf, newBuf) {
						writeOps.Add(1)
					}
				}
			}
			val++
			reclaimer.Reclaim()
		}
	})

	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()

	if readOps.Load() == 0 || writeOps.Load() == 0 {
		t.Fatalf("expected non-zero read (%d) and write (%d) ops", readOps.Load(), writeOps.Load())
	}
}

func TestCoW_MultipleWritersCAS(t *testing.T) {
	// Tests that when multiple writers race on a page, exactly one succeeds via CAS
	reclaimer := NewReclaimer(16)
	defer reclaimer.Close()

	pd := NewDirectory(10, reclaimer)
	cow := NewCoWManager(pd, reclaimer)

	initBuf := reclaimer.Allocate()
	initBuf[0] = 10
	pd.Store(1, initBuf)

	oldBuf1, newBuf1, _ := cow.BeginCoW(1)
	oldBuf2, newBuf2, _ := cow.BeginCoW(1)

	newBuf1[0] = 20
	newBuf2[0] = 30

	// First commit succeeds
	ok1 := cow.CommitCoW(1, oldBuf1, newBuf1)
	if !ok1 {
		t.Fatalf("expected first writer to succeed")
	}

	// Second commit must fail because oldBuf2 is no longer current
	ok2 := cow.CommitCoW(1, oldBuf2, newBuf2)
	if ok2 {
		t.Fatalf("expected second writer to fail due to CAS conflict")
	}

	finalBuf := pd.Load(1)
	if finalBuf[0] != 20 {
		t.Fatalf("expected final data 20 from successful writer, got %d", finalBuf[0])
	}
}
