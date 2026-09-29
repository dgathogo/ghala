package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

func TestHeader0Constants(t *testing.T) {
	if Header0Size != 64 {
		t.Fatalf("expected Header0Size to be 64, got %d", Header0Size)
	}

	expectedMagic := "ZENITHDB_SQL_GO_"
	if MagicString != expectedMagic {
		t.Fatalf("expected MagicString to be %q, got %q", expectedMagic, MagicString)
	}
	if len(MagicString) != 16 {
		t.Fatalf("expected MagicString length to be 16, got %d", len(MagicString))
	}

	if FileVersion != 2 {
		t.Fatalf("expected FileVersion to be 2, got %d", FileVersion)
	}

	if CatalogRootPageID != 2 {
		t.Fatalf("expected CatalogRootPageID to be 2, got %d", CatalogRootPageID)
	}
}

func TestHeader0_NewDefault(t *testing.T) {
	h := NewDefaultHeader0()

	if string(h.Magic[:]) != MagicString {
		t.Errorf("expected magic %q, got %q", MagicString, string(h.Magic[:]))
	}
	if h.Version != FileVersion {
		t.Errorf("expected version %d, got %d", FileVersion, h.Version)
	}
	if h.PageSize != page.PageSize {
		t.Errorf("expected page size %d, got %d", page.PageSize, h.PageSize)
	}
	if h.CatalogRootID != CatalogRootPageID {
		t.Errorf("expected catalog root id %d, got %d", CatalogRootPageID, h.CatalogRootID)
	}
	if h.CatalogRevision != 0 {
		t.Errorf("expected catalog revision 0, got %d", h.CatalogRevision)
	}
	if h.CatalogRootLSN != 0 {
		t.Errorf("expected catalog root LSN 0, got %d", h.CatalogRootLSN)
	}
	if h.FreelistHead != 0 {
		t.Errorf("expected freelist head 0, got %d", h.FreelistHead)
	}
	if h.TotalPageCount != ReservedPageCount { // reserved system pages below FirstUserPageID
		t.Errorf("expected total page count %d, got %d", ReservedPageCount, h.TotalPageCount)
	}
	if h.CheckpointLSN != 0 {
		t.Errorf("expected checkpoint LSN 0, got %d", h.CheckpointLSN)
	}
}

func TestHeader0_EncodeDecode_RoundTrip(t *testing.T) {
	tests := []struct {
		name   string
		header Header0
	}{
		{
			name:   "default header",
			header: NewDefaultHeader0(),
		},
		{
			name: "custom header with non-zero fields",
			header: Header0{
				Magic: [16]byte{
					'Z', 'E', 'N', 'I', 'T', 'H', 'D', 'B',
					'_', 'S', 'Q', 'L', '_', 'G', 'O', '_',
				},
				Version:         FileVersion,
				PageSize:        page.PageSize,
				CatalogRootID:   page.ID(2),
				CatalogRevision: 42,
				CatalogRootLSN:  1024,
				FreelistHead:    page.ID(15),
				TotalPageCount:  page.ID(100),
				CheckpointLSN:   2048,
				NextUserPageID:  77,
				Reserved2:       [8]byte{1, 2, 3, 4, 5, 6, 7, 8},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := make([]byte, page.PageSize)

			err := tt.header.Encode(buf)
			if err != nil {
				t.Fatalf("unexpected encode error: %v", err)
			}

			// Verify that checksum was populated into header
			if tt.header.Checksum == 0 {
				t.Fatal("expected non-zero checksum after encode")
			}

			// Decode into a new header struct
			var decoded Header0
			err = decoded.Decode(buf)
			if err != nil {
				t.Fatalf("unexpected decode error: %v", err)
			}

			if decoded.Magic != tt.header.Magic {
				t.Errorf("magic mismatch: expected %q, got %q", tt.header.Magic, decoded.Magic)
			}
			if decoded.Version != tt.header.Version {
				t.Errorf("version mismatch: expected %d, got %d", tt.header.Version, decoded.Version)
			}
			if decoded.PageSize != tt.header.PageSize {
				t.Errorf("page size mismatch: expected %d, got %d", tt.header.PageSize, decoded.PageSize)
			}
			if decoded.CatalogRootID != tt.header.CatalogRootID {
				t.Errorf("catalog root mismatch: expected %d, got %d", tt.header.CatalogRootID, decoded.CatalogRootID)
			}
			if decoded.CatalogRevision != tt.header.CatalogRevision {
				t.Errorf("revision mismatch: expected %d, got %d", tt.header.CatalogRevision, decoded.CatalogRevision)
			}
			if decoded.CatalogRootLSN != tt.header.CatalogRootLSN {
				t.Errorf("root LSN mismatch: expected %d, got %d", tt.header.CatalogRootLSN, decoded.CatalogRootLSN)
			}
			if decoded.FreelistHead != tt.header.FreelistHead {
				t.Errorf("freelist head mismatch: expected %d, got %d", tt.header.FreelistHead, decoded.FreelistHead)
			}
			if decoded.TotalPageCount != tt.header.TotalPageCount {
				t.Errorf("total pages mismatch: expected %d, got %d", tt.header.TotalPageCount, decoded.TotalPageCount)
			}
			if decoded.CheckpointLSN != tt.header.CheckpointLSN {
				t.Errorf("checkpoint LSN mismatch: expected %d, got %d", tt.header.CheckpointLSN, decoded.CheckpointLSN)
			}
			if decoded.NextUserPageID != tt.header.NextUserPageID {
				t.Errorf("next user page watermark mismatch: expected %d, got %d",
					tt.header.NextUserPageID, decoded.NextUserPageID)
			}
			if decoded.Reserved2 != tt.header.Reserved2 {
				t.Errorf("reserved2 mismatch: expected %v, got %v", tt.header.Reserved2, decoded.Reserved2)
			}
			if decoded.Checksum != tt.header.Checksum {
				t.Errorf("checksum mismatch: expected 0x%08x, got 0x%08x", tt.header.Checksum, decoded.Checksum)
			}
		})
	}
}

func TestHeader0_ByteOffsetsCompliance(t *testing.T) {
	// Verify strict byte offsets
	h := NewDefaultHeader0()
	h.CatalogRevision = 0x12345678
	h.CatalogRootLSN = 0x9abcdef0
	h.FreelistHead = page.ID(0x01020304)
	h.TotalPageCount = page.ID(0x05060708)
	h.CheckpointLSN = 0x090a0b0c

	buf := make([]byte, Header0Size)
	if err := h.Encode(buf); err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	// Bytes 0-15: Magic
	if !bytes.Equal(buf[0:16], []byte(MagicString)) {
		t.Errorf("offset 0-15: magic mismatch %q", buf[0:16])
	}
	// Bytes 16-17: uint16 Version (FileVersion) Little Endian
	if binary.LittleEndian.Uint16(buf[16:18]) != FileVersion {
		t.Errorf("offset 16-17: version mismatch %d", binary.LittleEndian.Uint16(buf[16:18]))
	}
	// Bytes 18-19: uint16 page.PageSize Little Endian
	if binary.LittleEndian.Uint16(buf[18:20]) != page.PageSize {
		t.Errorf("offset 18-19: page size mismatch %d", binary.LittleEndian.Uint16(buf[18:20]))
	}
	// Bytes 20-23: uint32 CatalogRootID (CatalogRootPageID) Little Endian
	if binary.LittleEndian.Uint32(buf[20:24]) != CatalogRootPageID {
		t.Errorf("offset 20-23: catalog root mismatch %d", binary.LittleEndian.Uint32(buf[20:24]))
	}
	// Bytes 24-27: uint32 CatalogRevision Little Endian
	if binary.LittleEndian.Uint32(buf[24:28]) != 0x12345678 {
		t.Errorf("offset 24-27: revision mismatch 0x%x", binary.LittleEndian.Uint32(buf[24:28]))
	}
	// Bytes 28-31: uint32 CatalogRootLSN Little Endian
	if binary.LittleEndian.Uint32(buf[28:32]) != 0x9abcdef0 {
		t.Errorf("offset 28-31: root LSN mismatch 0x%x", binary.LittleEndian.Uint32(buf[28:32]))
	}
	// Bytes 32-35: uint32 Checksum (must match manual CRC32 with bytes 32-35 zeroed)
	storedCRC := binary.LittleEndian.Uint32(buf[32:36])
	checkBuf := make([]byte, Header0Size)
	copy(checkBuf, buf)
	binary.LittleEndian.PutUint32(checkBuf[32:36], 0)
	expectedCRC := crc32.ChecksumIEEE(checkBuf)
	if storedCRC != expectedCRC {
		t.Errorf("offset 32-35: checksum mismatch, stored 0x%08x, expected 0x%08x", storedCRC, expectedCRC)
	}

	// Bytes 36-39: Reserved (zeroed)
	if binary.LittleEndian.Uint32(buf[36:40]) != 0 {
		t.Errorf("offset 36-39: reserved not zero: 0x%x", binary.LittleEndian.Uint32(buf[36:40]))
	}
	// Bytes 40-43: uint32 FreelistHead Little Endian
	if binary.LittleEndian.Uint32(buf[40:44]) != 0x01020304 {
		t.Errorf("offset 40-43: freelist head mismatch 0x%x", binary.LittleEndian.Uint32(buf[40:44]))
	}
	// Bytes 44-47: uint32 TotalPageCount Little Endian
	if binary.LittleEndian.Uint32(buf[44:48]) != 0x05060708 {
		t.Errorf("offset 44-47: total page count mismatch 0x%x", binary.LittleEndian.Uint32(buf[44:48]))
	}
	// Bytes 48-51: uint32 CheckpointLSN Little Endian
	if binary.LittleEndian.Uint32(buf[48:52]) != 0x090a0b0c {
		t.Errorf("offset 48-51: checkpoint LSN mismatch 0x%x", binary.LittleEndian.Uint32(buf[48:52]))
	}
	// Bytes 52-63: Reserved padding (12 bytes zeroed)
	for i := 52; i < 64; i++ {
		if buf[i] != 0 {
			t.Errorf("offset %d: padding byte not zero: %d", i, buf[i])
		}
	}
}

func TestHeader0_ValidationErrors(t *testing.T) {
	h := NewDefaultHeader0()
	validBuf := make([]byte, page.PageSize)
	if err := h.Encode(validBuf); err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	t.Run("short buffer for encode", func(t *testing.T) {
		shortBuf := make([]byte, Header0Size-1)
		err := h.Encode(shortBuf)
		if !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("expected ErrBufferTooSmall, got %v", err)
		}
	})

	t.Run("short buffer for decode", func(t *testing.T) {
		var dec Header0
		shortBuf := make([]byte, Header0Size-1)
		err := dec.Decode(shortBuf)
		if !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("expected ErrBufferTooSmall, got %v", err)
		}
	})

	t.Run("corrupted magic bytes", func(t *testing.T) {
		corruptBuf := make([]byte, page.PageSize)
		copy(corruptBuf, validBuf)
		corruptBuf[0] = 'X' // Corrupt magic

		var dec Header0
		err := dec.Decode(corruptBuf)
		if !errors.Is(err, ErrInvalidMagic) {
			t.Errorf("expected ErrInvalidMagic, got %v", err)
		}
	})

	t.Run("invalid version", func(t *testing.T) {
		corruptBuf := make([]byte, page.PageSize)
		copy(corruptBuf, validBuf)
		// Change version to 1 (legacy version rejected)
		binary.LittleEndian.PutUint16(corruptBuf[16:18], 1)
		// Recalculate checksum so version check is triggered
		binary.LittleEndian.PutUint32(corruptBuf[32:36], 0)
		crc := crc32.ChecksumIEEE(corruptBuf[:Header0Size])
		binary.LittleEndian.PutUint32(corruptBuf[32:36], crc)

		var dec Header0
		err := dec.Decode(corruptBuf)
		if !errors.Is(err, ErrInvalidVersion) {
			t.Errorf("expected ErrInvalidVersion, got %v", err)
		}
	})

	t.Run("invalid page size in header", func(t *testing.T) {
		corruptBuf := make([]byte, page.PageSize)
		copy(corruptBuf, validBuf)
		// Change page size to 4096
		binary.LittleEndian.PutUint16(corruptBuf[18:20], 4096)
		binary.LittleEndian.PutUint32(corruptBuf[32:36], 0)
		crc := crc32.ChecksumIEEE(corruptBuf[:Header0Size])
		binary.LittleEndian.PutUint32(corruptBuf[32:36], crc)

		var dec Header0
		err := dec.Decode(corruptBuf)
		if !errors.Is(err, page.ErrInvalidPageSize) {
			t.Errorf("expected page.ErrInvalidPageSize, got %v", err)
		}
	})

	t.Run("tampered data causes checksum mismatch", func(t *testing.T) {
		corruptBuf := make([]byte, page.PageSize)
		copy(corruptBuf, validBuf)
		// Tamper with total page count at byte 44
		corruptBuf[44] ^= 0xff

		var dec Header0
		err := dec.Decode(corruptBuf)
		if !errors.Is(err, ErrChecksumMismatch) {
			t.Errorf("expected ErrChecksumMismatch, got %v", err)
		}
	})
}

func TestHeader0_FileManagerIntegration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "header_test.db")

	fm, err := OpenFileManager(dbPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFileManager failed: %v", err)
	}
	defer fm.Close()

	// Write Page 0
	h := NewDefaultHeader0()
	h.TotalPageCount = 5
	h.CatalogRevision = 3

	buf := make([]byte, page.PageSize)
	if err := h.Encode(buf); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	if err := fm.WritePage(0, buf); err != nil {
		t.Fatalf("WritePage(0) failed: %v", err)
	}

	if err := fm.Sync(); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	// Read Page 0 back
	readBuf := make([]byte, page.PageSize)
	if err := fm.ReadPage(0, readBuf); err != nil {
		t.Fatalf("ReadPage(0) failed: %v", err)
	}

	var readHeader Header0
	if err := readHeader.Decode(readBuf); err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if readHeader.TotalPageCount != 5 {
		t.Errorf("expected TotalPageCount 5, got %d", readHeader.TotalPageCount)
	}
	if readHeader.CatalogRevision != 3 {
		t.Errorf("expected CatalogRevision 3, got %d", readHeader.CatalogRevision)
	}
}
