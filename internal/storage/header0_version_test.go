package storage

import (
	"encoding/binary"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract tests for the on-disk file version gate:
//
//   - The file version advances whenever the physical on-disk layout changes
//     (row payload format, catalog page layout), so a file written by an
//     incompatible build is refused at open instead of failing mid-query on
//     a stale row or catalog image.
//   - The refusal is loud: the error identifies the file's version and the
//     version this build supports, while keeping the ErrInvalidVersion
//     sentinel identity for errors.Is callers.

func TestHeader0_FileVersionTracksPhysicalFormat(t *testing.T) {
	// The file version advances whenever the physical layout or the base type
	// set changes. It last advanced when the full-text index key layout gained a
	// column-ordinal prefix: an older build would misread a text index's keys, so
	// it must refuse the file rather than serve wrong matches.
	if FileVersion != 11 {
		t.Fatalf("FileVersion = %d, want 11", FileVersion)
	}
}

// versionedHeaderBuf builds a full page-0 image whose header carries the
// given version and a valid checksum, as a writer of that era would have
// produced.
func versionedHeaderBuf(t *testing.T, version uint16) []byte {
	t.Helper()
	h := NewDefaultHeader0()
	h.Version = version
	buf := make([]byte, page.PageSize)
	if err := h.Encode(buf); err != nil {
		t.Fatalf("encode header: %v", err)
	}
	return buf
}

func TestHeader0_DecodeRefusesForeignVersionsLoudly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version uint16
	}{
		{"four releases back", 2},
		{"three releases back", 3},
		{"two releases back", 4},
		{"older", 1},
		{"previous release", 10},
		{"newer build", FileVersion + 1},
		{"zero", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := versionedHeaderBuf(t, tc.version)
			var h Header0
			err := h.Decode(buf)
			if !errors.Is(err, ErrInvalidVersion) {
				t.Fatalf("Decode version %d: err = %v, want ErrInvalidVersion", tc.version, err)
			}
			// Loud: the message must name the file's version and the
			// supported version so the operator can act on it.
			msg := err.Error()
			if !strings.Contains(msg, strconv.FormatUint(uint64(tc.version), 10)) {
				t.Errorf("error message %q does not name the file's version %d", msg, tc.version)
			}
			if !strings.Contains(msg, strconv.FormatUint(uint64(FileVersion), 10)) {
				t.Errorf("error message %q does not name the supported version %d", msg, FileVersion)
			}
		})
	}
}

func TestHeader0_DecodeAcceptsCurrentVersion(t *testing.T) {
	buf := versionedHeaderBuf(t, FileVersion)
	var h Header0
	if err := h.Decode(buf); err != nil {
		t.Fatalf("Decode current version: %v", err)
	}
	if h.Version != FileVersion {
		t.Errorf("decoded version = %d, want %d", h.Version, FileVersion)
	}
}

// A version mismatch must be detected before the checksum of a hostile image
// can mask it: patching only the version bytes of a valid current-version
// header (leaving the stale checksum) still fails, on the checksum sentinel —
// the checksum precedes the version check, so a corrupted version field can
// never silently pass as a different-but-valid version.
func TestHeader0_DecodeChecksumGuardsVersionField(t *testing.T) {
	buf := versionedHeaderBuf(t, FileVersion)
	foreign := uint16(FileVersion) ^ 0xFFFF            // any value other than the supported one
	binary.LittleEndian.PutUint16(buf[16:18], foreign) // stale checksum now

	var h Header0
	err := h.Decode(buf)
	if err == nil {
		t.Fatal("patched version with stale checksum decoded successfully")
	}
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Errorf("err = %v, want ErrChecksumMismatch", err)
	}
}
