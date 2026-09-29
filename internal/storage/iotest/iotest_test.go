package iotest

import (
	"bytes"
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Contract tests for the fault-injecting IO mock:
// - Reads of never-written pages fail like reads past EOF.
// - Successful writes are stored and readable back.
// - Injected write failures (by 1-based call number or fail-all) store nothing
//   and return the configured error.
// - Sync failures are consumed once per armed failure.
// - Truncate drops pages at or beyond the boundary; Close poisons the store.

func TestFaultIO_StoreAndReadBack(t *testing.T) {
	fio := NewFaultIO()
	buf := make([]byte, 16)

	if _, err := fio.PageCount(); err != nil || buf == nil {
		t.Fatalf("PageCount on empty store failed: %v", err)
	}
	if err := fio.ReadPage(1, buf); !errors.Is(err, storage.ErrShortRead) {
		t.Fatalf("read of missing page: expected ErrShortRead, got %v", err)
	}

	payload := bytes.Repeat([]byte{0xAB}, 16)
	if err := fio.WritePage(1, payload); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if err := fio.ReadPage(1, buf); err != nil {
		t.Fatalf("read back failed: %v", err)
	}
	if !bytes.Equal(buf, payload) {
		t.Fatalf("read back mismatch: %X", buf)
	}
	n, err := fio.PageCount()
	if err != nil || n != 1 {
		t.Fatalf("PageCount = %d, want 1 (err %v)", n, err)
	}
}

func TestFaultIO_InjectedWriteFailures(t *testing.T) {
	fio := NewFaultIO()
	fio.WritePageFailOn = []int{2}
	buf := make([]byte, 8)

	if err := fio.WritePage(1, buf); err != nil {
		t.Fatalf("call 1 should succeed: %v", err)
	}
	if err := fio.WritePage(2, buf); !errors.Is(err, ErrInjected) {
		t.Fatalf("call 2 should fail with ErrInjected, got %v", err)
	}
	if err := fio.WritePage(3, buf); err != nil {
		t.Fatalf("call 3 should succeed after consumed failure: %v", err)
	}
	if got := fio.WritePageCalls(); got != 3 {
		t.Fatalf("WritePageCalls = %d, want 3", got)
	}
	wp := fio.WrittenPages()
	if wp[1] != 1 || wp[3] != 1 || wp[2] != 0 {
		t.Fatalf("written pages mismatch: %v", wp)
	}
	if err := fio.ReadPage(2, buf); !errors.Is(err, storage.ErrShortRead) {
		t.Fatalf("failed write must store nothing, got %v", err)
	}
}

func TestFaultIO_FailAllWritesAndSync(t *testing.T) {
	fio := NewFaultIO()
	fio.FailAllWrites = true
	customErr := errors.New("disk on fire")
	fio.SyncFailures = 1
	fio.SyncErr = customErr

	if err := fio.WritePage(1, make([]byte, 8)); !errors.Is(err, ErrInjected) {
		t.Fatalf("fail-all write: expected ErrInjected, got %v", err)
	}
	if err := fio.Sync(); !errors.Is(err, customErr) {
		t.Fatalf("first sync: expected custom error, got %v", err)
	}
	if err := fio.Sync(); err != nil {
		t.Fatalf("second sync should succeed: %v", err)
	}
	if got := fio.SyncCalls(); got != 2 {
		t.Fatalf("SyncCalls = %d, want 2", got)
	}
}

func TestFaultIO_TruncateAndClose(t *testing.T) {
	fio := NewFaultIO()
	for id := page.ID(1); id <= 3; id++ {
		if err := fio.WritePage(id, make([]byte, 8)); err != nil {
			t.Fatalf("write page %d failed: %v", id, err)
		}
	}
	if err := fio.Truncate(2); err != nil {
		t.Fatalf("truncate failed: %v", err)
	}
	n, _ := fio.PageCount()
	if n != 1 {
		t.Fatalf("PageCount after truncate = %d, want 1", n)
	}
	if err := fio.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	if err := fio.WritePage(9, make([]byte, 8)); !errors.Is(err, storage.ErrFileClosed) {
		t.Fatalf("write after close: expected ErrFileClosed, got %v", err)
	}
	if _, err := fio.PageCount(); !errors.Is(err, storage.ErrFileClosed) {
		t.Fatalf("PageCount after close: expected ErrFileClosed, got %v", err)
	}
}
