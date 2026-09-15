package catalog

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"unicode/utf8"
)

var (
	// ErrVarLengthTooLarge indicates variable length data exceeds the uint16 maximum (65535 bytes).
	ErrVarLengthTooLarge = errors.New("variable length exceeds 65535 bytes")

	// ErrInvalidUTF8 indicates the bytes for a VARCHAR/TEXT field are not valid UTF-8.
	ErrInvalidUTF8 = errors.New("invalid UTF-8 sequence in varchar")

	// ErrInvalidBlobBase64 indicates the base64 string for a BLOB literal is malformed.
	ErrInvalidBlobBase64 = errors.New("invalid base64 encoding for blob literal")
)

// VarcharEncodedSize returns the number of bytes required to serialize a VARCHAR string on disk
// (2 bytes Little-Endian length prefix + string byte length, SPEC.md § 3).
func VarcharEncodedSize(s string) int {
	return 2 + len(s)
}

// EncodeVarchar serializes a UTF-8 string into dst with a 2-byte uint16 Little-Endian length prefix (SPEC.md § 3).
// Returns the total bytes written (2 + len(s)) or an error.
func EncodeVarchar(dst []byte, s string) (int, error) {
	if len(s) > math.MaxUint16 {
		return 0, ErrVarLengthTooLarge
	}
	needed := 2 + len(s)
	if len(dst) < needed {
		return 0, ErrBufferTooSmall
	}

	//nolint:gosec // guarded by MaxUint16 check above
	binary.LittleEndian.PutUint16(dst[:2], uint16(len(s)))
	copy(dst[2:needed], s)
	return needed, nil
}

// DecodeVarchar deserializes a VARCHAR string from src (SPEC.md § 3).
// Validates UTF-8 encoding. Returns the decoded string, the total bytes consumed (2 + len), or an error.
func DecodeVarchar(src []byte) (string, int, error) {
	if len(src) < 2 {
		return "", 0, ErrBufferTooSmall
	}
	length := int(binary.LittleEndian.Uint16(src[:2]))
	needed := 2 + length
	if len(src) < needed {
		return "", 0, ErrBufferTooSmall
	}

	payload := src[2:needed]
	if !utf8.Valid(payload) {
		return "", 0, ErrInvalidUTF8
	}

	return string(payload), needed, nil
}

// DecodeVarcharBytes returns a zero-copy byte slice view of the VARCHAR payload directly from src without allocating (SPEC.md § 3).
// Does not allocate a string. Returns the slice, total bytes consumed (2 + len), or an error.
func DecodeVarcharBytes(src []byte) ([]byte, int, error) {
	if len(src) < 2 {
		return nil, 0, ErrBufferTooSmall
	}
	length := int(binary.LittleEndian.Uint16(src[:2]))
	needed := 2 + length
	if len(src) < needed {
		return nil, 0, ErrBufferTooSmall
	}

	return src[2:needed], needed, nil
}

// BlobEncodedSize returns the number of bytes required to serialize raw binary BLOB data on disk
// (2 bytes Little-Endian length prefix + binary length, SPEC.md § 3).
func BlobEncodedSize(b []byte) int {
	return 2 + len(b)
}

// EncodeBlob serializes raw binary BLOB data into dst with a 2-byte uint16 Little-Endian length prefix (SPEC.md § 3).
// Returns the total bytes written (2 + len(b)) or an error.
func EncodeBlob(dst, b []byte) (int, error) {
	if len(b) > math.MaxUint16 {
		return 0, ErrVarLengthTooLarge
	}
	needed := 2 + len(b)
	if len(dst) < needed {
		return 0, ErrBufferTooSmall
	}

	//nolint:gosec // guarded by MaxUint16 check above
	binary.LittleEndian.PutUint16(dst[:2], uint16(len(b)))
	if len(b) > 0 {
		copy(dst[2:needed], b)
	}
	return needed, nil
}

// DecodeBlob deserializes raw binary BLOB data from src into a newly allocated byte slice (SPEC.md § 3).
// Returns the decoded slice, total bytes consumed (2 + len), or an error.
func DecodeBlob(src []byte) ([]byte, int, error) {
	if len(src) < 2 {
		return nil, 0, ErrBufferTooSmall
	}
	length := int(binary.LittleEndian.Uint16(src[:2]))
	needed := 2 + length
	if len(src) < needed {
		return nil, 0, ErrBufferTooSmall
	}

	if length == 0 {
		return []byte{}, needed, nil
	}

	out := make([]byte, length)
	copy(out, src[2:needed])
	return out, needed, nil
}

// DecodeBlobZeroCopy returns a zero-copy byte slice view of the BLOB payload directly from src without heap allocation (SPEC.md § 3).
// Returns the slice, total bytes consumed (2 + len), or an error.
func DecodeBlobZeroCopy(src []byte) ([]byte, int, error) {
	if len(src) < 2 {
		return nil, 0, ErrBufferTooSmall
	}
	length := int(binary.LittleEndian.Uint16(src[:2]))
	needed := 2 + length
	if len(src) < needed {
		return nil, 0, ErrBufferTooSmall
	}

	return src[2:needed], needed, nil
}

// BlobToBase64 encodes raw binary bytes to standard base64 string for SQL query literals (SPEC.md § 3).
func BlobToBase64(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

// Base64DecodedLen returns the maximum decoded byte length for a base64 string.
func Base64DecodedLen(s string) int {
	return base64.StdEncoding.DecodedLen(len(s))
}

// DecodeBlobBase64 decodes a base64 string from a SQL BLOB literal into raw binary bytes (SPEC.md § 3).
func DecodeBlobBase64(s string) ([]byte, error) {
	if len(s) == 0 {
		return []byte{}, nil
	}
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, ErrInvalidBlobBase64
	}
	return data, nil
}

// DecodeBlobBase64To decodes a base64 string from a SQL BLOB literal directly into dst with zero heap allocation (SPEC.md § 3).
// Returns the number of bytes written to dst or an error.
func DecodeBlobBase64To(dst []byte, s string) (int, error) {
	if len(s) == 0 {
		return 0, nil
	}

	// Calculate decoded size to ensure dst is large enough
	decodedLen := base64.StdEncoding.DecodedLen(len(s))
	// If padding exists, exact length could be 1 or 2 bytes less
	if strings.HasSuffix(s, "==") {
		decodedLen -= 2
	} else if strings.HasSuffix(s, "=") {
		decodedLen -= 1
	}

	if len(dst) < decodedLen {
		return 0, ErrBufferTooSmall
	}

	n, err := base64.StdEncoding.Decode(dst, []byte(s))
	if err != nil {
		return 0, ErrInvalidBlobBase64
	}
	return n, nil
}
