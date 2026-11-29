package storage

import (
	"bytes"
	"crypto/rand"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func TestPageConstants(t *testing.T) {
	if page.PageSize != 8192 {
		t.Fatalf("expected page.PageSize to be 8192, got %d", page.PageSize)
	}
}

func TestFilePageIO_ReadWrite(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "test.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("failed to open file manager: %v", err)
	}
	defer fio.Close()

	tests := []struct {
		name    string
		pageID  page.ID
		data    []byte
		wantErr bool
	}{
		{
			name:    "Page 0 write and read",
			pageID:  0,
			data:    bytes.Repeat([]byte("P0_DATA_"), 1024), // page.PageSize bytes
			wantErr: false,
		},
		{
			name:    "Page 1 write and read",
			pageID:  1,
			data:    bytes.Repeat([]byte("P1_DATA_"), 1024), // page.PageSize bytes
			wantErr: false,
		},
		{
			name:    "Page 5 sparse write and read",
			pageID:  5,
			data:    bytes.Repeat([]byte("P5_DATA_"), 1024), // page.PageSize bytes
			wantErr: false,
		},
		{
			name:    "Invalid buffer size for write",
			pageID:  2,
			data:    make([]byte, 4096), // Wrong size
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := fio.WritePage(tc.pageID, tc.data)
			if (err != nil) != tc.wantErr {
				t.Fatalf("WritePage() error = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}

			readBuf := make([]byte, page.PageSize)
			err = fio.ReadPage(tc.pageID, readBuf)
			if err != nil {
				t.Fatalf("ReadPage() unexpected error = %v", err)
			}

			if !bytes.Equal(readBuf, tc.data) {
				t.Fatalf("ReadPage() mismatch: got %v..., want %v...", readBuf[:16], tc.data[:16])
			}
		})
	}
}

func TestFilePageIO_InvalidReadBuffer(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "test_invalid_buf.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("failed to open file manager: %v", err)
	}
	defer fio.Close()

	// Write valid Page 0
	buf := make([]byte, page.PageSize)
	if err := fio.WritePage(0, buf); err != nil {
		t.Fatalf("WritePage(0) failed: %v", err)
	}

	// Try reading into undersized buffer
	smallBuf := make([]byte, 100)
	if err := fio.ReadPage(0, smallBuf); !errors.Is(err, page.ErrInvalidPageSize) {
		t.Fatalf("expected page.ErrInvalidPageSize reading into small buffer, got %v", err)
	}
}

func TestFilePageIO_PageCountAndTruncate(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "test_count.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("failed to open file manager: %v", err)
	}
	defer fio.Close()

	count, err := fio.PageCount()
	if err != nil {
		t.Fatalf("PageCount() error: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected initial page count 0, got %d", count)
	}

	pageData := make([]byte, page.PageSize)
	if err := fio.WritePage(2, pageData); err != nil {
		t.Fatalf("WritePage(2) error: %v", err)
	}

	// Writing page ID 2 extends file to at least 3 pages (0, 1, 2)
	count, err = fio.PageCount()
	if err != nil {
		t.Fatalf("PageCount() error: %v", err)
	}
	if count != 3 {
		t.Fatalf("expected page count 3, got %d", count)
	}

	// Truncate to 1 page
	if err := fio.Truncate(1); err != nil {
		t.Fatalf("Truncate(1) error: %v", err)
	}
	count, err = fio.PageCount()
	if err != nil {
		t.Fatalf("PageCount() error after truncate: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected page count 1 after truncate, got %d", count)
	}

	// Reading truncated page should fail with ErrShortRead
	readBuf := make([]byte, page.PageSize)
	if err := fio.ReadPage(2, readBuf); !errors.Is(err, ErrShortRead) {
		t.Fatalf("expected ErrShortRead for truncated page, got %v", err)
	}
}

func TestFilePageIO_SafePageCount(t *testing.T) {
	count, err := SafePageCount(0)
	if err != nil || count != 0 {
		t.Fatalf("expected 0, nil; got %d, %v", count, err)
	}

	count, err = SafePageCount(-100)
	if err != nil || count != 0 {
		t.Fatalf("expected 0, nil for negative size; got %d, %v", count, err)
	}

	hugeSize := int64(math.MaxUint32+1) * int64(page.PageSize)
	_, err = SafePageCount(hugeSize)
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge, got %v", err)
	}
}

func TestFilePageIO_NewFileManager(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "test_new.db")

	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("os.OpenFile error: %v", err)
	}

	fm := NewFileManager(f)
	defer fm.Close()

	buf := make([]byte, page.PageSize)
	if err := fm.WritePage(0, buf); err != nil {
		t.Fatalf("WritePage failed: %v", err)
	}
}

func TestFilePageIO_ClosedOperations(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "test_closed.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("failed to open file manager: %v", err)
	}

	if err := fio.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	// Subsequent close should succeed with nil
	if err := fio.Close(); err != nil {
		t.Fatalf("second Close() error: %v", err)
	}

	buf := make([]byte, page.PageSize)
	if err := fio.ReadPage(0, buf); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("expected ErrFileClosed on ReadPage, got %v", err)
	}
	if err := fio.WritePage(0, buf); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("expected ErrFileClosed on WritePage, got %v", err)
	}
	if _, err := fio.PageCount(); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("expected ErrFileClosed on PageCount, got %v", err)
	}
	if err := fio.Truncate(0); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("expected ErrFileClosed on Truncate, got %v", err)
	}
	if err := fio.Sync(); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("expected ErrFileClosed on Sync, got %v", err)
	}
}

func TestFilePageIO_OpenInvalidPath(t *testing.T) {
	_, err := OpenFileManager("/nonexistent/directory/that/cannot/exist/test.db", os.O_RDWR)
	if err == nil {
		t.Fatalf("expected error opening invalid path, got nil")
	}
}

func TestFilePageIO_ConcurrentReadWrite(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "test_concurrent.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("failed to open file manager: %v", err)
	}
	defer fio.Close()

	const numGoroutines = 10
	const pagesPerGoroutine = 5

	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	for g := range numGoroutines {
		go func(gID int) {
			defer wg.Done()
			for p := range pagesPerGoroutine {
				pageID := page.ID(gID*pagesPerGoroutine + p)
				data := make([]byte, page.PageSize)
				data[0] = byte(gID)
				data[1] = byte(p)
				if _, err := rand.Read(data[2:]); err != nil {
					t.Errorf("rand.Read error: %v", err)
					return
				}

				if err := fio.WritePage(pageID, data); err != nil {
					t.Errorf("WritePage(%d) error: %v", pageID, err)
					return
				}

				readBuf := make([]byte, page.PageSize)
				if err := fio.ReadPage(pageID, readBuf); err != nil {
					t.Errorf("ReadPage(%d) error: %v", pageID, err)
					return
				}

				if !bytes.Equal(readBuf, data) {
					t.Errorf("Page %d data mismatch", pageID)
					return
				}
			}
		}(g)
	}

	wg.Wait()
}

func TestFilePageIO_SyncAndClose(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "test_sync.db")

	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("failed to open file manager: %v", err)
	}

	pageData := make([]byte, page.PageSize)
	copy(pageData, "PERSISTED_PAGE_DATA")
	if err := fio.WritePage(0, pageData); err != nil {
		t.Fatalf("WritePage failed: %v", err)
	}

	if err := fio.Sync(); err != nil {
		t.Fatalf("Sync() error: %v", err)
	}

	if err := fio.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	// Reopen and verify persistence
	fio2, err := OpenFileManager(filePath, os.O_RDWR)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer fio2.Close()

	readBuf := make([]byte, page.PageSize)
	if err := fio2.ReadPage(0, readBuf); err != nil {
		t.Fatalf("ReadPage after reopen failed: %v", err)
	}

	if !bytes.Equal(readBuf, pageData) {
		t.Fatalf("data mismatch after reopen")
	}
}

func TestFileManagerReadPages(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "batch_read.db")
	fio, err := OpenFileManager(filePath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager: %v", err)
	}
	defer func() { _ = fio.Close() }()

	const totalPages = 6
	for pid := range totalPages {
		buf := make([]byte, page.PageSize)
		buf[0] = byte(pid + 10)
		buf[page.PageSize-1] = byte(pid + 20)
		if err := fio.WritePage(page.ID(pid), buf); err != nil {
			t.Fatalf("WritePage(%d): %v", pid, err)
		}
	}

	// Full batch read inside file bounds.
	dst := make([]byte, 4*page.PageSize)
	got, err := fio.ReadPages(1, dst)
	if err != nil || got != 4 {
		t.Fatalf("ReadPages(1, 4) = (%d, %v), want (4, nil)", got, err)
	}
	for i := range 4 {
		off := i * page.PageSize
		if dst[off] != byte(1+i+10) || dst[off+page.PageSize-1] != byte(1+i+20) {
			t.Fatalf("page %d bytes mismatch", 1+i)
		}
	}

	// Read spanning past EOF returns available complete pages without error.
	got, err = fio.ReadPages(4, dst)
	if err != nil || got != 2 {
		t.Fatalf("ReadPages(4, 4) = (%d, %v), want (2, nil)", got, err)
	}

	// Starting past EOF fails with ErrShortRead.
	if got, err = fio.ReadPages(totalPages, dst); !errors.Is(err, ErrShortRead) || got != 0 {
		t.Fatalf("ReadPages(EOF) = (%d, %v), want (0, ErrShortRead)", got, err)
	}

	// Invalid buffer sizes are rejected.
	if _, err := fio.ReadPages(0, make([]byte, page.PageSize+1)); !errors.Is(err, page.ErrInvalidPageSize) {
		t.Fatalf("expected ErrInvalidPageSize, got %v", err)
	}

	_ = fio.Close()
	if _, err := fio.ReadPages(0, dst); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("expected ErrFileClosed, got %v", err)
	}
}
