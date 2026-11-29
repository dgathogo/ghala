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
		errors.Is(err, ErrTypeMismatch) ||
		errors.Is(err, ErrInvalidBoolean) ||
		errors.Is(err, ErrInvalidUUIDString) ||
		errors.Is(err, ErrInvalidTimestampOffset) ||
		errors.Is(err, ErrInvalidTimestampFormat) ||
		errors.Is(err, ErrInvalidDateFormat) ||
		errors.Is(err, ErrInvalidTimeOfDay) ||
		errors.Is(err, ErrInvalidTimeOfDayFormat)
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
			if vn < 4 || vn > len(data) {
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
			dst := make([]byte, 4+len(data))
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
	// Seed valid JSON text so step 3's column-wrapper agreement executes on replay.
	f.Add([]byte(`{"a":1}`))
	f.Add([]byte("null"))
	f.Add([]byte("[1,2]"))

	f.Fuzz(func(t *testing.T, data []byte) {
		// 1. Bounds contract on arbitrary bytes.
		bin, consumed, err := DecodeJSONBColumn(data)
		if !sentinelErr(err) {
			t.Fatalf("DecodeJSONBColumn unexpected error type %T: %v", err, err)
		}
		if err != nil {
			return
		}
		if consumed < 4 || consumed > len(data) {
			t.Fatalf("DecodeJSONBColumn consumed %d of %d bytes", consumed, len(data))
		}
		if len(bin) != consumed-4 {
			t.Fatalf("payload length %d does not match consumed %d", len(bin), consumed)
		}

		// 2. Synthesis: a well-formed column wrapping an arbitrary payload must
		// decode to exactly that payload.
		payload := data
		if len(payload) > MaxVarLength {
			payload = payload[:MaxVarLength]
		}
		synth := make([]byte, 4+len(payload))
		binary.LittleEndian.PutUint32(synth[:4], uint32(len(payload)))
		copy(synth[4:], payload)
		got, gotConsumed, err := DecodeJSONBColumn(synth)
		if err != nil {
			t.Fatalf("DecodeJSONBColumn failed on well-formed column: %v", err)
		}
		if gotConsumed != len(synth) || !bytes.Equal(got, payload) {
			t.Fatalf("synthetic column decode mismatch: consumed %d/%d", gotConsumed, len(synth))
		}

		// 3. Column wrapper agreement: for valid JSON text, the column format
		// must carry a 4-byte length prefix plus exactly what EncodeJSONB produces.
		if core, coreErr := jsonb.Encode(data); coreErr == nil {
			if len(core)+4 > len(dst) {
				dst = make([]byte, len(core)+4)
			}
			wrapped, wrapErr := EncodeJSONBColumn(dst, data)
			if wrapErr != nil {
				t.Fatalf("EncodeJSONBColumn failed on valid JSON: %v", wrapErr)
			}
			if wrapped != len(core)+4 || !bytes.Equal(dst[4:wrapped], core) {
				t.Fatalf("column payload disagrees with EncodeJSONB output: wrapped=%d want=%d", wrapped, len(core)+4)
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
		gotFloat, ok := decoded[2].(float64)
		if !ok || (gotFloat != floatVal && !(math.IsNaN(floatVal) && math.IsNaN(gotFloat))) {
			t.Errorf("floatVal mismatch: got %v, want %v", decoded[2], floatVal)
		}
		if decoded[3] != strVal {
			t.Errorf("strVal mismatch: got %v, want %v", decoded[3], strVal)
		}
	})
}

// FuzzScalarDecode exercises the fixed-size scalar decoders on truncated and
// hostile buffers. Contracts: each returns a value or a sentinel error — never
// panics — and a successful decode re-encodes to a value that decodes back
// identically.
func FuzzScalarDecode(f *testing.F) {
	f.Add([]byte{})
	f.Add(make([]byte, 16))
	f.Add([]byte{0x01})
	f.Add([]byte{0x02})
	f.Add([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})
	f.Add([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xFF, 0xFF})

	f.Fuzz(func(t *testing.T, data []byte) {
		if v, err := DecodeInt(data); !sentinelErr(err) {
			t.Fatalf("DecodeInt unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, IntSize)
			if e := EncodeInt(buf, v); e != nil {
				t.Fatalf("EncodeInt: %v", e)
			}
			if got, _ := DecodeInt(buf); got != v {
				t.Fatalf("int round trip: got %d want %d", got, v)
			}
		}

		if v, err := DecodeBoolean(data); !sentinelErr(err) {
			t.Fatalf("DecodeBoolean unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, BooleanSize)
			if e := EncodeBoolean(buf, v); e != nil {
				t.Fatalf("EncodeBoolean: %v", e)
			}
			if got, _ := DecodeBoolean(buf); got != v {
				t.Fatalf("bool round trip: got %v want %v", got, v)
			}
		}

		if v, err := DecodeDouble(data); !sentinelErr(err) {
			t.Fatalf("DecodeDouble unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, DoubleSize)
			if e := EncodeDouble(buf, v); e != nil {
				t.Fatalf("EncodeDouble: %v", e)
			}
			if got, _ := DecodeDouble(buf); got != v && !(math.IsNaN(got) && math.IsNaN(v)) {
				t.Fatalf("double round trip: got %v want %v", got, v)
			}
		}

		if v, err := DecodeUUID(data); !sentinelErr(err) {
			t.Fatalf("DecodeUUID unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, UUIDSize)
			if e := EncodeUUID(buf, v); e != nil {
				t.Fatalf("EncodeUUID: %v", e)
			}
			if got, _ := DecodeUUID(buf); got != v {
				t.Fatalf("uuid round trip mismatch")
			}
		}

		if v, err := DecodeTimestampTZ(data); !sentinelErr(err) {
			t.Fatalf("DecodeTimestampTZ unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, TimestampTZSize)
			if e := EncodeTimestampTZ(buf, v); e != nil {
				t.Fatalf("EncodeTimestampTZ: %v", e)
			}
			if got, _ := DecodeTimestampTZ(buf); got != v {
				t.Fatalf("timestamp round trip: got %v want %v", got, v)
			}
		}

		if v, err := DecodeDate(data); !sentinelErr(err) {
			t.Fatalf("DecodeDate unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, DateSize)
			if e := EncodeDate(buf, v); e != nil {
				t.Fatalf("EncodeDate: %v", e)
			}
			if got, _ := DecodeDate(buf); got != v {
				t.Fatalf("date round trip: got %v want %v", got, v)
			}
		}

		if v, err := DecodeTimeOfDay(data); !sentinelErr(err) {
			t.Fatalf("DecodeTimeOfDay unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, TimeOfDaySize)
			if e := EncodeTimeOfDay(buf, v); e != nil {
				t.Fatalf("EncodeTimeOfDay: %v", e)
			}
			if got, _ := DecodeTimeOfDay(buf); got != v {
				t.Fatalf("time round trip: got %v want %v", got, v)
			}
		}
	})
}

// FuzzParseScalars exercises the string-literal parsers on arbitrary input.
// Contracts: each returns a value or a sentinel error — never panics — and a
// successful parse re-renders to a string that parses back to the same value.
// The timestamp case also pins the encodable-offset invariant: a parsed value
// must always be writable (EncodeTimestampTZ must accept it).
func FuzzParseScalars(f *testing.F) {
	f.Add("2026-09-15T12:00:00Z")
	f.Add("2026-09-15")
	f.Add("2026-09-15T12:00:00+02:00")
	f.Add("12:00:00.5")
	f.Add("12:00")
	f.Add("00000000-0000-0000-0000-000000000000")
	f.Add("")
	f.Add("not-a-value")

	f.Fuzz(func(t *testing.T, s string) {
		if u, err := ParseUUID(s); !sentinelErr(err) {
			t.Fatalf("ParseUUID unexpected error: %v", err)
		} else if err == nil {
			if u2, err2 := ParseUUID(u.String()); err2 != nil || u2 != u {
				t.Fatalf("UUID round trip failed: %v (%v)", u2, err2)
			}
		}

		if ts, err := ParseTimestampTZ(s); !sentinelErr(err) {
			t.Fatalf("ParseTimestampTZ unexpected error: %v", err)
		} else if err == nil {
			buf := make([]byte, TimestampTZSize)
			if e := EncodeTimestampTZ(buf, ts); e != nil {
				t.Fatalf("parsed timestamp %q is not encodable: %v", s, e)
			}
			if ts2, err2 := ParseTimestampTZ(ts.String()); err2 != nil || ts2 != ts {
				t.Fatalf("timestamp round trip failed: %v (%v)", ts2, err2)
			}
		}

		if d, err := ParseDate(s); !sentinelErr(err) {
			t.Fatalf("ParseDate unexpected error: %v", err)
		} else if err == nil {
			if d2, err2 := ParseDate(d.String()); err2 != nil || d2 != d {
				t.Fatalf("date round trip failed: %v (%v)", d2, err2)
			}
		}

		if tod, err := ParseTimeOfDay(s); !sentinelErr(err) {
			t.Fatalf("ParseTimeOfDay unexpected error: %v", err)
		} else if err == nil {
			if tod2, err2 := ParseTimeOfDay(tod.String()); err2 != nil || tod2 != tod {
				t.Fatalf("time round trip failed: %v (%v)", tod2, err2)
			}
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

// FuzzRowV3Projected verifies EncodeRowUnbounded -> DecodeRowIntoProjected
// parity against full DecodeRow across all column types, parentNulls, NULLs,
// and >64 KiB payloads, and ensures hostile bytes with arbitrary projection
// masks only yield sentinel errors.
func FuzzRowV3Projected(f *testing.F) {
	f.Add(uint16(0), uint16(0x03FF), uint8(0), int64(42), "hello", []byte("blob"), []byte(`{"a":1}`), false)
	f.Add(uint16(0x0155), uint16(0x02AA), uint8(3), int64(-7), "", []byte{}, []byte("null"), false)
	// Seed a >64 KiB unbounded row (text + blob > 65535 bytes) to exercise 32-bit
	// var-length offset-table encoding/projection.
	f.Add(
		uint16(0),
		uint16(0x0018),
		uint8(1),
		int64(99),
		strings.Repeat("v", 70_000),
		bytes.Repeat([]byte{0xAB}, 70_000),
		[]byte("[1,2,3]"),
		false,
	)
	// Seed truncated/corrupt bytes path via rawText payload when boolFlag=true.
	f.Add(uint16(0), uint16(0x0007), uint8(0), int64(0), "", []byte{RowFormatV3Tag, 10, 0, 0}, []byte{}, true)

	schema := RowSchema{
		Columns: []TypeID{
			TypeInt, TypeBoolean, TypeDouble, TypeVarchar, TypeBlob,
			TypeJSONB, TypeUUID, TypeTimestampTZ, TypeDate, TypeTime,
		},
		ParentCount: 2,
	}

	f.Fuzz(
		func(t *testing.T, nullMask, projMask uint16, parentMask uint8, iv int64, sv string, bv, rawHint []byte, testRaw bool) {
			project := make([]bool, len(schema.Columns))
			for i := range project {
				project[i] = (projMask & (1 << i)) != 0
			}

			if testRaw {
				if _, _, err := DecodeRowIntoProjected(nil, bv, schema, project); !sentinelErr(err) {
					t.Fatalf("DecodeRowIntoProjected(hostile) unexpected error: %v", err)
				}
				return
			}

			if !utf8.ValidString(sv) {
				return
			}
			jsonPayload := []byte(`{"ok":true}`)
			if _, err := jsonb.Encode(rawHint); err == nil {
				jsonPayload = rawHint
			}
			var u UUID
			binary.LittleEndian.PutUint64(u[:8], uint64(iv))
			ts := TimestampTZ{Nanos: iv * 1_000}
			d := Date{Days: int32(iv)}
			tod := TimeOfDay{Nanos: int64(uint64(iv) % 86_400_000_000_000)}

			fullVals := []any{
				iv,
				(parentMask & 4) != 0,
				float64(iv) * 0.25,
				sv,
				bv,
				jsonPayload,
				u,
				ts,
				d,
				tod,
			}
			for i := range fullVals {
				if (nullMask & (1 << i)) != 0 {
					fullVals[i] = nil
				}
			}
			parentNulls := []bool{(parentMask & 1) != 0, (parentMask & 2) != 0}

			encoded, err := EncodeRowUnbounded(schema, fullVals, parentNulls)
			if err != nil {
				t.Fatalf("EncodeRowUnbounded: %v", err)
			}

			decFull, pnFull, err := DecodeRow(encoded, schema)
			if err != nil {
				t.Fatalf("DecodeRow: %v", err)
			}
			decProj, pnProj, err := DecodeRowIntoProjected(nil, encoded, schema, project)
			if err != nil {
				t.Fatalf("DecodeRowIntoProjected: %v", err)
			}
			if len(pnFull) != len(pnProj) || pnFull[0] != pnProj[0] || pnFull[1] != pnProj[1] {
				t.Fatalf("parentNulls mismatch: full=%v proj=%v", pnFull, pnProj)
			}
			for i := range schema.Columns {
				if !project[i] {
					if decProj[i] != nil {
						t.Fatalf("unprojected col %d non-nil: %#v", i, decProj[i])
					}
					continue
				}
				switch w := decFull[i].(type) {
				case []byte:
					g, ok := decProj[i].([]byte)
					if !ok || !bytes.Equal(w, g) {
						t.Fatalf("projected []byte col %d mismatch", i)
					}
				default:
					if decProj[i] != w {
						t.Fatalf("projected col %d mismatch: got=%#v want=%#v", i, decProj[i], w)
					}
				}
			}

			// Single-byte corruptions on encoded row must still return sentinel or nil, never panic.
			if len(encoded) > 0 {
				corrupt := append([]byte(nil), encoded...)
				corrupt[uint64(iv)%uint64(len(corrupt))] ^= 0xFF
				if _, _, err := DecodeRowIntoProjected(nil, corrupt, schema, project); !sentinelErr(err) {
					t.Fatalf("corrupted DecodeRowIntoProjected unexpected error: %v", err)
				}
			}
		},
	)
}
