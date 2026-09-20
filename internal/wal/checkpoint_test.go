package wal

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// Tests in this file validate the checkpoint trigger rules:
//
// "1. Passive Checkpoint: Flushes dirty database pages from the buffer cache to the main
//     file when the WAL reaches 1,000 frames.
//  2. Explicit Checkpoint: Triggered manually via PRAGMA checkpoint."
//
// And the durability ordering guarantee: pages are flushed and fsynced BEFORE the
// checkpoint LSN is persisted, so a crash mid-checkpoint remains recoverable via the
// two-pass WAL replay (Pass 2 skips frames with LSN <= Page LSN / CheckpointLSN).

// mapDirtySource is a simple DirtyPageSource backed by a map.
type mapDirtySource struct {
	mu    sync.Mutex
	pages map[page.ID][]byte
}

func newMapDirtySource() *mapDirtySource {
	return &mapDirtySource{pages: make(map[page.ID][]byte)}
}

func (m *mapDirtySource) Mark(id page.ID, image []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(image))
	copy(cp, image)
	m.pages[id] = cp
}

func (m *mapDirtySource) DirtyPages() []page.ID {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]page.ID, 0, len(m.pages))
	for id := range m.pages {
		ids = append(ids, id)
	}
	return ids
}

func (m *mapDirtySource) PageImage(id page.ID, dst []byte) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	img, ok := m.pages[id]
	if !ok || len(dst) < page.PageSize {
		return false
	}
	copy(dst[:page.PageSize], img)
	return true
}

func (m *mapDirtySource) Clear(ids []page.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		delete(m.pages, id)
	}
}

func (m *mapDirtySource) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pages)
}

func newTestCheckpointer(t *testing.T) (*Checkpointer, *Writer, storage.IO, *mapDirtySource, *storage.Header0) {
	t.Helper()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cp.db")
	walPath := filepath.Join(dir, "cp.db.wal")

	fm, err := storage.OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	t.Cleanup(func() { _ = fm.Close() })

	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	header := storage.NewDefaultHeader0()
	buf0 := make([]byte, page.PageSize)
	if err := header.Encode(buf0); err != nil {
		t.Fatalf("encode header0 failed: %v", err)
	}
	if err := fm.WritePage(0, buf0); err != nil {
		t.Fatalf("write page 0 failed: %v", err)
	}

	dirty := newMapDirtySource()
	cp, err := NewCheckpointer(w, fm, dirty, &header)
	if err != nil {
		t.Fatalf("NewCheckpointer failed: %v", err)
	}

	return cp, w, fm, dirty, &header
}

func TestPassiveFlusher_NoCheckpointBelowThreshold(t *testing.T) {
	cp, w, _, _, _ := newTestCheckpointer(t)

	// Write 999 frames (below the 1,000 threshold)
	for range PassiveFlushThreshold - 1 {
		if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
			t.Fatalf("AppendFrame failed: %v", err)
		}
	}

	if cp.ShouldCheckpoint() {
		t.Errorf("ShouldCheckpoint must be false below threshold")
	}
	ran, err := cp.MaybeCheckpoint(false)
	if err != nil {
		t.Fatalf("MaybeCheckpoint failed: %v", err)
	}
	if ran {
		t.Errorf("checkpoint must not run below threshold")
	}
	if cp.CheckpointLSN() != 0 {
		t.Errorf("CheckpointLSN = %d, expected 0", cp.CheckpointLSN())
	}
}

func TestPassiveFlusher_TriggersAt1000Frames(t *testing.T) {
	cp, w, fm, dirty, header := newTestCheckpointer(t)

	// Register a dirty page with a recognizable image
	img := make([]byte, page.PageSize)
	img[42] = 0xAB
	dirty.Mark(page.ID(50), img)

	// Write exactly 1,000 frames
	for range PassiveFlushThreshold {
		if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
			t.Fatalf("AppendFrame failed: %v", err)
		}
	}

	if !cp.ShouldCheckpoint() {
		t.Fatalf("ShouldCheckpoint must be true at 1,000 frames")
	}

	ran, err := cp.MaybeCheckpoint(false)
	if err != nil {
		t.Fatalf("MaybeCheckpoint failed: %v", err)
	}
	if !ran {
		t.Fatalf("checkpoint must run at threshold")
	}

	// Dirty page must have been flushed to the main file with correct contents
	diskPage := make([]byte, page.PageSize)
	if err := fm.ReadPage(page.ID(50), diskPage); err != nil {
		t.Fatalf("ReadPage(50) failed: %v", err)
	}
	if diskPage[42] != 0xAB {
		t.Errorf("flushed page byte 42 = 0x%02x, expected 0xAB", diskPage[42])
	}

	// Dirty set must be cleared
	if dirty.len() != 0 {
		t.Errorf("dirty set size = %d, expected 0 after checkpoint", dirty.len())
	}

	// CheckpointLSN must equal current WAL LSN
	if cp.CheckpointLSN() != w.LSN() {
		t.Errorf("CheckpointLSN = %d, expected %d", cp.CheckpointLSN(), w.LSN())
	}

	// Header0 on disk must carry the new CheckpointLSN
	var decoded storage.Header0
	buf0 := make([]byte, page.PageSize)
	if err := fm.ReadPage(0, buf0); err != nil {
		t.Fatalf("ReadPage(0) failed: %v", err)
	}
	if err := decoded.Decode(buf0); err != nil {
		t.Fatalf("decode header0 failed: %v", err)
	}
	if decoded.CheckpointLSN != header.CheckpointLSN || decoded.CheckpointLSN != w.LSN() {
		t.Errorf("persisted CheckpointLSN = %d, expected %d", decoded.CheckpointLSN, w.LSN())
	}

	// Frame delta resets to 0 after checkpoint
	if cp.FrameDelta() != 0 {
		t.Errorf("FrameDelta after checkpoint = %d, expected 0", cp.FrameDelta())
	}
}

func TestPassiveFlusher_ExplicitCheckpointIgnoresThreshold(t *testing.T) {
	cp, w, fm, dirty, _ := newTestCheckpointer(t)

	img := make([]byte, page.PageSize)
	img[0] = 0x01
	dirty.Mark(page.ID(9), img)

	// Only 5 frames written — far below threshold
	for range 5 {
		if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
			t.Fatalf("AppendFrame failed: %v", err)
		}
	}

	// force=true (PRAGMA checkpoint semantics) flushes regardless of threshold
	ran, err := cp.MaybeCheckpoint(true)
	if err != nil {
		t.Fatalf("MaybeCheckpoint(force) failed: %v", err)
	}
	if !ran {
		t.Fatalf("forced checkpoint must run")
	}

	diskPage := make([]byte, page.PageSize)
	if err := fm.ReadPage(page.ID(9), diskPage); err != nil {
		t.Fatalf("ReadPage(9) failed: %v", err)
	}
	if diskPage[0] != 0x01 {
		t.Errorf("flushed page byte 0 = 0x%02x, expected 0x01", diskPage[0])
	}
	if cp.CheckpointLSN() != w.LSN() {
		t.Errorf("CheckpointLSN = %d, expected %d", cp.CheckpointLSN(), w.LSN())
	}
}

func TestPassiveFlusher_RepeatedCycles(t *testing.T) {
	cp, w, _, dirty, _ := newTestCheckpointer(t)

	// Two full checkpoint cycles in a row
	for cycle := range 2 {
		img := make([]byte, page.PageSize)
		img[0] = byte(cycle + 1)
		dirty.Mark(page.ID(100)+page.ID(cycle), img)

		for range PassiveFlushThreshold {
			if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
				t.Fatalf("AppendFrame failed: %v", err)
			}
		}

		ran, err := cp.MaybeCheckpoint(false)
		if err != nil || !ran {
			t.Fatalf("cycle %d: checkpoint ran=%v err=%v", cycle, ran, err)
		}
		if cp.CheckpointLSN() != w.LSN() {
			t.Errorf("cycle %d: CheckpointLSN = %d, expected %d", cycle, cp.CheckpointLSN(), w.LSN())
		}
	}
}

func TestPassiveFlusher_ClosedRejectsOperations(t *testing.T) {
	cp, _, _, _, _ := newTestCheckpointer(t)
	cp.Close()

	if _, err := cp.MaybeCheckpoint(true); !errors.Is(err, ErrCheckpointerClosed) {
		t.Errorf("expected ErrCheckpointerClosed, got %v", err)
	}
}

func TestPassiveFlusher_NilDependenciesRejected(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "nil.wal")
	w, err := OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	defer w.Close()

	fm, err := storage.OpenFileManager(filepath.Join(dir, "nil.db"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	header := storage.NewDefaultHeader0()
	dirty := newMapDirtySource()

	if _, err := NewCheckpointer(nil, fm, dirty, &header); err == nil {
		t.Errorf("expected error for nil WAL writer")
	}
	if _, err := NewCheckpointer(w, nil, dirty, &header); err == nil {
		t.Errorf("expected error for nil io")
	}
	if _, err := NewCheckpointer(w, fm, nil, &header); err == nil {
		t.Errorf("expected error for nil dirty source")
	}
	if _, err := NewCheckpointer(w, fm, dirty, nil); err == nil {
		t.Errorf("expected error for nil header")
	}
}

func TestPassiveFlusher_ConcurrentMaybeCheckpoint(t *testing.T) {
	cp, w, _, dirty, _ := newTestCheckpointer(t)

	// Pre-fill dirty pages and reach the threshold so checkpoints actually run
	img := make([]byte, page.PageSize)
	dirty.Mark(page.ID(7), img)
	for range PassiveFlushThreshold {
		if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
			t.Fatalf("AppendFrame failed: %v", err)
		}
	}

	var wg sync.WaitGroup
	goroutines := 8
	for range goroutines {
		wg.Go(func() {
			// Concurrent callers must either run the checkpoint safely or observe it done
			if _, err := cp.MaybeCheckpoint(false); err != nil {
				t.Errorf("concurrent MaybeCheckpoint failed: %v", err)
			}
		})
	}
	wg.Wait()

	if cp.CheckpointLSN() != w.LSN() {
		t.Errorf("CheckpointLSN = %d, expected %d", cp.CheckpointLSN(), w.LSN())
	}
	if dirty.len() != 0 {
		t.Errorf("dirty set must be empty after concurrent checkpoints, got %d", dirty.len())
	}
}

type mockRetentionSource struct {
	active bool
}

func (m *mockRetentionSource) RequiresWALRetention() bool {
	return m.active
}

func TestCheckpointer_WALRetentionWithActiveReaders(t *testing.T) {
	cp, w, _, dirty, _ := newTestCheckpointer(t)

	img := make([]byte, page.PageSize)
	dirty.Mark(page.ID(7), img)

	retention := &mockRetentionSource{active: true}
	cp.SetRetentionSource(retention)

	// Append 1,000 frames to cross passive threshold
	for range PassiveFlushThreshold {
		if _, err := w.AppendFrame(NewFrame(0, 1, 1, FrameTypePageWrite, 0), nil); err != nil {
			t.Fatalf("AppendFrame failed: %v", err)
		}
	}

	// MaybeCheckpoint must defer flush because active readers require WAL retention
	ran, err := cp.MaybeCheckpoint(false)
	if err != nil {
		t.Fatalf("MaybeCheckpoint failed: %v", err)
	}
	if ran {
		t.Fatalf("expected checkpoint to be deferred while active readers require retention")
	}

	// Active readers complete
	retention.active = false

	// Now MaybeCheckpoint should execute
	ran, err = cp.MaybeCheckpoint(false)
	if err != nil {
		t.Fatalf("MaybeCheckpoint failed: %v", err)
	}
	if !ran {
		t.Fatalf("expected checkpoint to run after active readers completed")
	}
}
