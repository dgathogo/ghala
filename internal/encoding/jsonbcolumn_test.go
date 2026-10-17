package encoding

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/jsonb"
)

// TestJSONB_ColumnFormatRoundTrip pins the on-disk json column framing: a
// 2-byte uint16 Little-Endian length prefix followed by the binary JSONB
// payload, with the consumed byte count matching the written length and the
// payload rendering back to JSON with sorted keys.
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

	jsonOut, err := jsonb.ToJSON(bin)
	if err != nil {
		t.Fatalf("ToJSON failed: %v", err)
	}
	expected := `{"code": 200, "status": "ok"}`
	if string(jsonOut) != expected {
		t.Errorf("jsonOut = %q, expected %q", string(jsonOut), expected)
	}
}

// TestJSONBColumn_TruncatedBuffers pins the framing's truncation behavior:
// every prefix of a written column buffer fails to decode with
// ErrBufferTooSmall — never a partial or garbage payload.
func TestJSONBColumn_TruncatedBuffers(t *testing.T) {
	raw := `{"key": "value", "arr": [1, 2]}`
	colBuf := make([]byte, 256)
	written, err := EncodeJSONBColumn(colBuf, []byte(raw))
	if err != nil {
		t.Fatalf("EncodeJSONBColumn failed: %v", err)
	}

	for i := range written {
		truncated := make([]byte, i)
		copy(truncated, colBuf[:i])

		_, _, err := DecodeJSONBColumn(truncated)
		if !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("DecodeJSONBColumn size %d: expected ErrBufferTooSmall, got %v", i, err)
		}
	}
}
