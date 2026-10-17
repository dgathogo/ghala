package encoding

import (
	"encoding/binary"
	"errors"
	"math"
	"unicode/utf8"
)

var (
	// ErrVarLengthTooLarge indicates variable length data exceeds the uint16 maximum (65535 bytes).
	ErrVarLengthTooLarge = errors.New("variable length exceeds 65535 bytes")

	// ErrInvalidUTF8 indicates the bytes for a VARCHAR/TEXT field are not valid UTF-8.
	ErrInvalidUTF8 = errors.New("invalid UTF-8 sequence in varchar")
)

// VarcharEncodedSize returns the number of bytes required to serialize a VARCHAR string on disk
// (2 bytes Little-Endian length prefix + string byte length).
func VarcharEncodedSize(s string) int {
	return 2 + len(s)
}

// EncodeVarchar serializes a UTF-8 string into dst with a 2-byte uint16 Little-Endian length prefix.
// Returns the total bytes written (2 + len(s)) or an error.
func EncodeVarchar(dst []byte, s string) (int, error) {
	if len(s) > math.MaxUint16 {
		return 0, ErrVarLengthTooLarge
	}
	needed := 2 + len(s)
	if len(dst) < needed {
		return 0, ErrBufferTooSmall
	}

	binary.LittleEndian.PutUint16(dst[:2], uint16(len(s)))
	copy(dst[2:needed], s)
	return needed, nil
}

// DecodeVarchar deserializes a VARCHAR string from src.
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

// DecodeVarcharBytes returns a zero-copy byte slice view of the VARCHAR payload directly from src without allocating.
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
