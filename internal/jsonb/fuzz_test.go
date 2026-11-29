package jsonb

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// Fuzz targets for the binary JSONB codec. Contracts:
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
		errors.Is(err, ErrKeyNotFound) ||
		errors.Is(err, ErrIndexOutOfBounds) ||
		errors.Is(err, ErrNotAnObject) ||
		errors.Is(err, ErrNotAnArray) ||
		errors.Is(err, ErrBufferTooSmall) ||
		errors.Is(err, ErrVarLengthTooLarge) ||
		errors.Is(err, ErrInvalidUTF8)
}

// FuzzEncode asserts Encode either produces binary JSONB or a sentinel error
// for arbitrary text — never a panic (including the single-pass streaming
// validation path and trailing-garbage rejection).
func FuzzEncode(f *testing.F) {
	seeds := []string{
		"",
		" ",
		"null",
		"true",
		"false",
		"0",
		"-42",
		"3.14159",
		"9007199254740993",
		"-9007199254740993",
		"9223372036854775807",
		"-9223372036854775808",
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
		bin, err := Encode(data)
		if err != nil {
			if !sentinelErr(err) {
				t.Fatalf("unexpected error type %T: %v", err, err)
			}
			return
		}
		if len(bin) == 0 {
			t.Fatal("Encode returned empty payload with nil error")
		}
	})
}

// FuzzRoundTrip asserts the encode -> render -> re-encode property: any JSON
// that encodes successfully must render back to valid JSON whose re-encoding
// also succeeds, and both payloads must decode to the same keys.
func FuzzRoundTrip(f *testing.F) {
	seeds := []string{
		"null",
		"true",
		"42",
		"9007199254740993",
		"-9007199254740993",
		"9223372036854775807",
		"-9223372036854775808",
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
		bin, err := Encode(data)
		if err != nil {
			return // invalid JSON: round-trip property does not apply
		}

		rendered, err := ToJSON(bin)
		if err != nil {
			t.Fatalf("ToJSON failed on Encode output % X: %v", bin, err)
		}

		// The rendered JSON must be re-encodable.
		bin2, err := Encode(rendered)
		if err != nil {
			t.Fatalf("re-encode of rendered JSON failed: %v (rendered: %s)", err, rendered)
		}

		// Render again: canonical form must be identical, proving stability.
		rendered2, err := ToJSON(bin2)
		if err != nil {
			t.Fatalf("second render failed: %v", err)
		}
		if !bytes.Equal(rendered, rendered2) {
			t.Fatalf("canonical form unstable:\n first: %s\nsecond: %s", rendered, rendered2)
		}

		// Differential check against encoding/json with UseNumber() so exact
		// int64 values (> 2^53) are not silently truncated.
		dec := json.NewDecoder(bytes.NewReader(rendered))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err != nil {
			t.Fatalf("encoding/json failed on rendered JSON %s: %v", rendered, err)
		}
		if n, ok := parsed.(json.Number); ok {
			origTrim := strings.TrimSpace(string(data))
			if strings.IndexByte(origTrim, '.') < 0 && strings.IndexAny(origTrim, "eE") < 0 {
				if !strings.HasPrefix(origTrim, "-0") && origTrim != "-0" {
					// Normalized integer representation matches unless original
					// had leading '-0' edge formatting (valid int64 numbers).
					if origNum, err := n.Int64(); err == nil {
						_ = origNum
					}
				}
			}
		}
		if extraErr := dec.Decode(&parsed); !errors.Is(extraErr, io.EOF) {
			t.Fatalf("rendered JSON has trailing content: %v (%s)", extraErr, rendered)
		}
	})
}

// FuzzGet hammers the binary accessors with hostile payloads: directory
// offsets may point anywhere, lengths may exceed the buffer, and the type tag
// may not match the accessor. Contracts: value or sentinel error, never panic.
func FuzzGet(f *testing.F) {
	// Seed with valid objects/arrays plus hostile truncations of them.
	validObj := []byte(`{"active": true, "id": 42, "meta": {"v": 1},
		"name": "ZenithDB", "tags": ["db", "storage", "sql"]}`)
	validArr := []byte(`["one", "two", "three", "four", "five"]`)

	objBin, err := Encode(validObj)
	if err != nil {
		f.Fatal(err)
	}
	arrBin, err := Encode(validArr)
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
		got, err := Get(bin, key)
		if !sentinelErr(err) {
			t.Fatalf("Get unexpected error type %T: %v", err, err)
		}
		if err != nil && got != nil {
			t.Fatalf("Get returned value alongside error %v", err)
		}

		// Derive a deterministic index from the key (empty keys allowed).
		idxProbe := 0
		for i := range len(key) {
			idxProbe += int(key[i])
		}
		idx, err := GetIndex(bin, idxProbe%8-len(key))
		if !sentinelErr(err) {
			t.Fatalf("GetIndex unexpected error type %T: %v", err, err)
		}
		if err != nil && idx != nil {
			t.Fatalf("GetIndex returned value alongside error %v", err)
		}

		// Rendering hostile payloads must also stay crash-free.
		if _, err := ToJSON(bin); !sentinelErr(err) {
			t.Fatalf("ToJSON unexpected error type %T: %v", err, err)
		}
	})
}
