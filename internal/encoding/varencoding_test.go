package encoding

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"
)

// Tests in this file validate the following requirements:
//
// "3. Type System & Binary Encoding
//  Primitive Types & Endianness Rules
//  Type            | On-Disk Binary Format                  | Notes
//  VARCHAR / TEXT  | Uint16 Length Prefix + UTF-8 bytes     | UTF-8 encoded. Empty string "" is length 0, distinct from NULL.
//  BLOB            | Uint16 Length Prefix + Raw Binary bytes | Base64-encoded in SQL queries (`aGVsbG8=`). Empty BLOB `` is length 0, distinct from NULL."

func TestVarEncoding_VarcharRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		val  string
	}{
		{"empty string", ""},
		{"simple ascii", "hello world"},
		{"utf8 multi-byte", "ZenithDB ⚡ 数据库 🚀"},
		{"whitespace only", "   \t\n   "},
		{"long string", strings.Repeat("A", 1024)},
		{"max uint16 length", strings.Repeat("x", math.MaxUint16)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			needed := VarcharEncodedSize(tc.val)
			if needed != 2+len(tc.val) {
				t.Fatalf("VarcharEncodedSize = %d, expected %d", needed, 2+len(tc.val))
			}

			buf := make([]byte, needed)
			n, err := EncodeVarchar(buf, tc.val)
			if err != nil {
				t.Fatalf("EncodeVarchar failed: %v", err)
			}
			if n != needed {
				t.Fatalf("EncodeVarchar wrote %d bytes, expected %d", n, needed)
			}

			// Decode string
			decoded, consumed, err := DecodeVarchar(buf)
			if err != nil {
				t.Fatalf("DecodeVarchar failed: %v", err)
			}
			if consumed != needed {
				t.Errorf("DecodeVarchar consumed %d bytes, expected %d", consumed, needed)
			}
			if decoded != tc.val {
				t.Errorf("decoded %q != expected %q", decoded, tc.val)
			}

			// Decode bytes (zero-copy)
			rawBytes, consumedBytes, err := DecodeVarcharBytes(buf)
			if err != nil {
				t.Fatalf("DecodeVarcharBytes failed: %v", err)
			}
			if consumedBytes != needed {
				t.Errorf("DecodeVarcharBytes consumed %d bytes, expected %d", consumedBytes, needed)
			}
			if string(rawBytes) != tc.val {
				t.Errorf("decoded rawBytes %q != expected %q", string(rawBytes), tc.val)
			}
		})
	}
}

func TestVarEncoding_VarcharValidation(t *testing.T) {
	// String exceeding MaxUint16
	tooLong := strings.Repeat("a", math.MaxUint16+1)
	buf := make([]byte, len(tooLong)+2)
	if _, err := EncodeVarchar(buf, tooLong); !errors.Is(err, ErrVarLengthTooLarge) {
		t.Errorf("expected ErrVarLengthTooLarge, got %v", err)
	}

	// Invalid UTF-8 sequence
	invalidUTF8 := []byte{0x03, 0x00, 0xFF, 0xFE, 0xFD}
	if _, _, err := DecodeVarchar(invalidUTF8); !errors.Is(err, ErrInvalidUTF8) {
		t.Errorf("expected ErrInvalidUTF8, got %v", err)
	}

	// DecodeVarcharBytes returns raw slice even if not valid UTF-8, but DecodeVarchar validates
	raw, _, err := DecodeVarcharBytes(invalidUTF8)
	if err != nil {
		t.Fatalf("DecodeVarcharBytes should succeed on raw bytes: %v", err)
	}
	if !bytes.Equal(raw, []byte{0xFF, 0xFE, 0xFD}) {
		t.Errorf("unexpected raw bytes: %v", raw)
	}
}

func TestVarEncoding_BlobRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		val  []byte
	}{
		{"empty blob", []byte{}},
		{"nil blob", nil},
		{"simple binary", []byte{0x00, 0x01, 0x02, 0x03, 0xFF}},
		{"random binary block", bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 256)},
		{"max uint16 binary block", bytes.Repeat([]byte{0x42}, math.MaxUint16)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			needed := BlobEncodedSize(tc.val)
			expectedLen := 2 + len(tc.val)
			if needed != expectedLen {
				t.Fatalf("BlobEncodedSize = %d, expected %d", needed, expectedLen)
			}

			buf := make([]byte, needed)
			n, err := EncodeBlob(buf, tc.val)
			if err != nil {
				t.Fatalf("EncodeBlob failed: %v", err)
			}
			if n != needed {
				t.Fatalf("EncodeBlob wrote %d bytes, expected %d", n, needed)
			}

			// Decode copy
			decoded, consumed, err := DecodeBlob(buf)
			if err != nil {
				t.Fatalf("DecodeBlob failed: %v", err)
			}
			if consumed != needed {
				t.Errorf("DecodeBlob consumed %d bytes, expected %d", consumed, needed)
			}
			if len(tc.val) == 0 {
				if len(decoded) != 0 {
					t.Errorf("expected empty decoded blob, got %d bytes", len(decoded))
				}
			} else if !bytes.Equal(decoded, tc.val) {
				t.Errorf("decoded blob mismatch")
			}

			// Decode zero-copy
			zc, zcConsumed, err := DecodeBlobZeroCopy(buf)
			if err != nil {
				t.Fatalf("DecodeBlobZeroCopy failed: %v", err)
			}
			if zcConsumed != needed {
				t.Errorf("DecodeBlobZeroCopy consumed %d bytes, expected %d", zcConsumed, needed)
			}
			if len(tc.val) == 0 {
				if len(zc) != 0 {
					t.Errorf("expected empty zero-copy blob, got %d bytes", len(zc))
				}
			} else if !bytes.Equal(zc, tc.val) {
				t.Errorf("zero-copy blob mismatch")
			}
		})
	}
}

func TestVarEncoding_BlobValidation(t *testing.T) {
	// Blob exceeding MaxUint16
	tooLong := make([]byte, math.MaxUint16+1)
	buf := make([]byte, len(tooLong)+2)
	if _, err := EncodeBlob(buf, tooLong); !errors.Is(err, ErrVarLengthTooLarge) {
		t.Errorf("expected ErrVarLengthTooLarge, got %v", err)
	}
}

func TestVarEncoding_BlobBase64RoundTrip(t *testing.T) {
	tests := []struct {
		name       string
		raw        []byte
		base64Text string
	}{
		{"empty", []byte{}, ""},
		{"hello", []byte("hello"), "aGVsbG8="},
		{"binary zeroes", []byte{0x00, 0x00, 0x00}, "AAAA"},
		{"zenithdb bytes", []byte("ZenithDB storage engine"), "WmVuaXRoREIgc3RvcmFnZSBlbmdpbmU="},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			encoded := BlobToBase64(tc.raw)
			if encoded != tc.base64Text {
				t.Errorf("BlobToBase64 = %q, expected %q", encoded, tc.base64Text)
			}

			decoded, err := DecodeBlobBase64(tc.base64Text)
			if err != nil {
				t.Fatalf("DecodeBlobBase64 failed: %v", err)
			}
			if !bytes.Equal(decoded, tc.raw) {
				t.Errorf("decoded %v != expected %v", decoded, tc.raw)
			}

			// Decode directly into preallocated slice
			dst := make([]byte, Base64DecodedLen(tc.base64Text))
			n, err := DecodeBlobBase64To(dst, tc.base64Text)
			if err != nil {
				t.Fatalf("DecodeBlobBase64To failed: %v", err)
			}
			if n != len(tc.raw) || !bytes.Equal(dst[:n], tc.raw) {
				t.Errorf("DecodeBlobBase64To mismatch: got %v, expected %v", dst[:n], tc.raw)
			}
		})
	}
}

func TestVarEncoding_BlobBase64Invalid(t *testing.T) {
	invalidBase64 := []string{
		"not-valid-base64!",
		"====",
		"abcde", // invalid length
	}

	for _, s := range invalidBase64 {
		if _, err := DecodeBlobBase64(s); !errors.Is(err, ErrInvalidBlobBase64) {
			t.Errorf("expected ErrInvalidBlobBase64 for %q, got %v", s, err)
		}

		dst := make([]byte, 100)
		if _, err := DecodeBlobBase64To(dst, s); !errors.Is(err, ErrInvalidBlobBase64) {
			t.Errorf("expected ErrInvalidBlobBase64 for DecodeBlobBase64To(%q), got %v", s, err)
		}
	}
}

// Torn, truncated, and undersized buffer tests with cap == len
func TestVarEncoding_TruncatedBuffers(t *testing.T) {
	t.Run("Varchar Undersized Destination", func(t *testing.T) {
		val := "zenith"
		needed := VarcharEncodedSize(val) // 2 + 6 = 8
		for i := range needed {
			buf := make([]byte, i)
			if _, err := EncodeVarchar(buf, val); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("EncodeVarchar size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}
	})

	t.Run("Varchar Torn Input Buffer", func(t *testing.T) {
		// Valid buffer has prefix 6, then 6 bytes: [0x06, 0x00, 'z', 'e', 'n', 'i', 't', 'h']
		full := make([]byte, 8)
		_, _ = EncodeVarchar(full, "zenith")

		// Truncated input buffers with cap == len
		for i := range full {
			buf := make([]byte, i)
			copy(buf, full[:i])

			if _, _, err := DecodeVarchar(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeVarchar size %d: expected ErrBufferTooSmall, got %v", i, err)
			}

			if _, _, err := DecodeVarcharBytes(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeVarcharBytes size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}
	})

	t.Run("Blob Undersized Destination", func(t *testing.T) {
		val := []byte{1, 2, 3, 4}
		needed := BlobEncodedSize(val) // 2 + 4 = 6
		for i := range needed {
			buf := make([]byte, i)
			if _, err := EncodeBlob(buf, val); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("EncodeBlob size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}
	})

	t.Run("Blob Torn Input Buffer", func(t *testing.T) {
		full := make([]byte, 6)
		_, _ = EncodeBlob(full, []byte{1, 2, 3, 4})

		for i := range full {
			buf := make([]byte, i)
			copy(buf, full[:i])

			if _, _, err := DecodeBlob(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeBlob size %d: expected ErrBufferTooSmall, got %v", i, err)
			}

			if _, _, err := DecodeBlobZeroCopy(buf); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeBlobZeroCopy size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}
	})

	t.Run("Blob Base64 Undersized Destination", func(t *testing.T) {
		b64 := "aGVsbG8=" // decodes to 5 bytes
		for i := range 5 {
			dst := make([]byte, i)
			if _, err := DecodeBlobBase64To(dst, b64); !errors.Is(err, ErrBufferTooSmall) {
				t.Errorf("DecodeBlobBase64To size %d: expected ErrBufferTooSmall, got %v", i, err)
			}
		}
	})
}
