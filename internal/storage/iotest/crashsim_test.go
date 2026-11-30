package iotest

import (
	"bytes"
	"errors"
	"sync"
	"syscall"
	"testing"

	"github.com/dgathogo/zenithdb/internal/storage"
)

func TestFaultIO_ReadFailuresMaxPagesTornWriteAndBitFlip(t *testing.T) {
	t.Run("read_failures", func(t *testing.T) {
		fio := NewFaultIO()
		buf := make([]byte, 8)
		_ = fio.WritePage(1, bytes.Repeat([]byte{0x11}, 8))
		fio.ReadPageFailOn = []int{2}
		fio.ReadPageErr = syscall.EIO

		if err := fio.ReadPage(1, buf); err != nil {
			t.Fatalf("read 1: %v", err)
		}
		if err := fio.ReadPage(1, buf); !errors.Is(err, syscall.EIO) {
			t.Fatalf("read 2 err = %v, want EIO", err)
		}
		if err := fio.ReadPage(1, buf); err != nil {
			t.Fatalf("read 3: %v", err)
		}

		fio.FailAllReads = true
		if err := fio.ReadPage(1, buf); !errors.Is(err, syscall.EIO) {
			t.Fatalf("fail all reads err = %v, want EIO", err)
		}
		if got := fio.ReadPageCalls(); got != 4 {
			t.Fatalf("ReadPageCalls = %d, want 4", got)
		}
	})

	t.Run("max_pages_enospc", func(t *testing.T) {
		fio := NewFaultIO()
		fio.MaxPages = 3
		buf := make([]byte, 16)
		if err := fio.WritePage(2, buf); err != nil {
			t.Fatalf("WritePage(2): %v", err)
		}
		if err := fio.WritePage(3, buf); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("WritePage(3) err = %v, want ENOSPC", err)
		}
	})

	t.Run("torn_write_and_corrupt_bit_and_clone", func(t *testing.T) {
		fio := NewFaultIO()
		orig := bytes.Repeat([]byte{0xAA}, 64)
		if err := fio.WritePage(1, orig); err != nil {
			t.Fatalf("WritePage orig: %v", err)
		}

		fio.TornWriteOn = []int{2}
		fio.TornWriteBytes = 16
		replacement := bytes.Repeat([]byte{0x55}, 64)
		if err := fio.WritePage(1, replacement); !errors.Is(err, storage.ErrShortWrite) {
			t.Fatalf("torn WritePage err = %v, want ErrShortWrite", err)
		}

		got := make([]byte, 64)
		if err := fio.ReadPage(1, got); err != nil {
			t.Fatalf("ReadPage: %v", err)
		}
		if !bytes.Equal(got[:16], replacement[:16]) || !bytes.Equal(got[16:], orig[16:]) {
			t.Fatalf("torn page bytes unexpected: %x", got)
		}

		cloned := fio.Clone()
		if err := fio.CorruptBit(1, 20, 3); err != nil {
			t.Fatalf("CorruptBit: %v", err)
		}
		afterCorrupt := make([]byte, 64)
		_ = fio.ReadPage(1, afterCorrupt)
		if afterCorrupt[20] != (got[20] ^ (1 << 3)) {
			t.Fatal("bit flip mismatch")
		}
		cloneGot := make([]byte, 64)
		_ = cloned.ReadPage(1, cloneGot)
		if !bytes.Equal(cloneGot, got) {
			t.Fatal("clone mutated alongside source FaultIO")
		}
	})
}

func TestCrashSimIO_DurablePendingPowerLossAndRace(t *testing.T) {
	sim := NewCrashSimIO()
	d1 := bytes.Repeat([]byte{0x01}, 8192)
	p1Old := bytes.Repeat([]byte{0x02}, 8192)
	p1New := bytes.Repeat([]byte{0x03}, 8192)
	p2Pending := bytes.Repeat([]byte{0x04}, 8192)

	if err := sim.WritePage(1, p1Old); err != nil {
		t.Fatalf("WritePage 1 old: %v", err)
	}
	if err := sim.WritePage(2, d1); err != nil {
		t.Fatalf("WritePage 2: %v", err)
	}
	if err := sim.Sync(); err != nil {
		t.Fatalf("Sync 1: %v", err)
	}

	// Stage unsynced writes and simulate deterministic power loss.
	if err := sim.WritePage(1, p1New); err != nil {
		t.Fatalf("WritePage 1 new: %v", err)
	}
	if err := sim.WritePage(3, p2Pending); err != nil {
		t.Fatalf("WritePage 3: %v", err)
	}

	crashed := sim.SimulatePowerLoss(42, 1.0, 0.0) // drop all pending
	buf := make([]byte, 8192)
	if err := crashed.ReadPage(1, buf); err != nil || !bytes.Equal(buf, p1Old) {
		t.Fatalf("page 1 durable rollback mismatch (err=%v)", err)
	}
	if err := crashed.ReadPage(3, buf); !errors.Is(err, storage.ErrShortRead) {
		t.Fatalf("dropped pending page 3 err = %v, want ErrShortRead", err)
	}

	torn := sim.SimulatePowerLoss(42, 0.0, 1.0) // tear all pending
	if err := torn.ReadPage(1, buf); err != nil {
		t.Fatalf("read torn page 1: %v", err)
	}
	if !bytes.Equal(buf[:4096], p1New[:4096]) || !bytes.Equal(buf[4096:], p1Old[4096:]) {
		t.Fatal("torn pending page 1 did not mix new prefix with durable suffix")
	}

	// Concurrent reads/writes under -race.
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 20 {
			_ = sim.WritePage(10, bytes.Repeat([]byte{byte(i)}, 128))
		}
	})
	wg.Go(func() {
		b := make([]byte, 128)
		for range 20 {
			_ = sim.ReadPage(10, b)
		}
	})
	wg.Wait()
}
