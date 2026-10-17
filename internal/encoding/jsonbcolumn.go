package encoding

import (
	"encoding/binary"
	"math"

	"github.com/dgathogo/zenithdb/internal/jsonb"
)

// The on-disk column format for json columns is part of the row format
// (ROW_FORMAT.md): a 2-byte uint16 Little-Endian length prefix followed by
// the binary JSONB payload. These helpers are the tested mirror of the
// inline framing in row.go's TypeJSONB cases — production encoding frames
// inline so row-level errors carry column context, and the fuzz targets
// exercise the same framing through this seam.

// EncodeJSONBColumn serializes raw JSON into dst in on-disk column format
// (2-byte uint16 Little-Endian length prefix + binary JSONB payload).
func EncodeJSONBColumn(dst, rawJSON []byte) (int, error) {
	bin, err := jsonb.Encode(rawJSON)
	if err != nil {
		return 0, err
	}
	if len(bin) > math.MaxUint16 {
		return 0, ErrVarLengthTooLarge
	}

	needed := 2 + len(bin)
	if len(dst) < needed {
		return 0, ErrBufferTooSmall
	}

	binary.LittleEndian.PutUint16(dst[:2], uint16(len(bin)))
	copy(dst[2:needed], bin)
	return needed, nil
}

// DecodeJSONBColumn extracts the binary JSONB slice from an on-disk column buffer
// (2-byte uint16 Little-Endian length prefix + binary JSONB payload).
// Returns the binary JSONB payload, total bytes consumed (2 + len), or an error.
func DecodeJSONBColumn(src []byte) ([]byte, int, error) {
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
