package storage

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/epoch"
	"github.com/dgathogo/zenithdb/internal/page"
)

func TestFreelistConstants(t *testing.T) {
	if page.PageTypeFreelist != 4 {
		t.Fatalf("expected page.PageTypeFreelist to be 4, got %d", page.PageTypeFreelist)
	}
	if FreelistHeaderSize != 24 {
		t.Fatalf("expected FreelistHeaderSize to be 24, got %d", FreelistHeaderSize)
	}
	expectedMax := (page.PageSize - FreelistHeaderSize) / 4
	if MaxFreelistEntries != expectedMax {
		t.Fatalf("expected MaxFreelistEntries to be %d, got %d", expectedMax, MaxFreelistEntries)
	}
}

func TestFreelistPage_PushPopRoundTrip(t *testing.T) {
	var fp FreelistPage
	fp.Init(0) // NextPageID = 0

	if !fp.IsEmpty() {
		t.Fatal("expected new freelist page to be empty")
	}
	if fp.IsFull() {
		t.Fatal("expected new freelist page not to be full")
	}

	// Push 10 page IDs
	for i := 1; i <= 10; i++ {
		if !fp.Push(page.ID(i * 10)) {
			t.Fatalf("failed to push page ID %d", i*10)
		}
	}
	if fp.Count() != 10 {
		t.Fatalf("expected count 10, got %d", fp.Count())
	}

	// Serialize
	buf := make([]byte, page.PageSize)
	if err := fp.Encode(buf); err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	// Deserialize
	var decoded FreelistPage
	if err := decoded.Decode(buf); err != nil {
		t.Fatalf("decode failed: %v", err)
	}

	if decoded.Count() != 10 {
		t.Fatalf("decoded count mismatch: expected 10, got %d", decoded.Count())
	}

	// Pop and verify LIFO order
	for i := 10; i >= 1; i-- {
		id, ok := decoded.Pop()
		if !ok {
			t.Fatalf("failed to pop page ID at iteration %d", i)
		}
		if id != page.ID(i*10) {
			t.Errorf("pop mismatch: expected %d, got %d", i*10, id)
		}
	}

	if !decoded.IsEmpty() {
		t.Fatal("expected decoded page to be empty after popping all entries")
	}
	if _, ok := decoded.Pop(); ok {
		t.Fatal("expected Pop() on empty page to return false")
	}
}

func TestFreelistPage_CapacityLimit(t *testing.T) {
	var fp FreelistPage
	fp.Init(0)

	for i := range MaxFreelistEntries {
		if !fp.Push(page.ID(i + 1)) {
			t.Fatalf("failed to push entry %d", i)
		}
	}

	if !fp.IsFull() {
		t.Fatal("expected freelist page to be full")
	}

	// Next push must fail
	if fp.Push(page.ID(99999)) {
		t.Fatal("expected Push on full page to return false")
	}
}

func TestFreelistPage_ValidationErrors(t *testing.T) {
	var fp FreelistPage
	fp.Init(0)

	t.Run("short buffer encode", func(t *testing.T) {
		shortBuf := make([]byte, page.PageSize-1)
		err := fp.Encode(shortBuf)
		if !errors.Is(err, page.ErrInvalidPageSize) {
			t.Errorf("expected page.ErrInvalidPageSize, got %v", err)
		}
	})

	t.Run("short buffer decode", func(t *testing.T) {
		shortBuf := make([]byte, page.PageSize-1)
		err := fp.Decode(shortBuf)
		if !errors.Is(err, page.ErrInvalidPageSize) {
			t.Errorf("expected page.ErrInvalidPageSize, got %v", err)
		}
	})

	t.Run("wrong page type decode", func(t *testing.T) {
		buf := make([]byte, page.PageSize)
		// Leave PageType as 0 or 1
		err := fp.Decode(buf)
		if !errors.Is(err, page.ErrInvalidPageType) {
			t.Errorf("expected page.ErrInvalidPageType, got %v", err)
		}
	})
}

func TestAllocator_AllocateAndFree(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "alloc_test.db")

	fm, err := OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	alloc, err := NewAllocator(fm)
	if err != nil {
		t.Fatalf("NewAllocator failed: %v", err)
	}

	// 1. Initial allocation with empty freelist
	// Pages below FirstUserPageID are reserved system pages, so first allocated page is FirstUserPageID
	p1, err := alloc.Allocate()
	if err != nil {
		t.Fatalf("Allocate 1 failed: %v", err)
	}
	if p1 != FirstUserPageID {
		t.Errorf("expected first page ID %d, got %d", FirstUserPageID, p1)
	}

	p2, err := alloc.Allocate()
	if err != nil {
		t.Fatalf("Allocate 2 failed: %v", err)
	}
	if p2 != FirstUserPageID+1 {
		t.Errorf("expected second page ID %d, got %d", FirstUserPageID+1, p2)
	}

	p3, err := alloc.Allocate()
	if err != nil {
		t.Fatalf("Allocate 3 failed: %v", err)
	}
	if p3 != FirstUserPageID+2 {
		t.Errorf("expected third page ID %d, got %d", FirstUserPageID+2, p3)
	}

	// Verify total page count
	if alloc.TotalPageCount() != FirstUserPageID+3 { // reserved system pages + 3 user pages
		t.Errorf("expected total page count %d, got %d", FirstUserPageID+3, alloc.TotalPageCount())
	}

	// 2. Free page 2 (p2)
	if err := alloc.Free(p2); err != nil {
		t.Fatalf("Free(p2) failed: %v", err)
	}

	// 3. Allocate again: must recycle page p2 instead of growing file
	recycled, err := alloc.Allocate()
	if err != nil {
		t.Fatalf("Allocate recycled failed: %v", err)
	}
	if recycled != p2 {
		t.Errorf("expected recycled page %d, got %d", p2, recycled)
	}
	if alloc.TotalPageCount() != FirstUserPageID+3 {
		t.Errorf("total page count should remain %d, got %d", FirstUserPageID+3, alloc.TotalPageCount())
	}

	// 4. Freeing any reserved system page (below FirstUserPageID) must be rejected
	for id := range FirstUserPageID {
		if err := alloc.Free(id); !errors.Is(err, ErrCannotFreeSystemPage) {
			t.Errorf("expected ErrCannotFreeSystemPage for reserved page %d, got %v", id, err)
		}
	}
}

func TestAllocator_ChainedFreelistPages(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "chained_freelist.db")

	fm, err := OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	alloc, err := NewAllocator(fm)
	if err != nil {
		t.Fatalf("NewAllocator failed: %v", err)
	}

	// Allocate enough pages to fill more than 1 freelist page
	const numPages = 2500
	pages := make([]page.ID, numPages)
	for i := range numPages {
		p, err := alloc.Allocate()
		if err != nil {
			t.Fatalf("Allocate(%d) failed: %v", i, err)
		}
		pages[i] = p
	}

	// Free all pages
	for i := range numPages {
		if err := alloc.Free(pages[i]); err != nil {
			t.Fatalf("Free(%d) failed: %v", pages[i], err)
		}
	}

	// Allocate all pages back; all should be recycled without expanding TotalPageCount
	initialTotal := alloc.TotalPageCount()
	for i := range numPages {
		_, err := alloc.Allocate()
		if err != nil {
			t.Fatalf("Re-allocate(%d) failed: %v", i, err)
		}
	}

	if alloc.TotalPageCount() != initialTotal {
		t.Errorf("total page count expanded from %d to %d during recycling", initialTotal, alloc.TotalPageCount())
	}
}

func TestAllocator_ConcurrentAllocFree(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "concurrent_alloc.db")

	fm, err := OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	alloc, err := NewAllocator(fm)
	if err != nil {
		t.Fatalf("NewAllocator failed: %v", err)
	}

	const goroutines = 8
	const opsPerGoroutine = 50

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for range goroutines {
		go func() {
			defer wg.Done()
			for range opsPerGoroutine {
				p, err := alloc.Allocate()
				if err != nil {
					t.Errorf("concurrent Allocate failed: %v", err)
					return
				}
				if err := alloc.Free(p); err != nil {
					t.Errorf("concurrent Free failed: %v", err)
					return
				}
			}
		}()
	}

	wg.Wait()
}

func TestAllocator_EpochDeferredRecycling(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "epoch_freelist.db")

	fm, err := OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	alloc, err := NewAllocator(fm)
	if err != nil {
		t.Fatalf("NewAllocator failed: %v", err)
	}

	reclaimer := epoch.NewReclaimer(16)
	defer reclaimer.Close()
	alloc.SetReclaimer(reclaimer)

	// Allocate page 7
	p1, err := alloc.Allocate()
	if err != nil {
		t.Fatalf("Allocate p1 failed: %v", err)
	}

	// Reader enters epoch
	readerID, _ := reclaimer.Enter()

	// Defer free of page p1 at current epoch
	if err := alloc.FreeDeferred(p1); err != nil {
		t.Fatalf("FreeDeferred failed: %v", err)
	}

	// ReconcileDeferred should not promote p1 because reader is active at or before retirement epoch
	n, err := alloc.ReconcileDeferred()
	if err != nil {
		t.Fatalf("ReconcileDeferred failed: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 reconciled pages while reader active, got %d", n)
	}

	// Allocating now should expand total pages rather than reusing p1
	p2, err := alloc.Allocate()
	if err != nil {
		t.Fatalf("Allocate p2 failed: %v", err)
	}
	if p2 == p1 {
		t.Fatalf("page %d was recycled prematurely while reader was active!", p1)
	}

	// Reader exits, advance epoch
	reclaimer.Exit(readerID)
	reclaimer.Advance()

	// ReconcileDeferred now promotes p1 to freelist
	n, err = alloc.ReconcileDeferred()
	if err != nil {
		t.Fatalf("ReconcileDeferred failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 reconciled page, got %d", n)
	}

	// Allocating now should recycle p1
	recycled, err := alloc.Allocate()
	if err != nil {
		t.Fatalf("Allocate recycled failed: %v", err)
	}
	if recycled != p1 {
		t.Fatalf("expected recycled page %d, got %d", p1, recycled)
	}
}
