package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
)

func mustTimeKey(t *testing.T, nanos int64) Value {
	t.Helper()
	v, err := TimeValue(nanos)
	if err != nil {
		t.Fatalf("TimeValue(%d): %v", nanos, err)
	}
	return v
}

func mustTSKey(t *testing.T, sec int64, nsec uint32) Value {
	t.Helper()
	v, err := TimestampValue(sec, nsec)
	if err != nil {
		t.Fatalf("TimestampValue(%d, %d): %v", sec, nsec, err)
	}
	return v
}

func assertValuesEqualForKey(t *testing.T, spec KeyColumnSpec, got, want Value) {
	t.Helper()
	if want.IsNull() {
		if !got.IsNull() {
			t.Fatalf("got %+v, want NULL", got)
		}
		return
	}
	if got.IsNull() || got.Type() != spec.Type {
		t.Fatalf("got type %v (null=%v), want %v", got.Type(), got.IsNull(), spec.Type)
	}
	switch spec.Type {
	case TypeBool:
		if got.Bool() != want.Bool() {
			t.Fatalf("bool %v != %v", got.Bool(), want.Bool())
		}
	case TypeInt:
		if got.Int64() != want.Int64() {
			t.Fatalf("int %d != %d", got.Int64(), want.Int64())
		}
	case TypeFloat:
		gBits := math.Float64bits(got.Float64())
		wBits := math.Float64bits(canonicalFloat64(want.Float64()))
		if gBits != wBits {
			t.Fatalf("float bits %#x != %#x", gBits, wBits)
		}
	case TypeText:
		if got.Text() != want.Text() {
			t.Fatalf("text %q != %q", got.Text(), want.Text())
		}
	case TypeBlob:
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("blob %x != %x", got.Bytes(), want.Bytes())
		}
	case TypeDate:
		if got.DateDays() != want.DateDays() {
			t.Fatalf("date %d != %d", got.DateDays(), want.DateDays())
		}
	case TypeTime:
		if got.TimeNanos() != want.TimeNanos() {
			t.Fatalf("time %d != %d", got.TimeNanos(), want.TimeNanos())
		}
	case TypeTimestamp:
		gs, gn := got.Timestamp()
		ws, wn := want.Timestamp()
		if gs != ws || gn != wn {
			t.Fatalf("ts (%d,%d) != (%d,%d)", gs, gn, ws, wn)
		}
	case TypeUUID:
		if got.UUID() != want.UUID() {
			t.Fatalf("uuid %x != %x", got.UUID(), want.UUID())
		}
	case TypeEnum:
		if got.Enum() != want.Enum() {
			t.Fatalf("enum %d != %d", got.Enum(), want.Enum())
		}
	}
}

func TestKeyOrderIsomorphismAndRoundTripAllTypes(t *testing.T) {
	// Ordered strictly in ascending logical order for each type (excluding NULL).
	typeCase := []struct {
		name   string
		typ    Type
		enumID int
		asc    []Value
	}{
		{
			name: "bool",
			typ:  TypeBool,
			asc:  []Value{BoolValue(false), BoolValue(true)},
		},
		{
			name: "int",
			typ:  TypeInt,
			asc: []Value{
				IntValue(math.MinInt64),
				IntValue(-1 << 32),
				IntValue(-1),
				IntValue(0),
				IntValue(1),
				IntValue(1 << 32),
				IntValue(math.MaxInt64),
			},
		},
		{
			name: "float",
			typ:  TypeFloat,
			asc: []Value{
				FloatValue(math.Inf(-1)),
				FloatValue(-math.MaxFloat64),
				FloatValue(-1.5),
				FloatValue(-math.SmallestNonzeroFloat64),
				FloatValue(0),
				FloatValue(math.SmallestNonzeroFloat64),
				FloatValue(1.5),
				FloatValue(math.MaxFloat64),
				FloatValue(math.Inf(1)),
				FloatValue(math.NaN()),
			},
		},
		{
			name: "text",
			typ:  TypeText,
			asc: []Value{
				TextValue(""),
				TextValue("\x00"),
				TextValue("\x00\x00"),
				TextValue("\x00\x01"),
				TextValue("\x00\x7f"),
				TextValue("\x01"),
				TextValue("a"),
				TextValue("a\x00"),
				TextValue("a\x00\x00"),
				TextValue("a\x00b"),
				TextValue("a\x01"),
				TextValue("ab"),
				TextValue("héllo 🌍"),
			},
		},
		{
			name: "blob",
			typ:  TypeBlob,
			asc: []Value{
				BlobValue(nil),
				BlobValue([]byte{0x00}),
				BlobValue([]byte{0x00, 0x00}),
				BlobValue([]byte{0x00, 0x01}),
				BlobValue([]byte{0x00, 0xff}),
				BlobValue([]byte{0x00, 0xff, 0x00}),
				BlobValue([]byte{0x01}),
				BlobValue([]byte{0xfe}),
				BlobValue([]byte{0xff}),
				BlobValue([]byte{0xff, 0x00}),
			},
		},
		{
			name: "date",
			typ:  TypeDate,
			asc: []Value{
				DateValue(math.MinInt32),
				DateValue(-1),
				DateValue(0),
				DateValue(20432),
				DateValue(math.MaxInt32),
			},
		},
		{
			name: "time",
			typ:  TypeTime,
			asc: []Value{
				mustTimeKey(t, 0),
				mustTimeKey(t, 1),
				mustTimeKey(t, 43_200_000_000_000),
				mustTimeKey(t, MaxTimeNanos-1),
			},
		},
		{
			name: "timestamp",
			typ:  TypeTimestamp,
			asc: []Value{
				mustTSKey(t, math.MinInt64, 0),
				mustTSKey(t, -1000, 0),
				mustTSKey(t, -1000, 999_999_999),
				mustTSKey(t, 0, 0),
				mustTSKey(t, 0, 1),
				mustTSKey(t, 1700000000, 123456789),
				mustTSKey(t, math.MaxInt64, MaxTimestampNanos),
			},
		},
		{
			name: "uuid",
			typ:  TypeUUID,
			asc: []Value{
				UUIDValue([16]byte{}),
				UUIDValue([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}),
				UUIDValue([16]byte{1}),
				UUIDValue([16]byte{
					0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
					0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
				}),
			},
		},
		{
			name:   "enum",
			typ:    TypeEnum,
			enumID: 9,
			asc: []Value{
				EnumValue(math.MinInt16),
				EnumValue(-1),
				EnumValue(0),
				EnumValue(1),
				EnumValue(math.MaxInt16),
			},
		},
	}

	combos := []struct {
		desc       bool
		nullsFirst bool
	}{
		{false, true},
		{false, false},
		{true, true},
		{true, false},
	}

	for _, tc := range typeCase {
		t.Run(tc.name, func(t *testing.T) {
			for _, cb := range combos {
				spec := []KeyColumnSpec{{
					Type:       tc.typ,
					Desc:       cb.desc,
					NullsFirst: cb.nullsFirst,
					EnumID:     tc.enumID,
				}}

				// Build expected logical order combining NULL and tc.asc.
				ordered := make([]Value, 0, len(tc.asc)+1)
				if cb.nullsFirst {
					ordered = append(ordered, NullValue())
				}
				if !cb.desc {
					ordered = append(ordered, tc.asc...)
				} else {
					for _, v := range slices.Backward(tc.asc) {
						ordered = append(ordered, v)
					}
				}
				if !cb.nullsFirst {
					ordered = append(ordered, NullValue())
				}

				encoded := make([][]byte, len(ordered))
				for i, v := range ordered {
					k, err := EncodeKey([]byte("pfx:"), spec, []Value{v})
					if err != nil {
						t.Fatalf("EncodeKey(%v): %v", v, err)
					}
					if string(k[:4]) != "pfx:" {
						t.Fatalf("EncodeKey clobbered dst prefix")
					}
					encoded[i] = k[4:]

					dec, err := DecodeKey(encoded[i], spec, nil)
					if err != nil {
						t.Fatalf("DecodeKey(%v): %v", v, err)
					}
					if len(dec) != 1 {
						t.Fatalf("DecodeKey len = %d", len(dec))
					}
					assertValuesEqualForKey(t, spec[0], dec[0], v)
				}

				for i := range encoded {
					for j := range encoded {
						cmp := bytes.Compare(encoded[i], encoded[j])
						wantCmp := 0
						if i < j {
							wantCmp = -1
						} else if i > j {
							wantCmp = 1
						}
						if cmp != wantCmp {
							t.Fatalf(
								"desc=%v nullsFirst=%v idx(%d,%d) cmp=%d want %d",
								cb.desc,
								cb.nullsFirst,
								i,
								j,
								cmp,
								wantCmp,
							)
						}
					}
				}
			}
		})
	}

	// Verify -0.0 == +0.0 and signaling NaN == quiet NaN under EncodeKey.
	fSpec := []KeyColumnSpec{{Type: TypeFloat, Desc: false, NullsFirst: true}}
	negZero, err := EncodeKey(nil, fSpec, []Value{FloatValue(math.Copysign(0, -1))})
	if err != nil {
		t.Fatalf("EncodeKey -0.0: %v", err)
	}
	posZero, err := EncodeKey(nil, fSpec, []Value{FloatValue(0)})
	if err != nil {
		t.Fatalf("EncodeKey +0.0: %v", err)
	}
	if !bytes.Equal(negZero, posZero) {
		t.Fatalf("-0.0 != +0.0 in key encoding")
	}
	sNaN, err := EncodeKey(nil, fSpec, []Value{FloatValue(math.Float64frombits(0x7ff0000000000001))})
	if err != nil {
		t.Fatalf("EncodeKey sNaN: %v", err)
	}
	qNaN, err := EncodeKey(nil, fSpec, []Value{FloatValue(math.NaN())})
	if err != nil {
		t.Fatalf("EncodeKey qNaN: %v", err)
	}
	if !bytes.Equal(sNaN, qNaN) {
		t.Fatalf("sNaN != qNaN in key encoding")
	}
}

func TestCompositeKeyTieBreakingAndLimitsAndHostileDecode(t *testing.T) {
	specs := []KeyColumnSpec{
		{Type: TypeText, Desc: false, NullsFirst: true},
		{Type: TypeInt, Desc: true, NullsFirst: false},
		{Type: TypeBlob, Desc: true, NullsFirst: true},
	}
	tuples := [][]Value{
		{NullValue(), IntValue(10), BlobValue([]byte{1})},
		{TextValue("a"), IntValue(100), NullValue()},
		{TextValue("a"), IntValue(100), BlobValue([]byte{0x02})},
		{TextValue("a"), IntValue(100), BlobValue([]byte{0x01})},
		{TextValue("a"), IntValue(5), BlobValue([]byte{0xff})},
		{TextValue("a"), NullValue(), BlobValue([]byte{0x01})},
		{TextValue("a\x00"), IntValue(100), BlobValue([]byte{0x01})},
	}

	keys := make([][]byte, len(tuples))
	for i, tup := range tuples {
		k, err := EncodeKey(nil, specs, tup)
		if err != nil {
			t.Fatalf("EncodeKey(%d): %v", i, err)
		}
		keys[i] = k
		dec, err := DecodeKey(k, specs, nil)
		if err != nil {
			t.Fatalf("DecodeKey(%d): %v", i, err)
		}
		for c := range specs {
			assertValuesEqualForKey(t, specs[c], dec[c], tup[c])
		}
	}
	for i := 1; i < len(keys); i++ {
		if bytes.Compare(keys[i-1], keys[i]) >= 0 {
			t.Fatalf("composite key %d not strictly < %d", i-1, i)
		}
	}

	// Exact MaxIndexKeyBytes (1900) boundary: 1 byte null prefix + 1897 'a' + 2 byte terminator = 1900.
	bSpec := []KeyColumnSpec{{Type: TypeBlob, Desc: false, NullsFirst: true}}
	maxOK, err := EncodeKey(nil, bSpec, []Value{BlobValue(bytes.Repeat([]byte{'a'}, 1897))})
	if err != nil || len(maxOK) != MaxIndexKeyBytes {
		t.Fatalf("1900B key err=%v len=%d", err, len(maxOK))
	}
	dstPrefix := []byte("keep")
	tooBig, err := EncodeKey(dstPrefix, bSpec, []Value{BlobValue(bytes.Repeat([]byte{'a'}, 1898))})
	if !errors.Is(err, ErrIndexKeyTooLarge) || !bytes.Equal(tooBig, dstPrefix) {
		t.Fatalf("1901B key err=%v dst=%q", err, tooBig)
	}

	// Invalid specs & operands.
	if _, err := EncodeKey(nil, nil, nil); !errors.Is(err, ErrInvalidKeySpec) {
		t.Fatalf("empty specs = %v", err)
	}
	for _, badType := range []Type{TypeJSON, TypeStruct} {
		if _, err := EncodeKey(
			nil,
			[]KeyColumnSpec{{Type: badType}},
			[]Value{NullValue()},
		); !errors.Is(
			err,
			ErrTypeMismatch,
		) {
			t.Fatalf("non-orderable %v = %v, want ErrTypeMismatch", badType, err)
		}
	}
	ptrVal, err := ToastValue(TypeText, ToastPointer{FirstPageID: 2, TotalByteLen: 100, ChunkCount: 1})
	if err != nil {
		t.Fatalf("ToastValue: %v", err)
	}
	if _, err := EncodeKey(
		nil,
		[]KeyColumnSpec{{Type: TypeText}},
		[]Value{ptrVal},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("ToastValue in key = %v", err)
	}
	if _, err := EncodeKey(
		nil,
		[]KeyColumnSpec{{Type: TypeText}},
		[]Value{TextValue("\xff")},
	); !errors.Is(
		err,
		ErrInvalidUTF8,
	) {
		t.Fatalf("invalid UTF-8 in key = %v", err)
	}
	tSpec := []KeyColumnSpec{{Type: TypeText, Desc: false, NullsFirst: true}}
	if _, err := EncodeKey(
		nil,
		tSpec,
		[]Value{TextValue(string(bytes.Repeat([]byte{'a'}, 2000)))},
	); !errors.Is(
		err,
		ErrIndexKeyTooLarge,
	) {
		t.Fatalf("oversize text key = %v, want ErrIndexKeyTooLarge", err)
	}

	// Hostile DecodeKey cases.
	hostileCases := []struct {
		name  string
		specs []KeyColumnSpec
		raw   []byte
	}{
		{
			name:  "over_max_bytes",
			specs: bSpec,
			raw:   make([]byte, MaxIndexKeyBytes+1),
		},
		{
			name:  "wrong_null_marker_nulls_first",
			specs: []KeyColumnSpec{{Type: TypeInt, NullsFirst: true}},
			raw:   []byte{0x02},
		},
		{
			name:  "wrong_null_marker_nulls_last",
			specs: []KeyColumnSpec{{Type: TypeInt, NullsFirst: false}},
			raw:   []byte{0x00},
		},
		{
			name:  "bad_null_marker_0x03",
			specs: []KeyColumnSpec{{Type: TypeInt, NullsFirst: true}},
			raw:   []byte{0x03},
		},
		{
			name:  "truncated_int",
			specs: []KeyColumnSpec{{Type: TypeInt, NullsFirst: true}},
			raw:   []byte{0x01, 0x80, 0x00},
		},
		{
			name:  "bad_bool_byte",
			specs: []KeyColumnSpec{{Type: TypeBool, NullsFirst: true}},
			raw:   []byte{0x01, 0x02},
		},
		{
			name:  "non_canonical_neg_zero",
			specs: []KeyColumnSpec{{Type: TypeFloat, NullsFirst: true}},
			raw:   []byte{0x01, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		},
		{
			name:  "non_canonical_nan",
			specs: []KeyColumnSpec{{Type: TypeFloat, NullsFirst: true}},
			raw:   []byte{0x01, 0xff, 0xf0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01},
		},
		{
			name:  "bad_escape_asc",
			specs: []KeyColumnSpec{{Type: TypeBlob, NullsFirst: true}},
			raw:   []byte{0x01, 'a', 0x00, 0x01},
		},
		{
			name:  "lone_zero_eof_asc",
			specs: []KeyColumnSpec{{Type: TypeBlob, NullsFirst: true}},
			raw:   []byte{0x01, 'a', 0x00},
		},
		{
			name:  "missing_term_desc",
			specs: []KeyColumnSpec{{Type: TypeBlob, Desc: true, NullsFirst: true}},
			raw:   []byte{0x01, ^byte('a')},
		},
		{
			name:  "invalid_utf8_in_text_key",
			specs: []KeyColumnSpec{{Type: TypeText, NullsFirst: true}},
			raw:   []byte{0x01, 0xff, 0x00, 0x00},
		},
		{
			name:  "time_out_of_range",
			specs: []KeyColumnSpec{{Type: TypeTime, NullsFirst: true}},
			raw:   []byte{0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		},
		{
			name:  "timestamp_nsec_out_of_range",
			specs: []KeyColumnSpec{{Type: TypeTimestamp, NullsFirst: true}},
			raw:   []byte{0x01, 0x80, 0, 0, 0, 0, 0, 0, 0, 0x3b, 0x9a, 0xca, 0x00},
		},
		{
			name:  "trailing_garbage",
			specs: []KeyColumnSpec{{Type: TypeBool, NullsFirst: true}},
			raw:   []byte{0x01, 0x01, 0xaa},
		},
	}
	for _, hc := range hostileCases {
		t.Run(hc.name, func(t *testing.T) {
			dst := []Value{IntValue(1)}
			got, err := DecodeKey(tornBytes(hc.raw), hc.specs, dst)
			if !errors.Is(err, ErrCorruptKey) {
				t.Fatalf("DecodeKey(%s) = %v, want ErrCorruptKey", hc.name, err)
			}
			if len(got) != 1 || got[0].Int64() != 1 {
				t.Fatalf("DecodeKey(%s) failed to rollback dst", hc.name)
			}
		})
	}

	// Hostile Dynamic: true cases (non-canonical (f, delta), truncated fields, bad tags/deltas, invalid specs).
	makeRawDynNum := func(f float64, delta int16) []byte {
		var buf []byte
		buf = append(buf, 0x01, dynTagNumber)
		buf = binary.BigEndian.AppendUint64(buf, encodeSortableFloatBits(f))
		buf = binary.BigEndian.AppendUint16(buf, uint16(delta)^0x8000)
		return buf
	}
	dynSpec := []KeyColumnSpec{{Dynamic: true, NullsFirst: true}}
	dynHostile := []struct {
		name  string
		specs []KeyColumnSpec
		raw   []byte
	}{
		{"dyn_noncanonical_frac", dynSpec, makeRawDynNum(1.5, 1)},
		{"dyn_noncanonical_zero_delta1", dynSpec, makeRawDynNum(0.0, 1)},
		{"dyn_noncanonical_2p53_delta2", dynSpec, makeRawDynNum(math.Exp2(53), 2)},
		{"dyn_noncanonical_high_tie", dynSpec, makeRawDynNum(math.Exp2(63)-1024, 512)},
		{"dyn_noncanonical_low_tie", dynSpec, makeRawDynNum(-math.Exp2(63)+1024, -512)},
		{"dyn_delta_oob_pos", dynSpec, makeRawDynNum(math.Exp2(53), 513)},
		{"dyn_delta_oob_neg", dynSpec, makeRawDynNum(math.Exp2(53), -513)},
		{"dyn_nan_nonzero_delta", dynSpec, makeRawDynNum(math.NaN(), 1)},
		{"dyn_inf_nonzero_delta", dynSpec, makeRawDynNum(math.Inf(1), 1)},
		{"dyn_neg_min_int_neg_delta", dynSpec, makeRawDynNum(-math.Exp2(63), -1)},
		{"dyn_tag_eof", dynSpec, []byte{0x01}},
		{"dyn_float_truncated", dynSpec, []byte{0x01, dynTagNumber, 0x80, 0x00}},
		{"dyn_delta_truncated", dynSpec, append(
			binary.BigEndian.AppendUint64([]byte{0x01, dynTagNumber}, encodeSortableFloatBits(0)),
			0x80,
		)},
		{"dyn_desc_noncanonical_frac", []KeyColumnSpec{{Dynamic: true, Desc: true, NullsFirst: true}}, func() []byte {
			b := makeRawDynNum(1.5, 1)
			for i := 1; i < len(b); i++ {
				b[i] = ^b[i]
			}
			return b
		}()},
		{"dyn_unknown_tag", dynSpec, []byte{0x01, 0xfe}},
		{"multi_col_truncated_second", []KeyColumnSpec{
			{Type: TypeBool, NullsFirst: true},
			{Type: TypeBool, NullsFirst: true},
		}, []byte{0x01, 0x01}},
	}
	for _, hc := range dynHostile {
		t.Run(hc.name, func(t *testing.T) {
			dst := []Value{IntValue(7)}
			got, err := DecodeKey(tornBytes(hc.raw), hc.specs, dst)
			if !errors.Is(err, ErrCorruptKey) {
				t.Fatalf("DecodeKey(%s) = (%v, %v), want ErrCorruptKey", hc.name, got, err)
			}
			if len(got) != 1 || got[0].Int64() != 7 {
				t.Fatalf("DecodeKey(%s) failed to rollback dst", hc.name)
			}
		})
	}
	// Invalid spec rollback.
	dst := []Value{IntValue(9)}
	got, err := DecodeKey([]byte{0x01, 0x01}, []KeyColumnSpec{{Type: TypeStruct}}, dst)
	if !errors.Is(err, ErrTypeMismatch) || len(got) != 1 || got[0].Int64() != 9 {
		t.Fatalf("DecodeKey(invalid spec) = (%v, %v), want ErrTypeMismatch + rollback", got, err)
	}
}

func TestKeyConcurrentRace(t *testing.T) {
	specs := []KeyColumnSpec{
		{Type: TypeText, Desc: false, NullsFirst: true},
		{Type: TypeInt, Desc: true, NullsFirst: false},
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Go(func() {
			vals := []Value{TextValue("user\x00key"), IntValue(int64(g))}
			for range 50 {
				k, err := EncodeKey(nil, specs, vals)
				if err != nil {
					errs <- err
					return
				}
				dec, err := DecodeKey(k, specs, nil)
				if err != nil {
					errs <- err
					return
				}
				if dec[0].Text() != vals[0].Text() || dec[1].Int64() != vals[1].Int64() {
					errs <- errors.New("decoded mismatch")
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent race error: %v", err)
	}
}

func TestDynamicExpressionKeys(t *testing.T) {
	ascSpec := []KeyColumnSpec{{Dynamic: true}}
	descSpec := []KeyColumnSpec{{Dynamic: true, Desc: true}}

	// Unified Int64 + Float64: 1 == 1.0, -0.0 == +0.0.
	kInt1, err := EncodeKey(nil, ascSpec, []Value{IntValue(1)})
	if err != nil {
		t.Fatalf("EncodeKey(Int(1)): %v", err)
	}
	kFlt1, err := EncodeKey(nil, ascSpec, []Value{FloatValue(1.0)})
	if err != nil {
		t.Fatalf("EncodeKey(Float(1.0)): %v", err)
	}
	if !bytes.Equal(kInt1, kFlt1) {
		t.Fatalf("Int(1) != Float(1.0): %x vs %x", kInt1, kFlt1)
	}
	kNegZero, err := EncodeKey(nil, ascSpec, []Value{FloatValue(math.Copysign(0, -1))})
	if err != nil {
		t.Fatalf("EncodeKey(-0.0): %v", err)
	}
	kPosZero, err := EncodeKey(nil, ascSpec, []Value{FloatValue(0)})
	if err != nil {
		t.Fatalf("EncodeKey(+0.0): %v", err)
	}
	if !bytes.Equal(kNegZero, kPosZero) {
		t.Fatalf("-0.0 != +0.0: %x vs %x", kNegZero, kPosZero)
	}

	// Strictly ordered unified numeric sequence including MinInt64, negative floats,
	// 2^53, 2^53+1, 2^53+2, MaxInt64-1, MaxInt64, +Inf, and canonical NaN.
	numAsc := []Value{
		FloatValue(math.Inf(-1)),
		IntValue(math.MinInt64),
		IntValue(math.MinInt64 + 1),
		IntValue(-5),
		FloatValue(-1.5),
		FloatValue(0.0),
		FloatValue(0.5),
		IntValue(1),
		IntValue(2),
		IntValue(1 << 53),
		IntValue((1 << 53) + 1),
		FloatValue(float64((1 << 53) + 2)),
		IntValue((1 << 53) + 3),
		FloatValue(float64((1 << 53) + 4)),
		IntValue((1 << 53) + 5),
		IntValue(math.MaxInt64 - 512),
		IntValue(math.MaxInt64 - 1),
		IntValue(math.MaxInt64),
		FloatValue(math.Exp2(63)),
		FloatValue(math.Inf(1)),
		FloatValue(math.NaN()),
	}
	for _, specs := range [][]KeyColumnSpec{ascSpec, descSpec} {
		encoded := make([][]byte, len(numAsc))
		for i, v := range numAsc {
			k, err := EncodeKey(nil, specs, []Value{v})
			if err != nil {
				t.Fatalf("EncodeKey(%v, desc=%v): %v", v, specs[0].Desc, err)
			}
			encoded[i] = k
			dec, err := DecodeKey(k, specs, nil)
			if err != nil || len(dec) != 1 {
				t.Fatalf("DecodeKey(%v, desc=%v): (%v, %v)", v, specs[0].Desc, dec, err)
			}
			if v.Type() == TypeFloat && math.IsNaN(v.Float64()) {
				if dec[0].Type() != TypeFloat || !math.IsNaN(dec[0].Float64()) {
					t.Fatalf("NaN roundtrip = %v", dec[0])
				}
			} else if v.Type() == TypeInt {
				if dec[0].Type() == TypeInt {
					if dec[0].Int64() != v.Int64() {
						t.Fatalf("int roundtrip %d != %d", dec[0].Int64(), v.Int64())
					}
				} else if dec[0].Type() == TypeFloat {
					if dec[0].Float64() != float64(v.Int64()) {
						t.Fatalf("exact float roundtrip %v != %d", dec[0].Float64(), v.Int64())
					}
				} else {
					t.Fatalf("unexpected decoded type %v", dec[0].Type())
				}
			} else if dec[0].Type() != TypeFloat || dec[0].Float64() != canonicalFloat64(v.Float64()) {
				t.Fatalf("float roundtrip %v != %v", dec[0], v)
			}
		}
		for i := range len(encoded) - 1 {
			c := bytes.Compare(encoded[i], encoded[i+1])
			want := -1
			if specs[0].Desc {
				want = 1
			}
			if c != want {
				t.Fatalf("desc=%v order mismatch idx %d (%v) vs %d (%v): cmp=%d want=%d",
					specs[0].Desc, i, numAsc[i], i+1, numAsc[i+1], c, want)
			}
		}
	}

	// Mixed dynamic scalar families roundtrip + EncodeDynamicFamilyPrefix partition check.
	u := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	mixed := []Value{
		BoolValue(true),
		IntValue(42),
		TextValue("alpha\x00beta"),
		BlobValue([]byte{0x00, 0xaa}),
		DateValue(19000),
		mustTimeKey(t, 123456),
		mustTSKey(t, 1700000000, 999),
		UUIDValue(u),
		EnumValue(3),
		NullValue(),
	}
	for _, specs := range [][]KeyColumnSpec{ascSpec, descSpec} {
		for _, v := range mixed {
			k, err := EncodeKey(nil, specs, []Value{v})
			if err != nil {
				t.Fatalf("EncodeKey(mixed %v): %v", v.Type(), err)
			}
			dec, err := DecodeKey(k, specs, nil)
			if err != nil || len(dec) != 1 {
				t.Fatalf("DecodeKey(mixed %v): (%v, %v)", v.Type(), dec, err)
			}
			wantSpec := specs[0]
			if v.Type() == TypeInt {
				wantSpec.Type = TypeFloat
				assertValuesEqualForKey(t, wantSpec, dec[0], FloatValue(float64(v.Int64())))
			} else {
				wantSpec.Type = v.Type()
				assertValuesEqualForKey(t, wantSpec, dec[0], v)
			}
			if !v.IsNull() {
				vt := v.Type()
				loPfx, hiPfx, ok := EncodeDynamicFamilyPrefix(specs[0], vt)
				if !ok {
					t.Fatalf("EncodeDynamicFamilyPrefix(%v) failed", vt)
				}
				if bytes.Compare(k, loPfx) < 0 || bytes.Compare(k, hiPfx) >= 0 {
					t.Fatalf("key %x outside family prefix [%x, %x) for %v (desc=%v)",
						k, loPfx, hiPfx, vt, specs[0].Desc)
				}
			}
		}
	}

	// Non-orderable types (JSON, Struct) must be rejected under Dynamic: true.
	jb, _ := JSONTextValue([]byte(`{"a":1}`))
	for _, bad := range []Value{jb, StructValue([]Value{IntValue(1)})} {
		if _, err := EncodeKey(nil, ascSpec, []Value{bad}); err == nil {
			t.Fatalf("expected error encoding %v under Dynamic: true", bad.Type())
		}
	}
}
