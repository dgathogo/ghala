package encoding

import (
	"errors"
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

func TestJSONB_ValidateJSON(t *testing.T) {
	valid := []string{
		"null",
		"true",
		"false",
		"0",
		"-42",
		"3.14159",
		`"hello world"`,
		"[]",
		"[1, 2, 3]",
		"{}",
		`{"a": 1, "b": "two"}`,
		`{"nested": {"array": [null, false]}}`,
	}

	for _, s := range valid {
		if err := ValidateJSON([]byte(s)); err != nil {
			t.Errorf("ValidateJSON(%q) failed: %v", s, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"foo",
		"{",
		`{"a": 1,}`,
		"[1, 2,]",
		`"unterminated`,
		"undefined",
	}

	for _, s := range invalid {
		if err := ValidateJSON([]byte(s)); !errors.Is(err, ErrInvalidJSON) {
			t.Errorf("ValidateJSON(%q) expected ErrInvalidJSON, got %v", s, err)
		}
	}
}

// TestJSONB_EncodeRejectsInvalid ensures EncodeJSONB's single-pass validation
// rejects the same malformed inputs as ValidateJSON (no separate pre-parse).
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
	}

	for _, s := range invalid {
		if _, err := EncodeJSONB([]byte(s)); !errors.Is(err, ErrInvalidJSON) {
			t.Errorf("EncodeJSONB(%q) expected ErrInvalidJSON, got %v", s, err)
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
		if _, err := EncodeJSONB([]byte(s)); err != nil {
			t.Errorf("EncodeJSONB(%q) unexpectedly failed: %v", s, err)
		}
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
			bin, err := EncodeJSONB([]byte(tc.input))
			if err != nil {
				t.Fatalf("EncodeJSONB failed: %v", err)
			}

			if tc.isJSONNull {
				if !JSONBIsNull(bin) {
					t.Errorf("expected JSONBIsNull to be true")
				}
			} else {
				if JSONBIsNull(bin) {
					t.Errorf("expected JSONBIsNull to be false")
				}
			}

			out, err := JSONBToJSON(bin)
			if err != nil {
				t.Fatalf("JSONBToJSON failed: %v", err)
			}

			if string(out) != tc.expected {
				t.Errorf("JSONBToJSON = %q, expected %q", string(out), tc.expected)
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
		{"deduplicated keys", `{"a": 1, "b": 2, "a": 3}`, `{"a": 3, "b": 2}`},
		{
			"complex nested",
			`{"users": [{"id": 1, "name": "Alice"}, {"id": 2, "name": "Bob"}], "active": true}`,
			`{"active": true, "users": [{"id": 1, "name": "Alice"}, {"id": 2, "name": "Bob"}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin, err := EncodeJSONB([]byte(tc.input))
			if err != nil {
				t.Fatalf("EncodeJSONB failed: %v", err)
			}

			out, err := JSONBToJSON(bin)
			if err != nil {
				t.Fatalf("JSONBToJSON failed: %v", err)
			}

			if string(out) != tc.expected {
				t.Errorf("JSONBToJSON = %q, expected %q", string(out), tc.expected)
			}
		})
	}
}

func TestJSONB_ObjectRandomAccess(t *testing.T) {
	input := `{"title": "ZenithDB", "version": 1, "beta": false, "meta": {"engine": "lsm"}}`
	bin, err := EncodeJSONB([]byte(input))
	if err != nil {
		t.Fatalf("EncodeJSONB failed: %v", err)
	}

	// Lookup "title"
	titleVal, err := JSONBGet(bin, "title")
	if err != nil {
		t.Fatalf("JSONBGet(title) failed: %v", err)
	}
	out, _ := JSONBToJSON(titleVal)
	if string(out) != `"ZenithDB"` {
		t.Errorf("titleVal = %q, expected %q", string(out), `"ZenithDB"`)
	}

	// Lookup "version"
	verVal, err := JSONBGet(bin, "version")
	if err != nil {
		t.Fatalf("JSONBGet(version) failed: %v", err)
	}
	out, _ = JSONBToJSON(verVal)
	if string(out) != "1" {
		t.Errorf("verVal = %q, expected %q", string(out), "1")
	}

	// Lookup nested "meta"
	metaVal, err := JSONBGet(bin, "meta")
	if err != nil {
		t.Fatalf("JSONBGet(meta) failed: %v", err)
	}
	engineVal, err := JSONBGet(metaVal, "engine")
	if err != nil {
		t.Fatalf("JSONBGet(meta.engine) failed: %v", err)
	}
	out, _ = JSONBToJSON(engineVal)
	if string(out) != `"lsm"` {
		t.Errorf("engineVal = %q, expected %q", string(out), `"lsm"`)
	}

	// Non-existent key
	_, err = JSONBGet(bin, "nonexistent")
	if !errors.Is(err, ErrJSONBKeyNotFound) {
		t.Errorf("expected ErrJSONBKeyNotFound, got %v", err)
	}

	// Calling JSONBGet on non-object
	_, err = JSONBGet(titleVal, "field")
	if !errors.Is(err, ErrJSONBNotAnObject) {
		t.Errorf("expected ErrJSONBNotAnObject, got %v", err)
	}
}

func TestJSONB_ArrayRandomAccess(t *testing.T) {
	input := `["alpha", "beta", "gamma", 42]`
	bin, err := EncodeJSONB([]byte(input))
	if err != nil {
		t.Fatalf("EncodeJSONB failed: %v", err)
	}

	// Index 0
	val0, err := JSONBGetIndex(bin, 0)
	if err != nil {
		t.Fatalf("JSONBGetIndex(0) failed: %v", err)
	}
	out, _ := JSONBToJSON(val0)
	if string(out) != `"alpha"` {
		t.Errorf("val0 = %q, expected %q", string(out), `"alpha"`)
	}

	// Index 2
	val2, err := JSONBGetIndex(bin, 2)
	if err != nil {
		t.Fatalf("JSONBGetIndex(2) failed: %v", err)
	}
	out, _ = JSONBToJSON(val2)
	if string(out) != `"gamma"` {
		t.Errorf("val2 = %q, expected %q", string(out), `"gamma"`)
	}

	// Index 3
	val3, err := JSONBGetIndex(bin, 3)
	if err != nil {
		t.Fatalf("JSONBGetIndex(3) failed: %v", err)
	}
	out, _ = JSONBToJSON(val3)
	if string(out) != "42" {
		t.Errorf("val3 = %q, expected %q", string(out), "42")
	}

	// Out of bounds
	_, err = JSONBGetIndex(bin, -1)
	if !errors.Is(err, ErrJSONBIndexOutOfBounds) {
		t.Errorf("expected ErrJSONBIndexOutOfBounds for -1, got %v", err)
	}
	_, err = JSONBGetIndex(bin, 4)
	if !errors.Is(err, ErrJSONBIndexOutOfBounds) {
		t.Errorf("expected ErrJSONBIndexOutOfBounds for 4, got %v", err)
	}

	// Calling JSONBGetIndex on non-array
	_, err = JSONBGetIndex(val0, 0)
	if !errors.Is(err, ErrJSONBNotAnArray) {
		t.Errorf("expected ErrJSONBNotAnArray, got %v", err)
	}
}

func TestJSONB_ColumnFormatRoundTrip(t *testing.T) {
	raw := `{"status": "ok", "code": 200}`
	dst := make([]byte, 256)

	written, err := EncodeJSONBColumn(dst, []byte(raw))
	if err != nil {
		t.Fatalf("EncodeJSONBColumn failed: %v", err)
	}

	bin, consumed, err := DecodeJSONBColumn(dst[:written])
	if err != nil {
		t.Fatalf("DecodeJSONBColumn failed: %v", err)
	}
	if consumed != written {
		t.Errorf("consumed = %d, written = %d", consumed, written)
	}

	jsonOut, err := JSONBToJSON(bin)
	if err != nil {
		t.Fatalf("JSONBToJSON failed: %v", err)
	}
	expected := `{"code": 200, "status": "ok"}`
	if string(jsonOut) != expected {
		t.Errorf("jsonOut = %q, expected %q", string(jsonOut), expected)
	}
}

// TestJSONB_RenderEscapingAndSelfReference locks in two fuzz findings:
//
//  1. JSONBToJSON must emit JSON-compliant escapes: strconv.Quote's Go escapes
//     (e.g. \x7f) are INVALID JSON, so control characters must be rendered as
//     \u00XX and the rendered form must re-encode cleanly.
//  2. Container offsets pointing into their own header (offset < payloadStart)
//     previously caused infinite recursion (stack overflow) in the render path.
//     Such payloads must be rejected with ErrInvalidJSONB.
func TestJSONB_RenderEscapingAndSelfReference(t *testing.T) {
	// 1. Control characters in keys and values escape as \uXXXX.
	bin, err := EncodeJSONB([]byte(`{"\u007f": "line\nbreak"}`))
	if err != nil {
		t.Fatalf("EncodeJSONB failed: %v", err)
	}
	rendered, err := JSONBToJSON(bin)
	if err != nil {
		t.Fatalf("JSONBToJSON failed: %v", err)
	}
	if !strings.Contains(string(rendered), `\u007f`) {
		t.Errorf("expected \\u007f escape in rendered output, got %q", rendered)
	}
	if strings.Contains(string(rendered), "\\x") {
		t.Errorf("rendered output contains invalid JSON \\x escape: %q", rendered)
	}

	// Rendered output must be re-encodable (the exact fuzz finding).
	if _, err := EncodeJSONB(rendered); err != nil {
		t.Fatalf("re-encode of rendered JSON failed: %v (rendered: %q)", err, rendered)
	}

	// 2. Self-referential array: element offset 0 points at the container's own
	// header, which previously caused infinite recursion (stack overflow).
	hostileArr := []byte{
		0x05,       // JSONBTypeArray
		0x30, 0x00, // totalLen = 48
		0x05, 0x00, // elemCount = 5
		0x00, 0x00, 0x00, 0x00, // elem[0]: off 0, len 0  (header overlap)
		0x00, 0x00, 0x1f, 0x00, // elem[1]: off 0, len 31 (header overlap, cycle)
	}
	hostileArr = append(hostileArr, make([]byte, 40)...)
	if _, err := JSONBToJSON(hostileArr); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB for self-referential array, got %v", err)
	}

	// Self-referential object: key/value offsets into the header.
	hostileObj := []byte{
		0x06,       // JSONBTypeObject
		0x18, 0x00, // totalLen = 24
		0x01, 0x00, // numPairs = 1
		0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x02, 0x00, // key off 0, val off 0 (header overlap)
	}
	hostileObj = append(hostileObj, make([]byte, 16)...)
	if _, err := JSONBToJSON(hostileObj); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB for self-referential object, got %v", err)
	}

	// Accessors must also reject header-overlapping offsets.
	if _, err := JSONBGet(hostileObj, "x"); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from JSONBGet, got %v", err)
	}
	if _, err := JSONBGetIndex(hostileArr, 1); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("expected ErrInvalidJSONB from JSONBGetIndex, got %v", err)
	}
}

func TestJSONB_TruncatedBuffers(t *testing.T) {
	raw := `{"key": "value", "arr": [1, 2]}`
	bin, err := EncodeJSONB([]byte(raw))
	if err != nil {
		t.Fatalf("EncodeJSONB failed: %v", err)
	}

	for i := range bin {
		truncated := make([]byte, i)
		copy(truncated, bin[:i])

		_, err := JSONBToJSON(truncated)
		if err == nil {
			t.Errorf("JSONBToJSON size %d: expected error, got nil", i)
		}

		_, err = JSONBGet(truncated, "key")
		if err == nil {
			t.Errorf("JSONBGet size %d: expected error, got nil", i)
		}

		_, err = JSONBGetIndex(truncated, 0)
		if err == nil {
			t.Errorf("JSONBGetIndex size %d: expected error, got nil", i)
		}
	}

	// Column format truncated
	colBuf := make([]byte, 2+len(bin))
	_, _ = EncodeJSONBColumn(colBuf, []byte(raw))
	for i := range colBuf {
		truncated := make([]byte, i)
		copy(truncated, colBuf[:i])

		_, _, err := DecodeJSONBColumn(truncated)
		if !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("DecodeJSONBColumn size %d: expected ErrBufferTooSmall, got %v", i, err)
		}
	}
}
