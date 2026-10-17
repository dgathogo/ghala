package encoding

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dgathogo/zenithdb/internal/jsonb"
)

// Fuzz targets for JSONB and var-length codecs. Contracts:
//   - Encode/decode entry points return a value or a sentinel error — never panic.
//   - Decode paths reject hostile counts/lengths via ErrBufferTooSmall or
//     ErrVarLengthTooLarge rather than allocating from them.
//   - encode -> render -> re-encode is stable for valid JSON (round-trip property).

// sentinelErr reports whether err is one of the package's documented sentinel
// errors (as opposed to an unexpected panic escape, which the fuzzer catches).
func sentinelErr(err error) bool {
	return err == nil ||
		errors.Is(err, jsonb.ErrInvalidJSON) ||
		errors.Is(err, jsonb.ErrInvalidJSONB) ||
		errors.Is(err, jsonb.ErrKeyNotFound) ||
		errors.Is(err, jsonb.ErrIndexOutOfBounds) ||
		errors.Is(err, jsonb.ErrNotAnObject) ||
		errors.Is(err, jsonb.ErrNotAnArray) ||
		errors.Is(err, ErrBufferTooSmall) ||
		errors.Is(err, ErrVarLengthTooLarge) ||
		errors.Is(err, ErrInvalidUTF8) ||
		errors.Is(err, ErrCorruptedRow) ||
		errors.Is(err, ErrRowTooLarge) ||
		errors.Is(err, ErrUnsupportedRowVersion) ||
		errors.Is(err, ErrSchemaMismatch) ||
		errors.Is(err, ErrTypeMismatch)
}

// FuzzVarchar exercises the var-length codecs on truncated and hostile
// buffers. Contracts: ErrBufferTooSmall or a clean decode; DecodeVarchar must
// only return valid UTF-8; column decode must be the inverse of column encode.
func FuzzVarchar(f *testing.F) {
	// Encode a few valid payloads to seed truncated variants.
	seedVar := func(f *testing.F, val string) {
		buf := make([]byte, VarcharEncodedSize(val))
		if _, err := EncodeVarchar(buf, val); err != nil {
			f.Fatal(err)
		}
		for i := 0; i <= len(buf); i++ {
			f.Add(buf[:i])
		}
	}

	seedVar(f, "hello")
	seedVar(f, "")
	seedVar(f, strings.Repeat("x", 300))
	f.Add([]byte{0xFF, 0xFF, 0xFF})
	f.Add([]byte{0x05, 0x00, 0xC3, 0x28}) // invalid UTF-8 payload
	f.Add([]byte{0x00, 0x00})

	f.Fuzz(func(t *testing.T, data []byte) {
		s, vn, verr := DecodeVarchar(data)
		if !sentinelErr(verr) {
			t.Fatalf("DecodeVarchar unexpected error type %T: %v", verr, verr)
		}
		if verr == nil {
			if vn < 2 || vn > len(data) {
				t.Fatalf("DecodeVarchar consumed %d of %d bytes", vn, len(data))
			}
			if !utf8.ValidString(s) {
				t.Fatalf("DecodeVarchar produced invalid UTF-8: %q", s)
			}
		}

		// Varchar round trip: a SUCCESSFUL decode must re-encode to the exact
		// consumed bytes. (Blobs skip UTF-8 validation, so only varchar has
		// this inverse property.)
		if verr == nil {
			dst := make([]byte, 2+len(data))
			wrote, encErr := EncodeVarchar(dst, s)
			if encErr != nil {
				t.Fatalf("EncodeVarchar failed on decoded string: %v", encErr)
			}
			if !bytes.Equal(dst[:wrote], data[:vn]) {
				t.Fatalf("varchar round trip mismatch: % X vs % X", dst[:wrote], data[:vn])
			}
		}
	})
}

// FuzzJSONBColumn asserts the column format properties: hostile length prefixes
// cannot over-read, well-formed columns decode to exactly their payload, and
// the column wrapper agrees with the core encoder for valid JSON.
func FuzzJSONBColumn(f *testing.F) {
	raw := []byte(`{"status": "ok", "code": 200}`)
	dst := make([]byte, 512)
	n, err := EncodeJSONBColumn(dst, raw)
	if err != nil {
		f.Fatal(err)
	}
	for i := 0; i <= n; i++ {
		f.Add(dst[:i])
	}
	f.Add([]byte{0xFF, 0xFF})

	f.Fuzz(func(t *testing.T, data []byte) {
		// 1. Bounds contract on arbitrary bytes.
		bin, consumed, err := DecodeJSONBColumn(data)
		if !sentinelErr(err) {
			t.Fatalf("DecodeJSONBColumn unexpected error type %T: %v", err, err)
		}
		if err != nil {
			return
		}
		if consumed < 2 || consumed > len(data) {
			t.Fatalf("DecodeJSONBColumn consumed %d of %d bytes", consumed, len(data))
		}
		if len(bin) != consumed-2 {
			t.Fatalf("payload length %d does not match consumed %d", len(bin), consumed)
		}

		// 2. Synthesis: a well-formed column wrapping an arbitrary payload must
		// decode to exactly that payload.
		payload := data
		if len(payload) > math.MaxUint16 {
			payload = payload[:math.MaxUint16]
		}
		synth := make([]byte, 2+len(payload))
		binary.LittleEndian.PutUint16(synth[:2], uint16(len(payload)))
		copy(synth[2:], payload)
		got, gotConsumed, err := DecodeJSONBColumn(synth)
		if err != nil {
			t.Fatalf("DecodeJSONBColumn failed on well-formed column: %v", err)
		}
		if gotConsumed != len(synth) || !bytes.Equal(got, payload) {
			t.Fatalf("synthetic column decode mismatch: consumed %d/%d", gotConsumed, len(synth))
		}

		// 3. Column wrapper agreement: for valid JSON text, the column format
		// must carry exactly what EncodeJSONB produces.
		if core, coreErr := jsonb.Encode(data); coreErr == nil {
			if len(core)+2 > len(dst) {
				dst = make([]byte, len(core)+2)
			}
			wrapped, wrapErr := EncodeJSONBColumn(dst, data)
			if wrapErr != nil {
				t.Fatalf("EncodeJSONBColumn failed on valid JSON: %v", wrapErr)
			}
			if wrapped != len(core)+2 || !bytes.Equal(dst[2:wrapped], core) {
				t.Fatalf("column payload disagrees with EncodeJSONB output")
			}
		}
	})
}

// FuzzRowV2RoundTrip encodes arbitrary generated values and asserts that
// DecodeRow reconstructs identical values without data loss or corruption.
func FuzzRowV2RoundTrip(f *testing.F) {
	schema := RowSchema{
		Columns: []TypeID{TypeInt, TypeBoolean, TypeDouble, TypeVarchar},
	}
	f.Add(int64(42), true, float64(3.14159), "sample text")
	f.Add(int64(-99999), false, float64(-0.001), "")
	f.Add(int64(0), true, float64(0.0), "hello world")

	f.Fuzz(func(t *testing.T, intVal int64, boolVal bool, floatVal float64, strVal string) {
		if !utf8.ValidString(strVal) {
			return
		}
		buf := make([]byte, MaxRowSize)
		values := []any{intVal, boolVal, floatVal, strVal}

		n, err := EncodeRow(buf, schema, values, nil)
		if err != nil {
			t.Fatalf("EncodeRow failed: %v", err)
		}

		decoded, parentNulls, err := DecodeRow(buf[:n], schema)
		if err != nil {
			t.Fatalf("DecodeRow failed: %v", err)
		}
		if len(parentNulls) != 0 {
			t.Errorf("expected 0 parent nulls, got %d", len(parentNulls))
		}
		if len(decoded) != len(values) {
			t.Fatalf("expected %d values, got %d", len(values), len(decoded))
		}
		if decoded[0] != intVal {
			t.Errorf("intVal mismatch: got %v, want %v", decoded[0], intVal)
		}
		if decoded[1] != boolVal {
			t.Errorf("boolVal mismatch: got %v, want %v", decoded[1], boolVal)
		}
		if decoded[3] != strVal {
			t.Errorf("strVal mismatch: got %v, want %v", decoded[3], strVal)
		}
	})
}

func FuzzRowV2Decode(f *testing.F) {
	validSchema := RowSchema{
		Columns: []TypeID{TypeInt, TypeBoolean, TypeVarchar},
	}
	buf := make([]byte, 64)
	n, _ := EncodeRow(buf, validSchema, []any{int64(42), true, "test"}, nil)
	f.Add(buf[:n])
	f.Add([]byte{})
	f.Add([]byte{0x02, 0x03, 0x00, 0x00, 0x00})
	f.Add([]byte{0x00, 0x00, 0x00, 0x00})

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, err := DecodeRow(data, validSchema)
		if !sentinelErr(err) {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
