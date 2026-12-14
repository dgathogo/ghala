package record

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/pager"
)

func TestEncodeRowWithTOASTTo_ParityAndZeroAllocInline(t *testing.T) {
	ctx := t.Context()
	p := openTestPager(t, false, 0, 64<<10)

	subSchema, err := NewSchema([]ColumnSpec{
		{Name: "x", Type: TypeInt},
		{Name: "y", Type: TypeText, Nullable: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	scalarSchema, err := NewSchema([]ColumnSpec{
		{Name: "id", Type: TypeInt},
		{Name: "name", Type: TypeText},
		{Name: "active", Type: TypeBool},
		{Name: "note", Type: TypeText, Nullable: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	richSchema, err := NewSchema([]ColumnSpec{
		{Name: "id", Type: TypeInt},
		{Name: "big", Type: TypeText, Nullable: true},
		{Name: "sub", Type: TypeStruct, StructSchema: subSchema, Nullable: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	inlineVals := []Value{IntValue(7), TextValue("hello world"), BoolValue(true), TextValue("short")}
	bigText := strings.Repeat("Q", 4096)
	subVal := StructValue([]Value{IntValue(11), TextValue("subtext")})
	richVals := []Value{IntValue(9), TextValue(bigText), subVal}

	var wantInline, wantRich []byte
	var dstInline, dstRich []byte
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var werr error
		wantInline, _, werr = EncodeRowWithTOASTTo(ctx, rw, scalarSchema, inlineVals, DefaultInlineTargetBytes, nil)
		if werr != nil {
			return werr
		}
		dstInline, _, werr = EncodeRowWithTOASTTo(
			ctx, rw, scalarSchema, inlineVals, DefaultInlineTargetBytes, make([]byte, 0, 256),
		)
		if werr != nil {
			return werr
		}

		wantRich, _, werr = EncodeRowWithTOASTTo(ctx, rw, richSchema, richVals, DefaultInlineTargetBytes, nil)
		if werr != nil {
			return werr
		}
		var ptrs []ToastPointer
		dstRich, ptrs, werr = EncodeRowWithTOASTTo(
			ctx, rw, richSchema, richVals, DefaultInlineTargetBytes, make([]byte, 0, 256),
		)
		if werr != nil {
			return werr
		}
		if len(ptrs) == 0 {
			t.Fatalf("expected TOAST pointer for 4KB text")
		}
		// Compare non-pointer columns/structure by decoding both rows with DetoastValue.
		decWant, derr := DecodeRowWithTOAST(ctx, rw, wantRich, richSchema, DefaultMaxValueBytes)
		if derr != nil {
			return derr
		}
		decGot, derr := DecodeRowWithTOAST(ctx, rw, dstRich, richSchema, DefaultMaxValueBytes)
		if derr != nil {
			return derr
		}
		if decWant[0].Int64() != decGot[0].Int64() || decWant[1].Text() != decGot[1].Text() ||
			decWant[2].StructFields()[1].Text() != decGot[2].StructFields()[1].Text() {
			t.Fatalf("TOAST decoded mismatch")
		}

		scratch := make([]byte, 0, 256)
		allocs := testing.AllocsPerRun(50, func() {
			var eerr error
			scratch, _, eerr = EncodeRowWithTOASTTo(
				ctx, rw, scalarSchema, inlineVals, DefaultInlineTargetBytes, scratch[:0],
			)
			if eerr != nil {
				t.Fatalf("EncodeRowWithTOASTTo: %v", eerr)
			}
		})
		if allocs != 0 {
			t.Fatalf("inline EncodeRowWithTOASTTo allocs = %.1f, want 0", allocs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(wantInline, dstInline) {
		t.Fatalf("inline row mismatch: got %x, want %x", dstInline, wantInline)
	}
}

func TestDecodeKey_TextAndBlobParityAndLowAlloc(t *testing.T) {
	lengths := []int{0, 1, 16, 64, 65, 200}
	for _, desc := range []bool{false, true} {
		for _, n := range lengths {
			raw := make([]byte, n)
			for i := range n {
				if i%7 == 0 && n > 0 {
					raw[i] = 0x00 // test 0x00 escaping across stack and heap boundary
				} else {
					raw[i] = byte('a' + (i % 26))
				}
			}

			txtSpecs := []KeyColumnSpec{{Type: TypeText, Desc: desc}}
			txtEnc, err := EncodeKey(nil, txtSpecs, []Value{TextValue(string(raw))})
			if err != nil {
				t.Fatalf("EncodeKey text desc=%v n=%d: %v", desc, n, err)
			}
			txtDec, err := DecodeKey(txtEnc, txtSpecs, nil)
			if err != nil || txtDec[0].Text() != string(raw) {
				t.Fatalf("DecodeKey text desc=%v n=%d = (%v, %v)", desc, n, txtDec, err)
			}

			blobSpecs := []KeyColumnSpec{{Type: TypeBlob, Desc: desc}}
			blobEnc, err := EncodeKey(nil, blobSpecs, []Value{BlobValue(raw)})
			if err != nil {
				t.Fatalf("EncodeKey blob desc=%v n=%d: %v", desc, n, err)
			}
			blobDec, err := DecodeKey(blobEnc, blobSpecs, nil)
			if err != nil || !bytes.Equal(blobDec[0].Bytes(), raw) {
				t.Fatalf("DecodeKey blob desc=%v n=%d = (%v, %v)", desc, n, blobDec, err)
			}
		}
	}

	// Corrupt invalid UTF-8 payload in TypeText key must still fail with ErrInvalidUTF8.
	badEnc := []byte{0x01, 0xff, 0xfe, 0x00, 0x00}
	if _, err := DecodeKey(badEnc, []KeyColumnSpec{{Type: TypeText}}, nil); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("expected ErrInvalidUTF8, got %v", err)
	}

	// 32-byte TypeText DecodeKey should allocate at most 1 object (final string), using stack [64]byte scratch.
	specs := []KeyColumnSpec{{Type: TypeText}}
	keyVal := strings.Repeat("k", 32)
	enc, err := EncodeKey(nil, specs, []Value{TextValue(keyVal)})
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]Value, 0, 1)
	allocs := testing.AllocsPerRun(50, func() {
		var derr error
		dst, derr = DecodeKey(enc, specs, dst[:0])
		if derr != nil || dst[0].Text() != keyVal {
			t.Fatalf("DecodeKey failed: %v", derr)
		}
	})
	if allocs > 1 {
		t.Fatalf("DecodeKey(32B text) allocs = %.1f, want <= 1", allocs)
	}
}
