package encoding

import (
	"encoding/binary"
	"errors"
	"unicode/utf8"
)

// MaxVarLength is the maximum byte length of a single VARCHAR, BLOB, or JSONB
// column value (16 MiB), lifting the legacy 64 KiB uint16 ceiling.
const MaxVarLength = 16 << 20

var (
	// ErrVarLengthTooLarge indicates variable length data exceeds MaxVarLength.
	ErrVarLengthTooLarge = errors.New("variable length exceeds maximum size")

	// ErrInvalidUTF8 indicates the bytes for a VARCHAR/TEXT field are not valid UTF-8.
	ErrInvalidUTF8 = errors.New("invalid UTF-8 sequence in varchar")
)

// VarcharEncodedSize returns the number of bytes required to serialize a VARCHAR string on disk
// (4 bytes Little-Endian uint32 length prefix + string byte length).
func VarcharEncodedSize(s string) int {
	return 4 + len(s)
}

// EncodeVarchar serializes a UTF-8 string into dst with a 4-byte uint32 Little-Endian length prefix.
// Returns the total bytes written (4 + len(s)) or an error.
func EncodeVarchar(dst []byte, s string) (int, error) {
	if len(s) > MaxVarLength {
		return 0, ErrVarLengthTooLarge
	}
	needed := 4 + len(s)
	if len(dst) < needed {
		return 0, ErrBufferTooSmall
	}

	binary.LittleEndian.PutUint32(dst[:4], uint32(len(s)))
	copy(dst[4:needed], s)
	return needed, nil
}

// DecodeVarchar deserializes a VARCHAR string from src.
// Validates UTF-8 encoding. Returns the decoded string, the total bytes consumed (4 + len), or an error.
func DecodeVarchar(src []byte) (string, int, error) {
	if len(src) < 4 {
		return "", 0, ErrBufferTooSmall
	}
	rawLen := binary.LittleEndian.Uint32(src[:4])
	if rawLen > MaxVarLength {
		return "", 0, ErrVarLengthTooLarge
	}
	length := int(rawLen)
	needed := 4 + length
	if len(src) < needed {
		return "", 0, ErrBufferTooSmall
	}

	payload := src[4:needed]
	if !utf8.Valid(payload) {
		return "", 0, ErrInvalidUTF8
	}

	return string(payload), needed, nil
}

// DecodeVarcharBytes returns a zero-copy byte slice view of the VARCHAR payload directly from src without allocating.
// Does not allocate a string. Returns the slice, total bytes consumed (4 + len), or an error.
func DecodeVarcharBytes(src []byte) ([]byte, int, error) {
	if len(src) < 4 {
		return nil, 0, ErrBufferTooSmall
	}
	rawLen := binary.LittleEndian.Uint32(src[:4])
	if rawLen > MaxVarLength {
		return nil, 0, ErrVarLengthTooLarge
	}
	length := int(rawLen)
	needed := 4 + length
	if len(src) < needed {
		return nil, 0, ErrBufferTooSmall
	}

	return src[4:needed], needed, nil
}
