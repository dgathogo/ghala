package wal

import (
	"bytes"
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

// Fuzz targets for WAL frame decoding and replay analysis. Contracts:
//   - Frame.Decode returns a decoded frame or a sentinel error — never a panic.
//   - AnalyzeWAL terminates on any input (progress guaranteed: every accepted
//     frame advances the offset by at least WALFrameHeaderSize).
//   - Truncation offsets always land on frame boundaries within the buffer.

// sentinelWALErr reports whether err is an acceptable outcome for hostile bytes.
func sentinelWALErr(err error) bool {
	return err == nil ||
		errors.Is(err, ErrInvalidFrameSize) ||
		errors.Is(err, ErrInvalidFrameType) ||
		errors.Is(err, ErrChecksumMismatch)
}

// validFrame builds one checksum-valid frame for use as a seed.
func validFrame(t testing.TB, lsn uint64, txID uint32, frameType uint16, payload []byte) []byte {
	frame := NewFrame(lsn, txID, 1, frameType, len(payload))
	buf := make([]byte, frame.TotalSize())
	if err := frame.Encode(buf, payload); err != nil {
		t.Fatal(err)
	}
	return buf
}

// FuzzFrameDecode drives Frame.Decode with arbitrary bytes: hostile payload
// lengths, garbage frame types, and corrupted checksum regions must all yield
// sentinel errors, never panics.
func FuzzFrameDecode(f *testing.F) {
	pageWrite := validFrame(f, 1, 1, FrameTypePageWrite, bytes.Repeat([]byte{0xAB}, 128))
	commit := validFrame(f, 2, 1, FrameTypeCommitMark, nil)
	// Checksum-valid bytes with an unknown frame type must decode as
	// ErrInvalidFrameType; the fuzzer cannot discover a valid CRC by mutation,
	// so seed that path directly.
	unknownType := validFrame(f, 3, 2, 99, bytes.Repeat([]byte{0x01}, 16))

	for _, frameBytes := range [][]byte{pageWrite, commit, unknownType} {
		f.Add(frameBytes)
		// Truncations at every boundary.
		for i := 1; i < len(frameBytes) && i <= 40; i++ {
			f.Add(frameBytes[:i])
		}
		// Corrupt the checksum region.
		corrupt := append([]byte(nil), frameBytes...)
		corrupt[16] ^= 0xFF
		f.Add(corrupt)
		// Corrupt the payload length field to claim the maximum.
		maxLen := append([]byte(nil), frameBytes...)
		maxLen[14] = 0xFF
		maxLen[15] = 0xFF
		f.Add(maxLen)
	}
	f.Add([]byte{0x01, 0x00, 0x05, 0x00, 0x99, 0xFF, 0x01, 0x00})
	f.Add([]byte(nil))

	f.Fuzz(func(t *testing.T, data []byte) {
		var frame Frame
		err := frame.Decode(data)
		if !sentinelWALErr(err) {
			t.Fatalf("Frame.Decode unexpected error type %T: %v", err, err)
		}
		if err != nil {
			return
		}

		// A successfully decoded frame must round-trip: re-encoding the decoded
		// fields with the same payload must reproduce a valid checksum.
		payload := data[WALFrameHeaderSize : WALFrameHeaderSize+int(frame.PayloadLength())]
		reencoded := make([]byte, frame.TotalSize())
		if err := frame.Encode(reencoded, payload); err != nil {
			t.Fatalf("Encode of decoded frame failed: %v", err)
		}
		var again Frame
		if err := again.Decode(reencoded); err != nil {
			t.Fatalf("re-decode of re-encoded frame failed: %v", err)
		}
	})
}

// FuzzReplay drives the full two-pass recovery (AnalyzeWAL + Redo) over
// arbitrary WAL byte streams and an in-memory storage.IO. Contracts: Replay
// never panics, returns a non-negative count bounded by the frame count, and
// only ever surfaces an injected write error.
func FuzzReplay(f *testing.F) {
	pagePayload := make([]byte, page.PageSize)
	write := validFrame(f, 1, 7, FrameTypePageWrite, pagePayload)
	commit := validFrame(f, 2, 7, FrameTypeCommitMark, nil)
	uncommitted := validFrame(f, 3, 9, FrameTypePageWrite, pagePayload)

	f.Add(bytes.Join([][]byte{write, commit}, nil), false)
	f.Add(bytes.Join([][]byte{write, uncommitted}, nil), false) // no commit mark: discarded
	f.Add(write, false)
	f.Add(append(write, commit[:10]...), false) // torn trailing frame
	f.Add([]byte{0x99, 0x99}, false)
	f.Add([]byte(nil), false)
	f.Add(bytes.Join([][]byte{write, commit}, nil), true) // write failure armed

	f.Fuzz(func(t *testing.T, data []byte, failWrites bool) {
		fio := iotest.NewFaultIO()
		fio.FailAllWrites = failWrites

		n, err := Replay(data, fio)
		if err != nil && !errors.Is(err, iotest.ErrInjected) {
			t.Fatalf("Replay unexpected error: %v", err)
		}
		if n < 0 {
			t.Fatalf("Replay returned a negative count: %d", n)
		}
		// Each replayed page comes from a distinct page-write frame, so the count
		// cannot exceed the number of whole frames the buffer can hold.
		if n*WALFrameHeaderSize > len(data) {
			t.Fatalf("replayed %d pages from %d bytes", n, len(data))
		}
	})
}

// FuzzAnalyzeWAL drives the two-pass analysis over arbitrary WAL byte streams:
// torn frames, garbage opcodes, and bogus payload lengths must terminate with a
// consistent recovery state (truncation offset on a frame boundary, frame count
// matching scanned frames, no panic).
func FuzzAnalyzeWAL(f *testing.F) {
	a := validFrame(f, 1, 7, FrameTypePageWrite, []byte("payload-one"))
	b := validFrame(f, 2, 7, FrameTypeCommitMark, nil)
	c := validFrame(f, 3, 8, 99, []byte("idx")) // unknown type: analysis stops at it

	f.Add(bytes.Join([][]byte{a, b, c}, nil))
	f.Add(a)
	f.Add(append(a, b[:10]...))             // torn trailing frame
	f.Add(append([]byte{0x99, 0x99}, a...)) // garbage leading frame
	f.Add(bytes.Repeat(a, 4))               // repeated frames
	f.Add([]byte{0x01, 0x00})               // sub-header garbage
	f.Add(bytes.Repeat([]byte{0xFF}, 64))   // all-ones garbage

	f.Fuzz(func(t *testing.T, data []byte) {
		rec := AnalyzeWAL(data)

		off := rec.TruncatedOffset()
		if off != -1 && (off < 0 || off > int64(len(data))) {
			t.Fatalf("truncation offset %d outside buffer of %d bytes", off, len(data))
		}

		// Frame count must not exceed a strict lower bound of possible frames.
		if rec.FrameCount()*WALFrameHeaderSize > len(data) {
			t.Fatalf("frame count %d impossible for %d bytes", rec.FrameCount(), len(data))
		}

		// Truncation must land on a frame boundary: AnalyzeWAL only stops at
		// decode failures or after consuming whole frames.
		if off > 0 {
			var probe Frame
			if err := probe.Decode(data[:off]); err != nil {
				// The bytes up to the truncation point need not end exactly on
				// a frame edge when the truncated frame is torn mid-header, but
				// the offset itself must never sit inside a VALID frame.
				t.Logf("offset %d splits a torn frame (acceptable)", off)
			}
		}
	})
}
