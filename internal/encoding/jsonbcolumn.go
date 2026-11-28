package encoding

import (
	"encoding/binary"

	"github.com/dgathogo/zenithdb/internal/jsonb"
)

// EncodeJSONBColumn serializes raw JSON into dst in on-disk column format
// (4-byte uint32 Little-Endian length prefix + binary JSONB payload).
func EncodeJSONBColumn(dst, rawJSON []byte) (int, error) {
	bin, err := jsonb.Encode(rawJSON)
	if err != nil {
		return 0, err
	}
	if len(bin) > MaxVarLength {
		return 0, ErrVarLengthTooLarge
	}

	needed := 4 + len(bin)
	if len(dst) < needed {
		return 0, ErrBufferTooSmall
	}

	binary.LittleEndian.PutUint32(dst[:4], uint32(len(bin)))
	copy(dst[4:needed], bin)
	return needed, nil
}

// DecodeJSONBColumn extracts the binary JSONB slice from an on-disk column buffer
// (4-byte uint32 Little-Endian length prefix + binary JSONB payload).
// Returns the binary JSONB payload, total bytes consumed (4 + len), or an error.
func DecodeJSONBColumn(src []byte) ([]byte, int, error) {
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
