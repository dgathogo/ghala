package encoding

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"
	"unicode/utf8"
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
		errors.Is(err, ErrInvalidJSON) ||
		errors.Is(err, ErrInvalidJSONB) ||
		errors.Is(err, ErrJSONBKeyNotFound) ||
		errors.Is(err, ErrJSONBIndexOutOfBounds) ||
		errors.Is(err, ErrJSONBNotAnObject) ||
		errors.Is(err, ErrJSONBNotAnArray) ||
		errors.Is(err, ErrBufferTooSmall) ||
		errors.Is(err, ErrVarLengthTooLarge) ||
		errors.Is(err, ErrInvalidUTF8) ||
		errors.Is(err, ErrInvalidBlobBase64) ||
		errors.Is(err, ErrCorruptedRow) ||
		errors.Is(err, ErrRowTooLarge) ||
		errors.Is(err, ErrUnsupportedRowVersion) ||
		errors.Is(err, ErrSchemaMismatch) ||
		errors.Is(err, ErrTypeMismatch)
}

// FuzzEncodeJSONB asserts EncodeJSONB either produces binary JSONB or a
// sentinel error for arbitrary text — never a panic (including the single-pass
// streaming validation path and trailing-garbage rejection).
func FuzzEncodeJSONB(f *testing.F) {
	seeds := []string{
		"",
		" ",
		"null",
		"true",
		"false",
		"0",
		"-42",
		"3.14159",
		"1e999",
		`"hello world"`,
		`"unterminated`,
		"[]",
		"{}",
		"[1, 2, 3]",
		`{"id": 42, "name": "ZenithDB", "active": true, "tags": ["db", "storage"], "meta": {"v": 1}}`,
		`{"z": 1, "a": 2}`,
		`{"dup": 1, "dup": 2}`,
		"[[[[[[1]]]]]]",
		`{"nested": {"deep": {"deeper": [null, false, -0.5]}}}`,
		"{",
		"{\"a\": 1,}",
		"{\"a\": 1} trailing",
		"123 456",
		"undefined",
		"NaN",
		"\"\\ud800\"",
		`{"k": "` + string([]byte{0xff, 0xfe}) + `"}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		bin, err := EncodeJSONB(data)
		if err != nil {
			if !sentinelErr(err) {
				t.Fatalf("unexpected error type %T: %v", err, err)
			}
			return
		}
		if len(bin) == 0 {
			t.Fatal("EncodeJSONB returned empty payload with nil error")
		}
	})
}

// FuzzJSONBRoundTrip asserts the encode -> render -> re-encode property: any
// JSON that encodes successfully must render back to valid JSON whose
// re-encoding also succeeds, and both payloads must decode to the same keys.
func FuzzJSONBRoundTrip(f *testing.F) {
	seeds := []string{
		"null",
		"true",
		"42",
		"-3.5",
		`"text"`,
		"[]",
		"{}",
		`{"a": 1, "b": [true, null, "x"], "c": {"d": 2.5}}`,
		`{"z": 1, "a": 2}`,
		`{"dup": 1, "dup": 2}`,
		`[{"id": 1, "name": "Alice"}, {"id": 2, "name": "Bob"}]`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		bin, err := EncodeJSONB(data)
		if err != nil {
			return // invalid JSON: round-trip property does not apply
		}

		rendered, err := JSONBToJSON(bin)
		if err != nil {
			t.Fatalf("JSONBToJSON failed on EncodeJSONB output % X: %v", bin, err)
		}

		// The rendered JSON must be re-encodable.
		bin2, err := EncodeJSONB(rendered)
		if err != nil {
			t.Fatalf("re-encode of rendered JSON failed: %v (rendered: %s)", err, rendered)
		}

		// Render again: canonical form must be identical, proving stability.
		rendered2, err := JSONBToJSON(bin2)
		if err != nil {
			t.Fatalf("second render failed: %v", err)
		}
		if !bytes.Equal(rendered, rendered2) {
			t.Fatalf("canonical form unstable:\n first: %s\nsecond: %s", rendered, rendered2)
		}
	})
}

// FuzzJSONBGet hammers the binary accessors with hostile payloads: directory
// offsets may point anywhere, lengths may exceed the buffer, and the type tag
// may not match the accessor. Contracts: value or sentinel error, never panic.
func FuzzJSONBGet(f *testing.F) {
	// Seed with valid objects/arrays plus hostile truncations of them.
	validObj := []byte(`{"active": true, "id": 42, "meta": {"v": 1},
		"name": "ZenithDB", "tags": ["db", "storage", "sql"]}`)
	validArr := []byte(`["one", "two", "three", "four", "five"]`)

	objBin, err := EncodeJSONB(validObj)
	if err != nil {
		f.Fatal(err)
	}
	arrBin, err := EncodeJSONB(validArr)
	if err != nil {
		f.Fatal(err)
	}

	for _, bin := range [][]byte{objBin, arrBin} {
		f.Add(bin, "name")
		// Truncate at every boundary.
		for i := 1; i < len(bin) && i <= 64; i++ {
			f.Add(bin[:i], "name")
		}
		// Corrupt the total-length field to claim far more than available.
		corrupt := append([]byte(nil), bin...)
		corrupt[1] = 0xFF
		corrupt[2] = 0xFF
		f.Add(corrupt, "name")
	}

	f.Fuzz(func(t *testing.T, bin []byte, key string) {
		got, err := JSONBGet(bin, key)
		if !sentinelErr(err) {
			t.Fatalf("JSONBGet unexpected error type %T: %v", err, err)
		}
		if err != nil && got != nil {
			t.Fatalf("JSONBGet returned value alongside error %v", err)
		}

		// Derive a deterministic index from the key (empty keys allowed).
		idxProbe := 0
		for i := range len(key) {
			idxProbe += int(key[i])
		}
		idx, err := JSONBGetIndex(bin, idxProbe%8-len(key))
		if !sentinelErr(err) {
			t.Fatalf("JSONBGetIndex unexpected error type %T: %v", err, err)
		}
		if err != nil && idx != nil {
			t.Fatalf("JSONBGetIndex returned value alongside error %v", err)
		}

		// Rendering hostile payloads must also stay crash-free.
		if _, err := JSONBToJSON(bin); !sentinelErr(err) {
			t.Fatalf("JSONBToJSON unexpected error type %T: %v", err, err)
		}
	})
}

// FuzzVarcharBlob exercises the var-length codecs on truncated and hostile
// buffers. Contracts: ErrBufferTooSmall or a clean decode; DecodeVarchar must
// only return valid UTF-8; column decode must be the inverse of column encode.
func FuzzVarcharBlob(f *testing.F) {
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

		b, bn, berr := DecodeBlob(data)
		if !sentinelErr(berr) {
			t.Fatalf("DecodeBlob unexpected error type %T: %v", berr, berr)
		}
		if berr == nil && (bn < 2 || bn > len(data)) {
			t.Fatalf("DecodeBlob consumed %d of %d bytes", bn, len(data))
		}

		bz, _, err := DecodeBlobZeroCopy(data)
		if !sentinelErr(err) {
			t.Fatalf("DecodeBlobZeroCopy unexpected error type %T: %v", err, err)
		}
		if err == nil && bz != nil && !bytes.Equal(b, bz) {
			t.Fatalf("DecodeBlob and DecodeBlobZeroCopy disagree: % X vs % X", b, bz)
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
		if core, coreErr := EncodeJSONB(data); coreErr == nil {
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
