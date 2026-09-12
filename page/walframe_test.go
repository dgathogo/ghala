package page

import (
	"encoding/binary"
	"errors"
	"testing"
)

func TestWALFrame_Constants(t *testing.T) {
	if WALFrameHeaderSize != 24 {
		t.Fatalf("expected WALFrameHeaderSize to be 24, got %d", WALFrameHeaderSize)
	}
	if FrameTypePageWrite != 1 {
		t.Fatalf("expected FrameTypePageWrite to be 1, got %d", FrameTypePageWrite)
	}
	if FrameTypeCommitMark != 3 {
		t.Fatalf("expected FrameTypeCommitMark to be 3, got %d", FrameTypeCommitMark)
	}
	if FrameTypeAbortMark != 4 {
		t.Fatalf("expected FrameTypeAbortMark to be 4, got %d", FrameTypeAbortMark)
	}
	if FrameTypeIndexChange != 5 {
		t.Fatalf("expected FrameTypeIndexChange to be 5, got %d", FrameTypeIndexChange)
	}
	if InvalidPageIDMarker != ID(0xFFFFFFFF) {
		t.Fatalf("expected InvalidPageIDMarker to be 0xFFFFFFFF, got %d", InvalidPageIDMarker)
	}
}

func TestWALFrame_HeaderRoundTrip(t *testing.T) {
	frame := NewWALFrame(100, 42, 7, FrameTypePageWrite, 0)
	if frame.LSN() != 100 {
		t.Errorf("LSN = %d, expected 100", frame.LSN())
	}
	if frame.TxID() != 42 {
		t.Errorf("TxID = %d, expected 42", frame.TxID())
	}
	if frame.PageID() != 7 {
		t.Errorf("PageID = %d, expected 7", frame.PageID())
	}
	if frame.FrameType() != FrameTypePageWrite {
		t.Errorf("FrameType = %d, expected %d", frame.FrameType(), FrameTypePageWrite)
	}
	if frame.PayloadLength() != 0 {
		t.Errorf("PayloadLength = %d, expected 0", frame.PayloadLength())
	}
	if frame.HeaderSize() != 24 {
		t.Errorf("HeaderSize = %d, expected 24", frame.HeaderSize())
	}
	if frame.TotalSize() != 24 {
		t.Errorf("TotalSize = %d, expected 24", frame.TotalSize())
	}
}

func TestWALFrame_TypePredicates(t *testing.T) {
	tests := []struct {
		name   string
		ftype  uint16
		page   bool
		commit bool
		abort  bool
		index  bool
	}{
		{name: "page write", ftype: FrameTypePageWrite, page: true, commit: false, abort: false, index: false},
		{name: "commit mark", ftype: FrameTypeCommitMark, page: false, commit: true, abort: false, index: false},
		{name: "abort mark", ftype: FrameTypeAbortMark, page: false, commit: false, abort: true, index: false},
		{name: "index change", ftype: FrameTypeIndexChange, page: false, commit: false, abort: false, index: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			frame := NewWALFrame(1, 1, InvalidPageIDMarker, tc.ftype, 0)
			if frame.IsPageWrite() != tc.page {
				t.Errorf("IsPageWrite = %v, expected %v", frame.IsPageWrite(), tc.page)
			}
			if frame.IsCommitMark() != tc.commit {
				t.Errorf("IsCommitMark = %v, expected %v", frame.IsCommitMark(), tc.commit)
			}
			if frame.IsAbortMark() != tc.abort {
				t.Errorf("IsAbortMark = %v, expected %v", frame.IsAbortMark(), tc.abort)
			}
			if frame.IsIndexChange() != tc.index {
				t.Errorf("IsIndexChange = %v, expected %v", frame.IsIndexChange(), tc.index)
			}
		})
	}
}

func TestWALFrame_EncodeDecodeRoundTrip(t *testing.T) {
	payload := []byte("zenithdb WAL page write payload")
	frame := NewWALFrame(1234, 99, 5, FrameTypePageWrite, len(payload))

	buf := make([]byte, frame.TotalSize())
	if err := frame.Encode(buf, payload); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	var decoded WALFrame
	if err := decoded.Decode(buf); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if decoded.LSN() != 1234 {
		t.Errorf("decoded LSN = %d, expected 1234", decoded.LSN())
	}
	if decoded.TxID() != 99 {
		t.Errorf("decoded TxID = %d, expected 99", decoded.TxID())
	}
	if decoded.PageID() != 5 {
		t.Errorf("decoded PageID = %d, expected 5", decoded.PageID())
	}
	if decoded.FrameType() != FrameTypePageWrite {
		t.Errorf("decoded FrameType = %d, expected %d", decoded.FrameType(), FrameTypePageWrite)
	}
	if decoded.PayloadLength() != uint16(len(payload)) {
		t.Errorf("decoded PayloadLength = %d, expected %d", decoded.PayloadLength(), len(payload))
	}
}

func TestWALFrame_LittleEndianLayout(t *testing.T) {
	payload := []byte("abcd")
	frame := NewWALFrame(0x11223344, 0x55667788, 0x99AABBCC, FrameTypePageWrite, len(payload))

	buf := make([]byte, frame.TotalSize())
	_ = frame.Encode(buf, payload)

	// Verify Little-Endian header fields
	if binary.LittleEndian.Uint32(buf[0:4]) != 0x11223344 {
		t.Error("LSN not Little-Endian")
	}
	if binary.LittleEndian.Uint32(buf[4:8]) != 0x55667788 {
		t.Error("TxID not Little-Endian")
	}
	if binary.LittleEndian.Uint32(buf[8:12]) != 0x99AABBCC {
		t.Error("PageID not Little-Endian")
	}
	if binary.LittleEndian.Uint16(buf[12:14]) != FrameTypePageWrite {
		t.Error("FrameType not Little-Endian")
	}
	if binary.LittleEndian.Uint16(buf[14:16]) != uint16(len(payload)) {
		t.Error("PayloadLength not Little-Endian")
	}
	// Payload follows header
	if string(buf[24:28]) != "abcd" {
		t.Error("payload not at offset 24")
	}
}

func TestWALFrame_ChecksumVerification(t *testing.T) {
	payload := []byte("checksum test payload")
	frame := NewWALFrame(1, 1, 1, FrameTypePageWrite, len(payload))

	buf := make([]byte, frame.TotalSize())
	_ = frame.Encode(buf, payload)

	// Valid frame decodes
	var decoded WALFrame
	if err := decoded.Decode(buf); err != nil {
		t.Fatalf("valid frame decode failed: %v", err)
	}

	// Corrupt a payload byte -> checksum mismatch
	corrupt := make([]byte, frame.TotalSize())
	copy(corrupt, buf)
	corrupt[24] ^= 0xFF
	var decoded2 WALFrame
	if err := decoded2.Decode(corrupt); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch on corrupted payload, got %v", err)
	}

	// Corrupt a header byte -> checksum mismatch
	corrupt2 := make([]byte, frame.TotalSize())
	copy(corrupt2, buf)
	corrupt2[0] ^= 0xFF
	var decoded3 WALFrame
	if err := decoded3.Decode(corrupt2); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch on corrupted header, got %v", err)
	}
}

func TestWALFrame_Errors(t *testing.T) {
	frame := NewWALFrame(1, 1, 1, FrameTypePageWrite, 0)

	// Short buffer encode
	shortBuf := make([]byte, WALFrameHeaderSize-1)
	if err := frame.Encode(shortBuf, nil); !errors.Is(err, ErrInvalidFrameSize) {
		t.Errorf("expected ErrInvalidFrameSize on short encode, got %v", err)
	}

	// Short buffer decode
	var decoded WALFrame
	if err := decoded.Decode(shortBuf); !errors.Is(err, ErrInvalidFrameSize) {
		t.Errorf("expected ErrInvalidFrameSize on short decode, got %v", err)
	}

	// Invalid frame type
	badType := make([]byte, WALFrameHeaderSize)
	binary.LittleEndian.PutUint16(badType[12:14], 99) // invalid type
	if err := decoded.Decode(badType); !errors.Is(err, ErrInvalidFrameType) {
		t.Errorf("expected ErrInvalidFrameType, got %v", err)
	}

	// Torn payload: header says 100 bytes, buffer only has 50 bytes (cap == len)
	tornBuf := make([]byte, WALFrameHeaderSize+50)
	binary.LittleEndian.PutUint16(tornBuf[12:14], FrameTypePageWrite)
	binary.LittleEndian.PutUint16(tornBuf[14:16], 100)
	if err := decoded.Decode(tornBuf); !errors.Is(err, ErrInvalidFrameSize) {
		t.Errorf("expected ErrInvalidFrameSize on torn payload, got %v", err)
	}

	// Payload exceeding max page size
	oversizedBuf := make([]byte, WALFrameHeaderSize+10)
	binary.LittleEndian.PutUint16(oversizedBuf[12:14], FrameTypePageWrite)
	binary.LittleEndian.PutUint16(oversizedBuf[14:16], PageSize+1)
	if err := decoded.Decode(oversizedBuf); !errors.Is(err, ErrInvalidFrameSize) {
		t.Errorf("expected ErrInvalidFrameSize on oversized payload, got %v", err)
	}
}

func TestWALFrame_CommitMarkUsesInvalidPageID(t *testing.T) {
	// Commit/Abort/Index markers use InvalidPageIDMarker (0xFFFFFFFF) as Page ID
	frame := NewWALFrame(200, 7, InvalidPageIDMarker, FrameTypeCommitMark, 0)
	if frame.PageID() != InvalidPageIDMarker {
		t.Errorf("commit mark PageID = %d, expected %d", frame.PageID(), InvalidPageIDMarker)
	}
	if !frame.IsCommitMark() {
		t.Error("expected IsCommitMark")
	}
}
