package jsonb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

// Tests in this file validate the following requirements:
//
// "3. Type System & Binary Encoding
//  JSON / JSONB: Binary JSONB format (postgreSQL-compatible).
//  No raw JSON storage. Input is validated as valid JSON on INSERT/UPDATE,
//  then converted to a binary JSONB representation (sorted keys, deduplicated,
//  binary tree structure) and stored. Empty JSONB (null) is allowed and distinct
//  from SQL NULL."

// TestJSONB_EncodeRejectsInvalid ensures Encode's single-pass validation
// rejects malformed JSON inputs.
func TestJSONB_EncodeRejectsInvalid(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"foo",
		"{",
		`{"a": 1,}`,
		"[1, 2,]",
		`"unterminated`,
		"undefined",
		// Trailing content after a complete value must also be rejected.
		`{} garbage`,
		"123 456",
		`{"a": 1} trailing`,
		// Strict RFC 7493 parsing rejects duplicate keys and invalid UTF-8.
		`{"a": 1, "a": 2}`,
		"\"\xff\xfe\"",
	}

	for _, s := range invalid {
		if _, err := Encode([]byte(s)); !errors.Is(err, ErrInvalidJSON) {
			t.Errorf("Encode(%q) expected ErrInvalidJSON, got %v", s, err)
		}
	}

	valid := []string{
		"null",
		"  true  ",
		"0",
		"[]",
		"{}",
		`{"a": 1, "b": "two"}`,
		`{"nested": {"array": [null, false]}}`,
	}
	for _, s := range valid {
		if _, err := Encode([]byte(s)); err != nil {
			t.Errorf("Encode(%q) unexpectedly failed: %v", s, err)
		}
	}
}

// TestJSONB_EncodeStrictInputs pins the encoder's strict RFC 7493 parsing:
// two inputs that the historical (lenient) encoder accepted are now rejected,
// because neither can be represented faithfully in the binary payload.
//
//   - duplicate object keys have no single value to store;
//   - invalid UTF-8 cannot be rendered back to JSON (ToJSON rejects it).
func TestJSONB_EncodeStrictInputs(t *testing.T) {
	invalidUTF8 := append([]byte(`{"k":"`), 0xff, 0xfe)
	invalidUTF8 = append(invalidUTF8, '"', '}')

	tests := []struct {
		name string
		raw  []byte
	}{
		{"duplicate keys", []byte(`{"a": 1, "b": 2, "a": 3}`)},
		{"duplicate keys nested", []byte(`{"o": {"x": 1, "x": 2}}`)},
		{"invalid UTF-8 value", invalidUTF8},
		{"invalid UTF-8 key", []byte("{\"\xff\": 1}")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Encode(tc.raw); !errors.Is(err, ErrInvalidJSON) {
				t.Errorf("Encode(%q) expected ErrInvalidJSON, got %v", tc.raw, err)
			}
		})
	}
}

func TestJSONB_RoundTripPrimitives(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		expected   string
		isJSONNull bool
	}{
		{"json null", "null", "null", true},
		{"bool true", "true", "true", false},
		{"bool false", "false", "false", false},
		{"integer zero", "0", "0", false},
		{"positive int", "12345", "12345", false},
		{"negative int", "-987", "-987", false},
		{"floating point", "3.14", "3.14", false},
		{"empty string", `""`, `""`, false},
		{"ascii string", `"hello world"`, `"hello world"`, false},
		{"string with escapes", `"hello\nworld"`, `"hello\nworld"`, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin, err := Encode([]byte(tc.input))
			if err != nil {
				t.Fatalf("Encode failed: %v", err)
			}

			if tc.isJSONNull {
				if len(bin) == 0 || Type(bin[0]) != TypeNull {
					t.Errorf("expected TypeNull binary header")
				}
			} else if len(bin) > 0 && Type(bin[0]) == TypeNull {
				t.Errorf("expected non-null Type header")
			}

			out, err := ToJSON(bin)
			if err != nil {
				t.Fatalf("ToJSON failed: %v", err)
			}

			if string(out) != tc.expected {
				t.Errorf("ToJSON = %q, expected %q", string(out), tc.expected)
			}
		})
	}
}

func TestJSONB_RoundTripContainers(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"empty array", "[]", "[]"},
		{"int array", "[1, 2, 3]", "[1, 2, 3]"},
		{"mixed array", `[1, "two", null, true]`, `[1, "two", null, true]`},
		{"empty object", "{}", "{}"},
		{"single key object", `{"key": "value"}`, `{"key": "value"}`},
		{"sorted keys", `{"z": 1, "a": 2, "m": 3}`, `{"a": 2, "m": 3, "z": 1}`},
		{
			"complex nested",
			`{"users": [{"id": 1, "name": "Alice"}, {"id": 2, "name": "Bob"}], "active": true}`,
			`{"active": true, "users": [{"id": 1, "name": "Alice"}, {"id": 2, "name": "Bob"}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin, err := Encode([]byte(tc.input))
			if err != nil {
				t.Fatalf("Encode failed: %v", err)
			}

			out, err := ToJSON(bin)
			if err != nil {
				t.Fatalf("ToJSON failed: %v", err)
			}

			if string(out) != tc.expected {
				t.Errorf("ToJSON = %q, expected %q", string(out), tc.expected)
			}
		})
	}
}

func TestJSONB_ObjectRandomAccess(t *testing.T) {
	input := `{"title": "Ghala", "version": 1, "beta": false, "meta": {"engine": "lsm"}}`
	bin, err := Encode([]byte(input))
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	// Lookup "title"
	titleVal, err := Get(bin, "title")
	if err != nil {
		t.Fatalf("Get(title) failed: %v", err)
	}
	out, _ := ToJSON(titleVal)
	if string(out) != `"Ghala"` {
		t.Errorf("titleVal = %q, expected %q", string(out), `"Ghala"`)
	}

	// Lookup "version"
	verVal, err := Get(bin, "version")
	if err != nil {
		t.Fatalf("Get(version) failed: %v", err)
	}
	out, _ = ToJSON(verVal)
	if string(out) != "1" {
		t.Errorf("verVal = %q, expected %q", string(out), "1")
	}

	// Lookup nested "meta"
	metaVal, err := Get(bin, "meta")
	if err != nil {
		t.Fatalf("Get(meta) failed: %v", err)
	}
	engineVal, err := Get(metaVal, "engine")
	if err != nil {
		t.Fatalf("Get(meta.engine) failed: %v", err)
	}
	out, _ = ToJSON(engineVal)
	if string(out) != `"lsm"` {
		t.Errorf("engineVal = %q, expected %q", string(out), `"lsm"`)
	}

	// Non-existent key
	_, err = Get(bin, "nonexistent")
	if !errors.Is(err, ErrKeyNotFound) {
		t.Errorf("expected ErrKeyNotFound, got %v", err)
	}

	// Calling Get on non-object
	_, err = Get(titleVal, "field")
	if !errors.Is(err, ErrNotAnObject) {
		t.Errorf("expected ErrNotAnObject, got %v", err)
	}
}

func TestJSONB_ArrayRandomAccess(t *testing.T) {
	input := `["alpha", "beta", "gamma", 42]`
	bin, err := Encode([]byte(input))
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	// Index 0
	val0, err := GetIndex(bin, 0)
	if err != nil {
		t.Fatalf("GetIndex(0) failed: %v", err)
	}
	out, _ := ToJSON(val0)
	if string(out) != `"alpha"` {
		t.Errorf("val0 = %q, expected %q", string(out), `"alpha"`)
	}

	// Index 2
	val2, err := GetIndex(bin, 2)
	if err != nil {
		t.Fatalf("GetIndex(2) failed: %v", err)
	}
	out, _ = ToJSON(val2)
	if string(out) != `"gamma"` {
		t.Errorf("val2 = %q, expected %q", string(out), `"gamma"`)
	}

	// Index 3
	val3, err := GetIndex(bin, 3)
	if err != nil {
		t.Fatalf("GetIndex(3) failed: %v", err)
	}
	out, _ = ToJSON(val3)
	if string(out) != "42" {
		t.Errorf("val3 = %q, expected %q", string(out), "42")
	}

	// Out of bounds
	_, err = GetIndex(bin, -1)
	if !errors.Is(err, ErrIndexOutOfBounds) {
		t.Errorf("expected ErrIndexOutOfBounds for -1, got %v", err)
	}
	_, err = GetIndex(bin, 4)
	if !errors.Is(err, ErrIndexOutOfBounds) {
		t.Errorf("expected ErrIndexOutOfBounds for 4, got %v", err)
	}

	// Calling GetIndex on non-array
	_, err = GetIndex(val0, 0)
	if !errors.Is(err, ErrNotAnArray) {
		t.Errorf("expected ErrNotAnArray, got %v", err)
	}
}

// TestJSONB_RenderEscapingAndSelfReference pins two render-path invariants:
//
//  1. ToJSON must emit JSON-compliant escapes: strconv.Quote's Go escapes
//     (e.g. \x7f) are INVALID JSON, so control characters must be rendered as
//     \u00XX and the rendered form must re-encode.
//  2. Container offsets pointing into their own header (offset < payloadStart)
//     would recurse infinitely in the render path; such payloads must be
//     rejected with ErrInvalidJSONB.
func TestJSONB_RenderEscapingAndSelfReference(t *testing.T) {
	// 1. Control characters in keys and values escape as \uXXXX.
	bin, err := Encode([]byte(`{"\u007f": "line\nbreak"}`))
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}
	rendered, err := ToJSON(bin)
	if err != nil {
		t.Fatalf("ToJSON failed: %v", err)
	}
	if !strings.Contains(string(rendered), `\u007f`) {
		t.Errorf("expected \\u007f escape in rendered output, got %q", rendered)
	}
	if strings.Contains(string(rendered), "\\x") {
		t.Errorf("rendered output contains invalid JSON \\x escape: %q", rendered)
	}

	// Rendered output must be re-encodable (the exact fuzz finding).
	if _, err := Encode(rendered); err != nil {
		t.Fatalf("re-encode of rendered JSON failed: %v (rendered: %q)", err, rendered)
	}

	// 2. Self-referential array: element offset 0 points at the container's own
	// header, which would recurse infinitely in the render path.
	hostileArr := []byte{
		0x05,                   // TypeArray
		0x40, 0x00, 0x00, 0x00, // totalLen = 64
		0x02, 0x00, 0x00, 0x00, // elemCount = 2
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // elem[0]: off 0, len 0 (header overlap)
		0x00, 0x00, 0x00, 0x00, 0x1f, 0x00, 0x00, 0x00, // elem[1]: off 0, len 31 (header overlap, cycle)
	}
	hostileArr = append(hostileArr, make([]byte, 39)...)
	if _, err := ToJSON(hostileArr); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB for self-referential array, got %v", err)
	}

	// Self-referential object: key/value offsets into the header.
	hostileObj := []byte{
		0x06,                   // TypeObject
		0x28, 0x00, 0x00, 0x00, // totalLen = 40
		0x01, 0x00, 0x00, 0x00, // numPairs = 1
		0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, // key off 0, len 1
		0x00, 0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, // val off 0, len 2
	}
	hostileObj = append(hostileObj, make([]byte, 15)...)
	if _, err := ToJSON(hostileObj); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB for self-referential object, got %v", err)
	}

	// 3. 64-bit integer precision preservation beyond float64's 2^53 boundary.
	for _, raw := range []string{
		`9007199254740993`,
		`9223372036854775807`,
		`-9223372036854775808`,
	} {
		bin, err := Encode([]byte(raw))
		if err != nil {
			t.Fatalf("Encode(%s): %v", raw, err)
		}
		if Type(bin[0]) != TypeInt64 {
			t.Fatalf("Encode(%s) tag = %v, want TypeInt64", raw, Type(bin[0]))
		}
		got, err := ToJSON(bin)
		if err != nil {
			t.Fatalf("ToJSON(%s): %v", raw, err)
		}
		if string(got) != raw {
			t.Fatalf("ToJSON(%s) = %q, want %q", raw, got, raw)
		}
	}

	// 4. Payload exceeding legacy 64 KiB uint16 limit round-trips.
	bigStr := strings.Repeat("z", 70000)
	bigJSON := `{"big": "` + bigStr + `"}`
	bigBin, err := Encode([]byte(bigJSON))
	if err != nil {
		t.Fatalf("Encode >64KiB JSONB: %v", err)
	}
	gotVal, err := Get(bigBin, "big")
	if err != nil {
		t.Fatalf("Get(>64KiB): %v", err)
	}
	renderedBig, err := ToJSON(gotVal)
	if err != nil {
		t.Fatalf("ToJSON(>64KiB): %v", err)
	}
	if string(renderedBig) != `"`+bigStr+`"` {
		t.Fatalf("rendered >64KiB string length = %d, want %d", len(renderedBig), len(bigStr)+2)
	}

	// Accessors must also reject header-overlapping, out-of-bounds, and zero-length offsets.
	if _, err := Get(hostileObj, "x"); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from Get, got %v", err)
	}
	if _, err := GetIndex(hostileArr, 1); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from GetIndex, got %v", err)
	}
	if _, err := GetIndex(hostileArr, 0); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from GetIndex(len=0), got %v", err)
	}
	// Valid header length with key matched but valLen == 0 and valOff OOB.
	zeroValObj := make([]byte, 26)
	zeroValObj[0] = byte(TypeObject)
	binary.LittleEndian.PutUint32(zeroValObj[1:5], uint32(len(zeroValObj)))
	binary.LittleEndian.PutUint32(zeroValObj[5:9], 1)
	binary.LittleEndian.PutUint32(zeroValObj[9:13], 25)
	binary.LittleEndian.PutUint32(zeroValObj[13:17], 1)
	binary.LittleEndian.PutUint32(zeroValObj[17:21], 25)
	binary.LittleEndian.PutUint32(zeroValObj[21:25], 0)
	zeroValObj[25] = 'x'
	if _, err := Get(zeroValObj, "x"); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from Get(valLen=0), got %v", err)
	}
	binary.LittleEndian.PutUint32(zeroValObj[17:21], 99)
	binary.LittleEndian.PutUint32(zeroValObj[21:25], 1)
	if _, err := Get(zeroValObj, "x"); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from Get(valOff OOB), got %v", err)
	}
	zeroLenArr := make([]byte, 18)
	zeroLenArr[0] = byte(TypeArray)
	binary.LittleEndian.PutUint32(zeroLenArr[1:5], uint32(len(zeroLenArr)))
	binary.LittleEndian.PutUint32(zeroLenArr[5:9], 1)
	binary.LittleEndian.PutUint32(zeroLenArr[9:13], 17)
	binary.LittleEndian.PutUint32(zeroLenArr[13:17], 0)
	if _, err := GetIndex(zeroLenArr, 0); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from GetIndex(elemLen=0), got %v", err)
	}
	binary.LittleEndian.PutUint32(zeroLenArr[9:13], 99)
	binary.LittleEndian.PutUint32(zeroLenArr[13:17], 1)
	if _, err := GetIndex(zeroLenArr, 0); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from GetIndex(elemOff OOB), got %v", err)
	}
}

func TestJSONB_TruncatedBuffers(t *testing.T) {
	raw := `{"key": "value", "arr": [1, 2]}`
	bin, err := Encode([]byte(raw))
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	for i := range bin {
		truncated := make([]byte, i)
		copy(truncated, bin[:i])

		_, err := ToJSON(truncated)
		if err == nil {
			t.Errorf("ToJSON size %d: expected error, got nil", i)
		}

		_, err = Get(truncated, "key")
		if err == nil {
			t.Errorf("Get size %d: expected error, got nil", i)
		}

		_, err = GetIndex(truncated, 0)
		if err == nil {
			t.Errorf("GetIndex size %d: expected error, got nil", i)
		}
	}
}

func TestToJSONString_AllocsAndUTF8(t *testing.T) {
	raw := `{"a": [1, 2.5, true, false, null, "héllo\n\t\"\\", 9223372036854775807], "b": "\u001f\u007f"}`
	bin, err := Encode([]byte(raw))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	wantBytes, err := ToJSON(bin)
	if err != nil {
		t.Fatalf("ToJSON: %v", err)
	}
	gotStr, err := ToJSONString(bin)
	if err != nil {
		t.Fatalf("ToJSONString: %v", err)
	}
	if gotStr != string(wantBytes) {
		t.Fatalf("ToJSONString = %q, want %q", gotStr, string(wantBytes))
	}

	// Corrupt a UTF-8 byte inside the encoded string payload.
	bad := []byte{byte(TypeString), 2, 0, 0, 0, 'a', 0xff}
	if _, err := ToJSONString(bad); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("invalid UTF-8 ToJSONString err = %v, want ErrInvalidUTF8", err)
	}

	// Build a ~72 KiB document with many keys/numbers/arrays and verify low allocations.
	var doc strings.Builder
	doc.WriteString(`{"items":[`)
	for i := range 1200 {
		if i > 0 {
			doc.WriteByte(',')
		}
		doc.WriteString(`{"id":`)
		doc.WriteString(strings.Repeat("1", 1))
		doc.WriteString(`,"k":"value-0123456789abcdef0123456789abcdef","ok":true,"f":1.25}`)
	}
	doc.WriteString(`]}`)
	bigBin, err := Encode([]byte(doc.String()))
	if err != nil {
		t.Fatalf("Encode big doc: %v", err)
	}
	allocs := testing.AllocsPerRun(20, func() {
		s, err := ToJSONString(bigBin)
		if err != nil || len(s) == 0 {
			t.Fatalf("ToJSONString failed: %v", err)
		}
	})
	if allocs > 5 {
		t.Fatalf("ToJSONString(bigDoc) allocs = %.1f, want <= 5", allocs)
	}
}

func TestAppendJSON_ParityAndReuse(t *testing.T) {
	docs := []string{
		`null`,
		`true`,
		`false`,
		`0`,
		`-42`,
		`3.125`,
		`"hello\n\"world\"\t\u0001"`,
		`"café 🚀 日本語"`,
		`[1, true, null, "x", {"b": 2, "a": [false, "y"]}]`,
		`{"z": "\b\f\r", "a": {"nested": [1, 2, 3]}, "empty": {}}`,
	}

	var buf []byte
	for _, doc := range docs {
		bin, err := Encode([]byte(doc))
		if err != nil {
			t.Fatalf("Encode(%s): %v", doc, err)
		}
		want, err := ToJSONString(bin)
		if err != nil {
			t.Fatalf("ToJSONString(%s): %v", doc, err)
		}
		got, err := AppendJSON(buf[:0], bin)
		if err != nil {
			t.Fatalf("AppendJSON(%s): %v", doc, err)
		}
		buf = got
		if string(got) != want {
			t.Fatalf("AppendJSON(%s) = %q, want %q", doc, got, want)
		}
	}

	// Verify prefix preservation on both success and error.
	smallBin, err := Encode([]byte(`{"ok":true}`))
	if err != nil {
		t.Fatalf("Encode small: %v", err)
	}
	prefixed := []byte("prefix:")
	out, err := AppendJSON(prefixed, smallBin)
	if err != nil || string(out) != `prefix:{"ok": true}` {
		t.Fatalf("AppendJSON with prefix = (%q, %v), want (%q, nil)", out, err, `prefix:{"ok": true}`)
	}

	bad := []byte{byte(TypeString), 1, 0, 0, 0, 0xff}
	errOut, err := AppendJSON(prefixed, bad)
	if !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("AppendJSON invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}
	if string(errOut) != "prefix:" {
		t.Fatalf("AppendJSON error modified prefix: got %q, want %q", errOut, "prefix:")
	}

	// Verify buffer reuse allocates zero buffer expansions after warmup on large docs.
	var big strings.Builder
	big.WriteString(`{"items":[`)
	for i := range 1200 {
		if i > 0 {
			big.WriteByte(',')
		}
		big.WriteString(`{"id":1,"k":"value-0123456789abcdef0123456789abcdef","ok":true,"f":1.25}`)
	}
	big.WriteString(`]}`)
	bigBin, err := Encode([]byte(big.String()))
	if err != nil {
		t.Fatalf("Encode big doc: %v", err)
	}
	reused, err := AppendJSON(make([]byte, 0, 256), bigBin)
	if err != nil {
		t.Fatalf("AppendJSON warmup: %v", err)
	}
	allocs := testing.AllocsPerRun(20, func() {
		var err error
		reused, err = AppendJSON(reused[:0], bigBin)
		if err != nil || len(reused) == 0 {
			t.Fatalf("AppendJSON reuse failed: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("AppendJSON(reused[:0], bigBin) allocs = %.1f, want 0", allocs)
	}
}

func TestGetPathAndDecodeScalar(t *testing.T) {
	doc := []byte(`{
		"kind": "large",
		"count": 42,
		"ratio": 1.25,
		"ok": true,
		"none": null,
		"meta": {"tags": ["a", "b"]},
		"items": [
			{"id": 10, "val": "first"},
			{"id": 20, "val": "second"}
		]
	}`)
	bin, err := Encode(doc)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	cases := []struct {
		path string
		want any
	}{
		{"$.kind", "large"},
		{"kind", "large"},
		{"$.count", int64(42)},
		{"$.ratio", float64(1.25)},
		{"$.ok", true},
		{"$.none", nil},
		{"$.meta.tags[1]", "b"},
		{"$.items[1].val", "second"},
		{"items[0].id", int64(10)},
		{"$.missing", nil},
		{"$.items[99].val", nil},
		{"$.kind.nested", nil},
		{"$.meta[0]", nil},
	}
	for _, tc := range cases {
		leaf, gerr := GetPath(bin, tc.path)
		if gerr != nil {
			t.Fatalf("GetPath(%q): %v", tc.path, gerr)
		}
		got, derr := DecodeScalar(leaf)
		if derr != nil {
			t.Fatalf("DecodeScalar(%q): %v", tc.path, derr)
		}
		if got != tc.want {
			t.Fatalf("path %q = %#v (%T), want %#v (%T)", tc.path, got, got, tc.want, tc.want)
		}
	}

	nested, err := GetPath(bin, "$.meta.tags")
	if err != nil {
		t.Fatalf("GetPath(nested array): %v", err)
	}
	nestedScalar, err := DecodeScalar(nested)
	if err != nil {
		t.Fatalf("DecodeScalar(nested array): %v", err)
	}
	if nestedScalar != `["a", "b"]` {
		t.Fatalf("nested array decoded = %v, want %q", nestedScalar, `["a", "b"]`)
	}

	for _, bad := range []string{"", "$.", "$foo", "a..b", "a.", "items[]", "items[abc]", "items[0]x"} {
		if _, err := GetPath(bin, bad); !errors.Is(err, ErrInvalidJSONPath) {
			t.Fatalf("GetPath(%q) = %v, want ErrInvalidJSONPath", bad, err)
		}
	}
}

func TestJSONPath_UnifiedParserParityOverflowAndAllocs(t *testing.T) {
	step, rest, err := nextPathStep("items[12].val")
	if err != nil || step.isIndex || step.key != "items" || rest != "[12].val" {
		t.Fatalf("nextPathStep(\"items[12].val\") = (%+v, %q, %v)", step, rest, err)
	}
	step, rest, err = nextPathStep(rest)
	if err != nil || !step.isIndex || step.index != 12 || rest != "val" {
		t.Fatalf("nextPathStep(\"[12].val\") = (%+v, %q, %v)", step, rest, err)
	}

	bin, err := Encode([]byte(`{"a":[10,20],"missing":{"x":1},"none":null}`))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	maxValid := fmt.Sprintf("$[%d]", math.MaxInt)
	maxNested := fmt.Sprintf("$.a[%d]", math.MaxInt)
	for _, validNil := range []string{maxValid, maxNested} {
		cp, cerr := CompilePath(validNil)
		if cerr != nil {
			t.Fatalf("CompilePath(%q) error = %v", validNil, cerr)
		}
		gotC, gerr := GetCompiledPath(bin, cp)
		gotP, perr := GetPath(bin, validNil)
		if gerr != nil || perr != nil || gotC != nil || gotP != nil {
			t.Fatalf(
				"MaxInt path %q mismatch: compiled=(%v,%v) getpath=(%v,%v)",
				validNil, gotC, gerr, gotP, perr,
			)
		}
	}

	invalidCases := []string{
		"$[99999999999999999999999]",
		"$.a[9223372036854775808]",
		"$.missing[abc]",
		"$.missing[99999999999999999999999]",
		"$.missing.",
		"a[0]b",
		"$.none[0].",
		".a",
	}
	nullBin, err := Encode([]byte(`null`))
	if err != nil {
		t.Fatalf("Encode null: %v", err)
	}
	for _, bad := range invalidCases {
		if _, err := CompilePath(bad); !errors.Is(err, ErrInvalidJSONPath) {
			t.Fatalf("CompilePath(%q) = %v, want ErrInvalidJSONPath", bad, err)
		}
		for _, payload := range [][]byte{bin, nullBin, nil} {
			if _, err := GetPath(payload, bad); !errors.Is(err, ErrInvalidJSONPath) {
				t.Fatalf("GetPath(len=%d, %q) = %v, want ErrInvalidJSONPath", len(payload), bad, err)
			}
		}
	}

	cp, err := CompilePath("$.a[1]")
	if err != nil {
		t.Fatalf("CompilePath: %v", err)
	}
	var sink []byte
	allocsCompiled := testing.AllocsPerRun(100, func() {
		v, gerr := GetCompiledPath(bin, cp)
		if gerr != nil {
			t.Fatal(gerr)
		}
		sink = v
	})
	if allocsCompiled != 0 {
		t.Fatalf("GetCompiledPath allocs = %v, want 0", allocsCompiled)
	}
	allocsDirect := testing.AllocsPerRun(100, func() {
		v, gerr := GetPath(bin, "$.a[1]")
		if gerr != nil {
			t.Fatal(gerr)
		}
		sink = v
	})
	if allocsDirect != 0 {
		t.Fatalf("GetPath allocs = %v, want 0", allocsDirect)
	}
	if !bytes.Equal(sink, []byte{byte(TypeInt64), 20, 0, 0, 0, 0, 0, 0, 0}) {
		t.Fatalf("unexpected decoded scalar raw bytes: %x", sink)
	}
}

func TestJSONB_WireValidationUnification(t *testing.T) {
	// 1. Trailing bytes rejected on scalars and containers across Get, GetIndex, DecodeScalar, ToJSON.
	nullWithTrailing := []byte{byte(TypeNull), 0xff}
	if _, err := DecodeScalar(nullWithTrailing); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("DecodeScalar(null+trailing) = %v, want ErrInvalidJSONB", err)
	}
	if _, err := ToJSON(nullWithTrailing); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("ToJSON(null+trailing) = %v, want ErrInvalidJSONB", err)
	}

	validArr, err := Encode([]byte(`[1, 2]`))
	if err != nil {
		t.Fatalf("Encode array: %v", err)
	}
	arrTrailing := append(append([]byte(nil), validArr...), 0x00)
	if _, err := GetIndex(arrTrailing, 0); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("GetIndex(arr+trailing) = %v, want ErrInvalidJSONB", err)
	}
	if _, err := ToJSON(arrTrailing); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("ToJSON(arr+trailing) = %v, want ErrInvalidJSONB", err)
	}

	validObj, err := Encode([]byte(`{"a": 1}`))
	if err != nil {
		t.Fatalf("Encode object: %v", err)
	}
	objTrailing := append(append([]byte(nil), validObj...), 0x00)
	if _, err := Get(objTrailing, "a"); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("Get(obj+trailing) = %v, want ErrInvalidJSONB", err)
	}
	if _, err := ToJSON(objTrailing); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("ToJSON(obj+trailing) = %v, want ErrInvalidJSONB", err)
	}

	// 2. MaxVarLength enforced on DecodeScalar, ToJSON, and Validate paths.
	bigStr := make([]byte, 5+MaxVarLength+1)
	bigStr[0] = byte(TypeString)
	binary.LittleEndian.PutUint32(bigStr[1:5], MaxVarLength+1)
	if _, err := DecodeScalar(bigStr); !errors.Is(err, ErrVarLengthTooLarge) {
		t.Fatalf("DecodeScalar(oversized string) = %v, want ErrVarLengthTooLarge", err)
	}
	if _, err := ToJSON(bigStr); !errors.Is(err, ErrVarLengthTooLarge) {
		t.Fatalf("ToJSON(oversized string) = %v, want ErrVarLengthTooLarge", err)
	}

	// 3. Invalid UTF-8 string rejected by DecodeScalar as ErrInvalidJSONB + ErrInvalidUTF8.
	badUTF8Str := []byte{byte(TypeString), 1, 0, 0, 0, 0xff}
	if _, err := DecodeScalar(badUTF8Str); !errors.Is(err, ErrInvalidJSONB) || !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("DecodeScalar(invalid utf8) = %v, want ErrInvalidJSONB + ErrInvalidUTF8", err)
	}
	if _, err := ToJSON(badUTF8Str); !errors.Is(err, ErrInvalidJSONB) || !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("ToJSON(invalid utf8) = %v, want ErrInvalidJSONB + ErrInvalidUTF8", err)
	}

	// 4. Overlapping spans even when usedBytes <= payloadBudget must fail ToJSON.
	overlapArr := make([]byte, 9+16+4)
	overlapArr[0] = byte(TypeArray)
	binary.LittleEndian.PutUint32(overlapArr[1:5], uint32(len(overlapArr)))
	binary.LittleEndian.PutUint32(overlapArr[5:9], 2)
	binary.LittleEndian.PutUint32(overlapArr[9:13], 25)
	binary.LittleEndian.PutUint32(overlapArr[13:17], 1)
	binary.LittleEndian.PutUint32(overlapArr[17:21], 25)
	binary.LittleEndian.PutUint32(overlapArr[21:25], 1)
	overlapArr[25] = byte(TypeNull)
	if _, err := ToJSON(overlapArr); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("ToJSON(overlapping array) = %v, want ErrInvalidJSONB", err)
	}

	// 5. Unsorted and duplicate object keys must fail ToJSON.
	unsortedObj := make([]byte, 9+32+4)
	unsortedObj[0] = byte(TypeObject)
	binary.LittleEndian.PutUint32(unsortedObj[1:5], uint32(len(unsortedObj)))
	binary.LittleEndian.PutUint32(unsortedObj[5:9], 2)
	binary.LittleEndian.PutUint32(unsortedObj[9:13], 41)
	binary.LittleEndian.PutUint32(unsortedObj[13:17], 1)
	binary.LittleEndian.PutUint32(unsortedObj[17:21], 42)
	binary.LittleEndian.PutUint32(unsortedObj[21:25], 1)
	binary.LittleEndian.PutUint32(unsortedObj[25:29], 43)
	binary.LittleEndian.PutUint32(unsortedObj[29:33], 1)
	binary.LittleEndian.PutUint32(unsortedObj[33:37], 44)
	binary.LittleEndian.PutUint32(unsortedObj[37:41], 1)
	unsortedObj[41] = 'b'
	unsortedObj[42] = byte(TypeNull)
	unsortedObj[43] = 'a'
	unsortedObj[44] = byte(TypeNull)
	if _, err := ToJSON(unsortedObj); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("ToJSON(unsorted keys) = %v, want ErrInvalidJSONB", err)
	}

	dupObj := append([]byte(nil), unsortedObj...)
	dupObj[41] = 'a'
	if _, err := ToJSON(dupObj); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("ToJSON(duplicate keys) = %v, want ErrInvalidJSONB", err)
	}

	// 6. Valid out-of-order object (including empty key kLen==0) passes Validate and ToJSON.
	unorderedValid := make([]byte, 9+32+4)
	unorderedValid[0] = byte(TypeObject)
	binary.LittleEndian.PutUint32(unorderedValid[1:5], uint32(len(unorderedValid)))
	binary.LittleEndian.PutUint32(unorderedValid[5:9], 2)
	// pair[0]: key="" (off=41, len=0), val=null (off=43, len=1)
	binary.LittleEndian.PutUint32(unorderedValid[9:13], 41)
	binary.LittleEndian.PutUint32(unorderedValid[13:17], 0)
	binary.LittleEndian.PutUint32(unorderedValid[17:21], 43)
	binary.LittleEndian.PutUint32(unorderedValid[21:25], 1)
	// pair[1]: key="a" (off=42, len=1), val=true (off=41, len=1)
	binary.LittleEndian.PutUint32(unorderedValid[25:29], 42)
	binary.LittleEndian.PutUint32(unorderedValid[29:33], 1)
	binary.LittleEndian.PutUint32(unorderedValid[33:37], 41)
	binary.LittleEndian.PutUint32(unorderedValid[37:41], 1)
	unorderedValid[41] = byte(TypeTrue)
	unorderedValid[42] = 'a'
	unorderedValid[43] = byte(TypeNull)
	if err := Validate(unorderedValid); err != nil {
		t.Fatalf("Validate(unorderedValid) = %v, want nil", err)
	}
	if got, err := ToJSONString(unorderedValid); err != nil || got != `{"": null, "a": true}` {
		t.Fatalf("ToJSONString(unorderedValid) = (%q, %v), want ({\"\": null, \"a\": true}, nil)", got, err)
	}

	// 7. Overlapping object spans with padding (usedBytes <= payloadBudget) must fail Validate & ToJSON.
	overlapObjPadded := make([]byte, 9+32+8)
	overlapObjPadded[0] = byte(TypeObject)
	binary.LittleEndian.PutUint32(overlapObjPadded[1:5], uint32(len(overlapObjPadded)))
	binary.LittleEndian.PutUint32(overlapObjPadded[5:9], 2)
	// pair[0]: key="a" (41,1), val=null (42,1)
	binary.LittleEndian.PutUint32(overlapObjPadded[9:13], 41)
	binary.LittleEndian.PutUint32(overlapObjPadded[13:17], 1)
	binary.LittleEndian.PutUint32(overlapObjPadded[17:21], 42)
	binary.LittleEndian.PutUint32(overlapObjPadded[21:25], 1)
	// pair[1]: key="b" (43,1), val overlaps pair[0].val at (42,1)
	binary.LittleEndian.PutUint32(overlapObjPadded[25:29], 43)
	binary.LittleEndian.PutUint32(overlapObjPadded[29:33], 1)
	binary.LittleEndian.PutUint32(overlapObjPadded[33:37], 42)
	binary.LittleEndian.PutUint32(overlapObjPadded[37:41], 1)
	overlapObjPadded[41] = 'a'
	overlapObjPadded[42] = byte(TypeNull)
	overlapObjPadded[43] = 'b'
	if err := Validate(overlapObjPadded); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("Validate(padded overlapping object) = %v, want ErrInvalidJSONB", err)
	}
	if _, err := ToJSON(overlapObjPadded); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("ToJSON(padded overlapping object) = %v, want ErrInvalidJSONB", err)
	}

	// 8. Truncated wire errors wrap both ErrInvalidJSONB and ErrBufferTooSmall.
	for name, call := range map[string]func() error{
		"Get(empty)":             func() error { _, err := Get(nil, "a"); return err },
		"GetIndex(empty)":        func() error { _, err := GetIndex(nil, 0); return err },
		"StringBytes(short)":     func() error { _, err := StringBytes([]byte{byte(TypeString), 1}); return err },
		"AppendJSON(empty)":      func() error { _, err := AppendJSON(nil, nil); return err },
		"ValidateRootO1(empty)":  func() error { return ValidateRootO1(nil) },
		"ValidateRootO1(int64)":  func() error { return ValidateRootO1([]byte{byte(TypeInt64), 1}) },
		"ValidateRootO1(string)": func() error { return ValidateRootO1([]byte{byte(TypeString), 5, 0, 0, 0, 'a'}) },
	} {
		err := call()
		if !errors.Is(err, ErrBufferTooSmall) || !errors.Is(err, ErrInvalidJSONB) {
			t.Fatalf("%s = %v, want ErrInvalidJSONB + ErrBufferTooSmall", name, err)
		}
	}

	// 9. AppendJSON rejects oversized invalid root before growing dst.
	oversizedInvalid := make([]byte, MaxVarLength+1)
	oversizedInvalid[0] = byte(TypeNull)
	var prealloc [4]byte
	out, err := AppendJSON(prealloc[:0], oversizedInvalid)
	if !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("AppendJSON(oversized TypeNull) = %v, want ErrInvalidJSONB", err)
	}
	if cap(out) != cap(prealloc) {
		t.Fatalf("AppendJSON(oversized TypeNull) grew dst cap from %d to %d before validation", cap(prealloc), cap(out))
	}
	containerProbe := make([]byte, 512)
	containerProbe[0] = byte(TypeObject)
	if got := estimateJSONSize(containerProbe); got != 512-512/4+64 {
		t.Fatalf("estimateJSONSize(512 obj) = %d, want %d", got, 512-512/4+64)
	}

	// 10. Encode rejects oversized object and array containers with ErrVarLengthTooLarge.
	chunk := strings.Repeat("x", 2*1024*1024)
	var bigArrJSON strings.Builder
	bigArrJSON.WriteByte('[')
	var bigObjJSON strings.Builder
	bigObjJSON.WriteByte('{')
	for i := range 9 {
		if i > 0 {
			bigArrJSON.WriteByte(',')
			bigObjJSON.WriteByte(',')
		}
		bigArrJSON.WriteByte('"')
		bigArrJSON.WriteString(chunk)
		bigArrJSON.WriteByte('"')
		bigObjJSON.WriteByte('"')
		bigObjJSON.WriteByte(byte('a' + i))
		bigObjJSON.WriteString(`":"`)
		bigObjJSON.WriteString(chunk)
		bigObjJSON.WriteByte('"')
	}
	bigArrJSON.WriteByte(']')
	bigObjJSON.WriteByte('}')
	if _, err := Encode([]byte(bigArrJSON.String())); !errors.Is(err, ErrVarLengthTooLarge) {
		t.Fatalf("Encode(oversized array) = %v, want ErrVarLengthTooLarge", err)
	}
	if _, err := Encode([]byte(bigObjJSON.String())); !errors.Is(err, ErrVarLengthTooLarge) {
		t.Fatalf("Encode(oversized object) = %v, want ErrVarLengthTooLarge", err)
	}
}
