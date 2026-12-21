package record

import (
	"bytes"
	"cmp"
	"errors"
	"math"
	"strings"
	"testing"
)

func fuzzRecordSchema(t testing.TB) *Schema {
	t.Helper()
	s, err := NewSchema([]ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
		{Name: "name", Type: TypeText, Nullable: true},
		{Name: "score", Type: TypeFloat, Nullable: true},
		{Name: "active", Type: TypeBool, Nullable: false},
		{Name: "raw", Type: TypeBlob, Nullable: true},
	})
	if err != nil {
		t.Fatalf("NewSchema: %v", err)
	}
	return s
}

func FuzzRowDecodeRoundTrip(f *testing.F) {
	schema := fuzzRecordSchema(f)
	seed1, _ := EncodeRow(nil, schema, []Value{
		IntValue(42),
		TextValue("alpha"),
		FloatValue(-3.25),
		BoolValue(true),
		BlobValue([]byte{0x00, 0xff}),
	})
	seed2, _ := EncodeRow(nil, schema, []Value{
		IntValue(-999999),
		NullValue(),
		NullValue(),
		BoolValue(false),
		NullValue(),
	})
	f.Add(seed1, int64(1), "seed", math.Copysign(0, -1), true)
	f.Add(seed2, int64(0), "", math.NaN(), false)
	f.Add([]byte{RowFormatVersion, 0, 1, 0, 0}, int64(-1), "\x00bad", 1e9, true)

	f.Fuzz(func(t *testing.T, raw []byte, id int64, text string, flt float64, flag bool) {
		_, _ = DecodeRow(raw, schema, nil)
		_, _ = ProjectColumns(raw, schema, []int{0, 2, 4}, nil)

		rawText := text
		if len(rawText) > 256 {
			rawText = rawText[:256]
		}
		cleanText := strings.ToValidUTF8(rawText, "")
		var blob []byte
		if len(raw) > 0 {
			n := min(len(raw), 128)
			blob = raw[:n]
		}
		in := []Value{
			IntValue(id),
			TextValue(cleanText),
			FloatValue(flt),
			BoolValue(flag),
			BlobValue(blob),
		}
		allNullableNull := len(raw)%2 == 1
		if allNullableNull {
			in[1] = NullValue()
			in[2] = NullValue()
			in[4] = NullValue()
		}

		enc, err := EncodeRow(nil, schema, in)
		if err != nil {
			t.Fatalf("EncodeRow failed: %v", err)
		}
		got, err := DecodeRow(enc, schema, nil)
		if err != nil {
			t.Fatalf("DecodeRow failed: %v", err)
		}
		if len(got) != len(in) {
			t.Fatalf("decoded len = %d, want %d", len(got), len(in))
		}
		if got[0].Int64() != id || got[3].Bool() != flag {
			t.Fatalf("scalar round-trip mismatch: got=(%v,%v)", got[0], got[3])
		}
		if allNullableNull {
			if !got[1].IsNull() || !got[2].IsNull() || !got[4].IsNull() {
				t.Fatalf("NULL preservation failed: got[1]=%v got[2]=%v got[4]=%v", got[1], got[2], got[4])
			}
		} else {
			if got[1].Text() != cleanText || !bytes.Equal(got[4].bytes, blob) {
				t.Fatalf("text/blob mismatch: got=(%q,%x) want=(%q,%x)", got[1].Text(), got[4].bytes, cleanText, blob)
			}
			if math.IsNaN(flt) != math.IsNaN(got[2].Float64()) || (!math.IsNaN(flt) && got[2].Float64() != flt) {
				t.Fatalf("float mismatch: got %v, want %v", got[2].Float64(), flt)
			}
		}
		proj, err := ProjectColumns(enc, schema, []int{0, 3}, nil)
		if err != nil || len(proj) != 2 || proj[0].Int64() != id || proj[1].Bool() != flag {
			t.Fatalf("ProjectColumns mismatch: proj=%+v err=%v", proj, err)
		}
	})
}

func FuzzKeyEncodeOrder(f *testing.F) {
	f.Add(int64(-5), int64(5), "a\x00b", "a\x00c", -1.5, 2.5, uint8(0))
	f.Add(int64(0), int64(0), "", "", math.Copysign(0, -1), 0.0, uint8(3))
	f.Add(int64(math.MinInt64), int64(math.MaxInt64), "zz", "aa", math.NaN(), math.Inf(1), uint8(7))

	f.Fuzz(func(t *testing.T, i1, i2 int64, s1, s2 string, f1, f2 float64, flags uint8) {
		spec := []KeyColumnSpec{
			{Type: TypeInt, Desc: flags&1 != 0, NullsFirst: flags&2 != 0},
			{Type: TypeText, Desc: flags&4 != 0, NullsFirst: flags&8 != 0},
			{Type: TypeFloat, Desc: flags&64 != 0, NullsFirst: flags&128 != 0},
		}
		if len(s1) > 128 {
			s1 = s1[:128]
		}
		t1 := strings.ToValidUTF8(s1, "")
		if len(s2) > 128 {
			s2 = s2[:128]
		}
		t2 := strings.ToValidUTF8(s2, "")

		v1 := []Value{IntValue(i1), TextValue(t1), FloatValue(f1)}
		v2 := []Value{IntValue(i2), TextValue(t2), FloatValue(f2)}
		if flags&16 != 0 {
			v1[0] = NullValue()
		}
		if flags&32 != 0 {
			v2[0] = NullValue()
		}

		k1, err := EncodeKey(nil, spec, v1)
		if err != nil {
			t.Fatalf("EncodeKey v1: %v", err)
		}
		k2, err := EncodeKey(nil, spec, v2)
		if err != nil {
			t.Fatalf("EncodeKey v2: %v", err)
		}

		d1, err := DecodeKey(k1, spec, nil)
		if err != nil || len(d1) != len(spec) {
			t.Fatalf("DecodeKey(k1) = (%v, %v), len=%d", d1, err, len(k1))
		}
		var cmpTuple int
		for idx, colSpec := range spec {
			c, cerr := compareKeyValue(colSpec, v1[idx], v2[idx])
			if cerr != nil {
				t.Fatalf("compareKeyValue[%d]: %v", idx, cerr)
			}
			if c != 0 {
				cmpTuple = c
				break
			}
		}
		cmpBytes := bytes.Compare(k1, k2)
		if (cmpTuple < 0 && cmpBytes >= 0) || (cmpTuple > 0 && cmpBytes <= 0) || (cmpTuple == 0 && cmpBytes != 0) {
			t.Fatalf("key order mismatch: tupleCmp=%d bytesCmp=%d v1=%v v2=%v", cmpTuple, cmpBytes, v1, v2)
		}
	})
}

func FuzzKeyDecode(f *testing.F) {
	dynSpec := []KeyColumnSpec{{Dynamic: true, NullsFirst: true}}
	if k, err := EncodeKey(nil, dynSpec, []Value{IntValue(1<<53 + 1)}); err == nil {
		f.Add(k)
	}
	if k, err := EncodeKey(nil, dynSpec, []Value{FloatValue(3.14)}); err == nil {
		f.Add(k)
	}
	f.Add([]byte{0x01, dynTagNumber})
	f.Add([]byte{0x01, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > MaxIndexKeyBytes+8 {
			return
		}
		for _, specs := range [][]KeyColumnSpec{
			{{Dynamic: true, NullsFirst: true}},
			{{Dynamic: true, Desc: true}},
			{{Type: TypeText, NullsFirst: true}, {Dynamic: true}},
		} {
			got, err := DecodeKey(data, specs, nil)
			if err != nil {
				if !errors.Is(err, ErrCorruptKey) {
					t.Fatalf("DecodeKey unexpected error %v", err)
				}
				continue
			}
			if len(got) != len(specs) {
				t.Fatalf("DecodeKey len=%d, want %d", len(got), len(specs))
			}
		}
	})
}

func compareKeyValue(spec KeyColumnSpec, a, b Value) (int, error) {
	if err := validateKeySpecs([]KeyColumnSpec{spec}); err != nil {
		return 0, err
	}
	if err := validateKeyOperand(spec, a); err != nil {
		return 0, err
	}
	if err := validateKeyOperand(spec, b); err != nil {
		return 0, err
	}

	if a.IsNull() || b.IsNull() {
		if a.IsNull() && b.IsNull() {
			return 0, nil
		}
		if a.IsNull() {
			if spec.NullsFirst {
				return -1, nil
			}
			return 1, nil
		}
		if spec.NullsFirst {
			return 1, nil
		}
		return -1, nil
	}

	var c int
	if spec.Dynamic {
		ta, okA := dynamicFamilyTag(a.Type())
		tb, okB := dynamicFamilyTag(b.Type())
		if !okA || !okB {
			return 0, ErrTypeMismatch
		}
		if ta != tb {
			c = cmp.Compare(ta, tb)
			if spec.Desc {
				c = -c
			}
			return c, nil
		}
		if ta == dynTagNumber {
			ea, da := encodeDynamicNumberParts(a)
			eb, db := encodeDynamicNumberParts(b)
			c = cmp.Or(cmp.Compare(ea, eb), cmp.Compare(da, db))
			if spec.Desc {
				c = -c
			}
			return c, nil
		}
	}

	switch a.Type() {
	case TypeBool:
		if a.Bool() != b.Bool() {
			if !a.Bool() {
				c = -1
			} else {
				c = 1
			}
		}
	case TypeInt:
		c = cmp.Compare(a.Int64(), b.Int64())
	case TypeFloat:
		c = cmp.Compare(encodeSortableFloatBits(a.Float64()), encodeSortableFloatBits(b.Float64()))
	case TypeText:
		c = cmp.Compare(a.Text(), b.Text())
	case TypeBlob:
		c = bytes.Compare(a.bytes, b.bytes)
	case TypeDate:
		c = cmp.Compare(a.DateDays(), b.DateDays())
	case TypeTime:
		c = cmp.Compare(a.TimeNanos(), b.TimeNanos())
	case TypeTimestamp:
		as, an := a.Timestamp()
		bs, bn := b.Timestamp()
		if as != bs {
			c = cmp.Compare(as, bs)
		} else {
			c = cmp.Compare(an, bn)
		}
	case TypeUUID:
		au := a.UUID()
		bu := b.UUID()
		c = bytes.Compare(au[:], bu[:])
	case TypeEnum:
		c = cmp.Compare(a.Enum(), b.Enum())
	}

	if spec.Desc {
		c = -c
	}
	return c, nil
}
