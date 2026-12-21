package valcmp_test

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func TestTriBool(t *testing.T) {
	cases := []struct {
		a, b  valcmp.TriBool
		and   valcmp.TriBool
		or    valcmp.TriBool
		notA  valcmp.TriBool
		trueA bool
		valA  bool
		okA   bool
	}{
		{valcmp.TriFalse, valcmp.TriFalse, valcmp.TriFalse, valcmp.TriFalse, valcmp.TriTrue, false, false, true},
		{valcmp.TriFalse, valcmp.TriTrue, valcmp.TriFalse, valcmp.TriTrue, valcmp.TriTrue, false, false, true},
		{valcmp.TriFalse, valcmp.TriUnknown, valcmp.TriFalse, valcmp.TriUnknown, valcmp.TriTrue, false, false, true},
		{valcmp.TriTrue, valcmp.TriFalse, valcmp.TriFalse, valcmp.TriTrue, valcmp.TriFalse, true, true, true},
		{valcmp.TriTrue, valcmp.TriTrue, valcmp.TriTrue, valcmp.TriTrue, valcmp.TriFalse, true, true, true},
		{valcmp.TriTrue, valcmp.TriUnknown, valcmp.TriUnknown, valcmp.TriTrue, valcmp.TriFalse, true, true, true},
		{
			valcmp.TriUnknown,
			valcmp.TriFalse,
			valcmp.TriFalse,
			valcmp.TriUnknown,
			valcmp.TriUnknown,
			false,
			false,
			false,
		},
		{valcmp.TriUnknown, valcmp.TriTrue, valcmp.TriUnknown, valcmp.TriTrue, valcmp.TriUnknown, false, false, false},
		{
			valcmp.TriUnknown,
			valcmp.TriUnknown,
			valcmp.TriUnknown,
			valcmp.TriUnknown,
			valcmp.TriUnknown,
			false,
			false,
			false,
		},
	}

	for _, tc := range cases {
		if tc.a.String() == "" {
			t.Fatalf("empty String() for %v", tc.a)
		}
		if got := tc.a.And(tc.b); got != tc.and {
			t.Fatalf("%v.And(%v) = %v, want %v", tc.a, tc.b, got, tc.and)
		}
		if got := tc.a.Or(tc.b); got != tc.or {
			t.Fatalf("%v.Or(%v) = %v, want %v", tc.a, tc.b, got, tc.or)
		}
		if got := tc.a.Not(); got != tc.notA {
			t.Fatalf("%v.Not() = %v, want %v", tc.a, got, tc.notA)
		}
		if got := tc.a.IsTrue(); got != tc.trueA {
			t.Fatalf("%v.IsTrue() = %v, want %v", tc.a, got, tc.trueA)
		}
		val, ok := tc.a.Bool()
		if val != tc.valA || ok != tc.okA {
			t.Fatalf("%v.Bool() = (%v, %v), want (%v, %v)", tc.a, val, ok, tc.valA, tc.okA)
		}
	}
}

func TestCompare3VL_MixedNumericAndEdgeFloats(t *testing.T) {
	const pow53 = int64(1) << 53 // 9007199254740992
	sNaN := math.Float64frombits(0x7ff0000000000001)

	tests := []struct {
		name    string
		a, b    record.Value
		wantTri valcmp.TriBool
		wantCmp int
	}{
		{"null_left", record.NullValue(), record.IntValue(1), valcmp.TriUnknown, 0},
		{"null_right", record.IntValue(1), record.NullValue(), valcmp.TriUnknown, 0},
		{"null_both", record.NullValue(), record.NullValue(), valcmp.TriUnknown, 0},

		{"int_float_eq", record.IntValue(42), record.FloatValue(42.0), valcmp.TriTrue, 0},
		{"float_int_eq", record.FloatValue(42.0), record.IntValue(42), valcmp.TriTrue, 0},
		{"zero_neg_zero", record.FloatValue(math.Copysign(0, -1)), record.FloatValue(0.0), valcmp.TriTrue, 0},
		{"int_zero_neg_zero", record.IntValue(0), record.FloatValue(math.Copysign(0, -1)), valcmp.TriTrue, 0},

		// 2^53 precision boundaries: int64(2^53+1) > float64(2^53).
		{
			"pow53_plus1_gt_float_pow53",
			record.IntValue(pow53 + 1),
			record.FloatValue(float64(pow53)),
			valcmp.TriFalse,
			1,
		},
		{
			"float_pow53_lt_pow53_plus1",
			record.FloatValue(float64(pow53)),
			record.IntValue(pow53 + 1),
			valcmp.TriFalse,
			-1,
		},
		{"pow53_eq_float_pow53", record.IntValue(pow53), record.FloatValue(float64(pow53)), valcmp.TriTrue, 0},
		{
			"pow53_minus1_lt_float_pow53",
			record.IntValue(pow53 - 1),
			record.FloatValue(float64(pow53)),
			valcmp.TriFalse,
			-1,
		},

		// MaxInt64 / MinInt64 vs float64 boundaries.
		{
			"max_int64_lt_float_max_int64",
			record.IntValue(math.MaxInt64),
			record.FloatValue(float64(math.MaxInt64)),
			valcmp.TriFalse,
			-1,
		},
		{
			"max_int64_gt_nextafter_2p63",
			record.IntValue(math.MaxInt64),
			record.FloatValue(math.Nextafter(0x1p63, 0)),
			valcmp.TriFalse,
			1,
		},
		{
			"min_int64_eq_float_min_int64",
			record.IntValue(math.MinInt64),
			record.FloatValue(float64(math.MinInt64)),
			valcmp.TriTrue,
			0,
		},
		{
			"min_int64_plus1_gt_float_min_int64",
			record.IntValue(math.MinInt64 + 1),
			record.FloatValue(float64(math.MinInt64)),
			valcmp.TriFalse,
			1,
		},
		{
			"min_int64_gt_nextafter_below",
			record.IntValue(math.MinInt64),
			record.FloatValue(math.Nextafter(-0x1p63, math.Inf(-1))),
			valcmp.TriFalse,
			1,
		},

		// Subnormals and fractions.
		{"zero_lt_subnormal", record.IntValue(0), record.FloatValue(math.SmallestNonzeroFloat64), valcmp.TriFalse, -1},
		{
			"zero_gt_neg_subnormal",
			record.IntValue(0),
			record.FloatValue(-math.SmallestNonzeroFloat64),
			valcmp.TriFalse,
			1,
		},
		{
			"neg1_lt_neg_subnormal",
			record.IntValue(-1),
			record.FloatValue(-math.SmallestNonzeroFloat64),
			valcmp.TriFalse,
			-1,
		},
		{"int5_lt_5_5", record.IntValue(5), record.FloatValue(5.5), valcmp.TriFalse, -1},
		{"int6_gt_5_5", record.IntValue(6), record.FloatValue(5.5), valcmp.TriFalse, 1},
		{"neg6_lt_neg5_5", record.IntValue(-6), record.FloatValue(-5.5), valcmp.TriFalse, -1},
		{"neg5_gt_neg5_5", record.IntValue(-5), record.FloatValue(-5.5), valcmp.TriFalse, 1},

		// +/-Inf and canonical PostgreSQL NaN (NaN == NaN > +Inf).
		{"int_lt_pos_inf", record.IntValue(math.MaxInt64), record.FloatValue(math.Inf(1)), valcmp.TriFalse, -1},
		{"int_gt_neg_inf", record.IntValue(math.MinInt64), record.FloatValue(math.Inf(-1)), valcmp.TriFalse, 1},
		{"pos_inf_lt_nan", record.FloatValue(math.Inf(1)), record.FloatValue(math.NaN()), valcmp.TriFalse, -1},
		{"int_lt_nan", record.IntValue(math.MaxInt64), record.FloatValue(math.NaN()), valcmp.TriFalse, -1},
		{"nan_gt_pos_inf", record.FloatValue(sNaN), record.FloatValue(math.Inf(1)), valcmp.TriFalse, 1},
		{"snan_eq_qnan", record.FloatValue(sNaN), record.FloatValue(math.NaN()), valcmp.TriTrue, 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tri, c, err := valcmp.Compare3VL(tc.a, tc.b, valcmp.CompareOptions{})
			if err != nil {
				t.Fatalf("Compare3VL unexpected err: %v", err)
			}
			if tri != tc.wantTri || c != tc.wantCmp {
				t.Fatalf("Compare3VL = (%v, %d), want (%v, %d)", tri, c, tc.wantTri, tc.wantCmp)
			}
		})
	}
}

func TestCompareAllTypesAndErrors(t *testing.T) {
	tm1, _ := record.TimeValue(100)
	tm2, _ := record.TimeValue(200)
	ts1, _ := record.TimestampValue(1000, 10)
	ts2, _ := record.TimestampValue(1000, 20)
	ts3, _ := record.TimestampValue(1001, 5)
	u1 := record.UUIDValue([16]byte{1})
	u2 := record.UUIDValue([16]byte{2})
	jInt, _ := record.JSONTextValue([]byte(`{"a":42}`))
	jFloat, _ := record.JSONTextValue([]byte(`{"a":42.0}`))
	jOther, _ := record.JSONTextValue([]byte(`{"a":43}`))

	orderedPairs := []struct {
		name string
		lo   record.Value
		hi   record.Value
	}{
		{"bool", record.BoolValue(false), record.BoolValue(true)},
		{"int", record.IntValue(-5), record.IntValue(5)},
		{"float", record.FloatValue(-1.5), record.FloatValue(1.5)},
		{"text", record.TextValue("alpha"), record.TextValue("beta")},
		{"blob", record.BlobValue([]byte{0x01}), record.BlobValue([]byte{0x02})},
		{"date", record.DateValue(-1), record.DateValue(1)},
		{"time", tm1, tm2},
		{"timestamp_ns", ts1, ts2},
		{"timestamp_sec", ts2, ts3},
		{"uuid", u1, u2},
		{"enum", record.EnumValue(-2), record.EnumValue(3)},
		{
			"struct",
			record.StructValue([]record.Value{record.IntValue(1), record.TextValue("a")}),
			record.StructValue([]record.Value{record.IntValue(1), record.TextValue("b")}),
		},
		{"json", jInt, jOther},
	}

	for _, tc := range orderedPairs {
		t.Run(tc.name, func(t *testing.T) {
			if tri, c, err := valcmp.Compare3VL(
				tc.lo,
				tc.hi,
				valcmp.CompareOptions{},
			); err != nil || tri != valcmp.TriFalse ||
				c != -1 {
				t.Fatalf("Compare3VL(lo, hi) = (%v, %d, %v), want (false, -1, nil)", tri, c, err)
			}
			if tri, c, err := valcmp.Compare3VL(
				tc.hi,
				tc.lo,
				valcmp.CompareOptions{},
			); err != nil || tri != valcmp.TriFalse ||
				c != 1 {
				t.Fatalf("Compare3VL(hi, lo) = (%v, %d, %v), want (false, 1, nil)", tri, c, err)
			}
			if tri, c, err := valcmp.Compare3VL(
				tc.lo,
				tc.lo,
				valcmp.CompareOptions{},
			); err != nil || tri != valcmp.TriTrue ||
				c != 0 {
				t.Fatalf("Compare3VL(lo, lo) = (%v, %d, %v), want (true, 0, nil)", tri, c, err)
			}
			if c, err := valcmp.CompareOrder(tc.lo, tc.hi, valcmp.OrderOptions{Desc: true}); err != nil || c != 1 {
				t.Fatalf("CompareOrder Desc = (%d, %v), want (1, nil)", c, err)
			}
		})
	}

	// JSON numeric equivalence: {"a":42} == {"a":42.0}.
	if tri, c, err := valcmp.Compare3VL(
		jInt,
		jFloat,
		valcmp.CompareOptions{},
	); err != nil || tri != valcmp.TriTrue ||
		c != 0 {
		t.Fatalf("JSON 42 vs 42.0 Compare3VL = (%v, %d, %v), want (true, 0, nil)", tri, c, err)
	}

	// Struct with NULL semantics.
	sNull1 := record.StructValue([]record.Value{record.NullValue(), record.IntValue(1)})
	sNull2 := record.StructValue([]record.Value{record.NullValue(), record.IntValue(2)})
	s1Null := record.StructValue([]record.Value{record.IntValue(1), record.NullValue()})
	s2Null := record.StructValue([]record.Value{record.IntValue(2), record.NullValue()})

	if tri, err := valcmp.Equal3VL(sNull1, sNull2, valcmp.CompareOptions{}); err != nil || tri != valcmp.TriFalse {
		t.Fatalf("Equal3VL((NULL,1), (NULL,2)) = (%v, %v), want (false, nil)", tri, err)
	}
	if tri, err := valcmp.Equal3VL(s1Null, s1Null, valcmp.CompareOptions{}); err != nil || tri != valcmp.TriUnknown {
		t.Fatalf("Equal3VL((1,NULL), (1,NULL)) = (%v, %v), want (unknown, nil)", tri, err)
	}
	if tri, c, err := valcmp.Compare3VL(
		s1Null,
		s2Null,
		valcmp.CompareOptions{},
	); err != nil || tri != valcmp.TriFalse ||
		c != -1 {
		t.Fatalf("Compare3VL((1,NULL), (2,NULL)) = (%v, %d, %v), want (false, -1, nil)", tri, c, err)
	}
	if tri, _, err := valcmp.Compare3VL(
		sNull1,
		sNull2,
		valcmp.CompareOptions{},
	); err != nil ||
		tri != valcmp.TriUnknown {
		t.Fatalf("Compare3VL((NULL,1), (NULL,2)) = (%v, %v), want unknown", tri, err)
	}

	// EnumID mismatch rejection.
	if _, _, err := valcmp.Compare3VL(
		record.EnumValue(1), record.EnumValue(1),
		valcmp.CompareOptions{LeftEnumID: 10, RightEnumID: 20},
	); err == nil {
		t.Fatal("expected error for mismatched EnumIDs")
	}
	if _, err := valcmp.CompareOrder(
		record.EnumValue(1), record.EnumValue(1),
		valcmp.OrderOptions{LeftEnumID: 10, RightEnumID: 20},
	); err == nil {
		t.Fatal("expected CompareOrder error for mismatched EnumIDs")
	}

	// Incompatible non-numeric types.
	if _, _, err := valcmp.Compare3VL(record.IntValue(1), record.TextValue("1"), valcmp.CompareOptions{}); err == nil {
		t.Fatal("expected error comparing int and text")
	}
	if _, _, err := valcmp.Compare3VL(record.DateValue(1), ts1, valcmp.CompareOptions{}); err == nil {
		t.Fatal("expected error comparing date and timestamp")
	}

	// OrderOptions NullsFirst / Desc.
	if c, err := valcmp.CompareOrder(
		record.NullValue(),
		record.IntValue(1),
		valcmp.OrderOptions{NullsFirst: true},
	); err != nil ||
		c != -1 {
		t.Fatalf("NullsFirst CompareOrder = (%d, %v), want (-1, nil)", c, err)
	}
	if c, err := valcmp.CompareOrder(
		record.NullValue(),
		record.IntValue(1),
		valcmp.OrderOptions{NullsFirst: false},
	); err != nil ||
		c != 1 {
		t.Fatalf("NullsLast CompareOrder = (%d, %v), want (1, nil)", c, err)
	}
	if c, err := valcmp.CompareOrder(
		s1Null,
		s2Null,
		valcmp.OrderOptions{Desc: true, NullsFirst: true},
	); err != nil ||
		c != 1 {
		t.Fatalf("Struct Desc CompareOrder = (%d, %v), want (1, nil)", c, err)
	}
	// Verify NullsFirst is never inverted inside TypeStruct under Desc: true.
	sOneNull := record.StructValue([]record.Value{record.IntValue(1), record.NullValue()})
	sOneTwo := record.StructValue([]record.Value{record.IntValue(1), record.IntValue(2)})
	sOneThree := record.StructValue([]record.Value{record.IntValue(1), record.IntValue(3)})
	orderChecks := []struct {
		name string
		a, b record.Value
		opts valcmp.OrderOptions
		want int
	}{
		{"desc_nulls_first_null_vs_val", sOneNull, sOneTwo, valcmp.OrderOptions{Desc: true, NullsFirst: true}, -1},
		{"desc_nulls_first_val_vs_null", sOneTwo, sOneNull, valcmp.OrderOptions{Desc: true, NullsFirst: true}, 1},
		{"desc_nulls_first_3_vs_2", sOneThree, sOneTwo, valcmp.OrderOptions{Desc: true, NullsFirst: true}, -1},
		{"desc_nulls_last_null_vs_val", sOneNull, sOneTwo, valcmp.OrderOptions{Desc: true, NullsFirst: false}, 1},
		{"desc_nulls_last_val_vs_null", sOneTwo, sOneNull, valcmp.OrderOptions{Desc: true, NullsFirst: false}, -1},
		{"asc_nulls_first_null_vs_val", sOneNull, sOneTwo, valcmp.OrderOptions{Desc: false, NullsFirst: true}, -1},
		{"asc_nulls_last_null_vs_val", sOneNull, sOneTwo, valcmp.OrderOptions{Desc: false, NullsFirst: false}, 1},
	}
	for _, oc := range orderChecks {
		got, err := valcmp.CompareOrder(oc.a, oc.b, oc.opts)
		if err != nil || got != oc.want {
			t.Fatalf("%s: CompareOrder = (%d, %v), want (%d, nil)", oc.name, got, err, oc.want)
		}
	}

	// Toast values must be detoasted before comparison or hashing.
	toastVal, err := record.ToastValue(
		record.TypeText,
		record.ToastPointer{FirstPageID: 2, TotalByteLen: 100, ChunkCount: 1},
	)
	if err != nil {
		t.Fatalf("ToastValue err: %v", err)
	}
	if _, _, err := valcmp.Compare3VL(toastVal, record.TextValue("a"), valcmp.CompareOptions{}); err == nil {
		t.Fatal("expected error comparing toast value")
	}
	if _, err := valcmp.HashValue(1, toastVal); err == nil {
		t.Fatal("expected error hashing toast value")
	}
}

func TestHashValue_ConsistencyAndPrecision(t *testing.T) {
	const seed = uint64(0x9e3779b97f4a7c15)
	const pow53 = int64(1) << 53

	jInt, _ := record.JSONTextValue([]byte(`{"k":42,"z":-0}`))
	jFloat, _ := record.JSONTextValue([]byte(`{"k":42.0,"z":0.0}`))
	sNaN := math.Float64frombits(0x7ff0000000000001)

	equalPairs := [][2]record.Value{
		{record.NullValue(), record.NullValue()},
		{record.IntValue(0), record.FloatValue(math.Copysign(0, -1))},
		{record.FloatValue(0.0), record.FloatValue(math.Copysign(0, -1))},
		{record.IntValue(42), record.FloatValue(42.0)},
		{record.IntValue(pow53), record.FloatValue(float64(pow53))},
		{record.IntValue(math.MinInt64), record.FloatValue(float64(math.MinInt64))},
		{record.FloatValue(sNaN), record.FloatValue(math.NaN())},
		{jInt, jFloat},
		{
			record.StructValue([]record.Value{record.IntValue(42), record.NullValue()}),
			record.StructValue([]record.Value{record.FloatValue(42.0), record.NullValue()}),
		},
	}

	for i, pair := range equalPairs {
		c, err := valcmp.CompareOrder(pair[0], pair[1], valcmp.OrderOptions{})
		if err != nil || c != 0 {
			t.Fatalf("pair %d CompareOrder = (%d, %v), want (0, nil)", i, c, err)
		}
		h0, err := valcmp.HashValue(seed, pair[0])
		if err != nil {
			t.Fatalf("pair %d HashValue[0] err: %v", i, err)
		}
		h1, err := valcmp.HashValue(seed, pair[1])
		if err != nil {
			t.Fatalf("pair %d HashValue[1] err: %v", i, err)
		}
		if h0 != h1 {
			t.Fatalf("pair %d hash mismatch: %#x != %#x", i, h0, h1)
		}
	}

	// Distinct large integers must not alias in float64 conversion.
	hPow53, _ := valcmp.HashValue(seed, record.IntValue(pow53))
	hPow53Plus1, _ := valcmp.HashValue(seed, record.IntValue(pow53+1))
	if hPow53 == hPow53Plus1 {
		t.Fatalf("2^53 and 2^53+1 aliased to identical hash %#x", hPow53)
	}
	hMaxInt, _ := valcmp.HashValue(seed, record.IntValue(math.MaxInt64))
	hFloat2p63, _ := valcmp.HashValue(seed, record.FloatValue(float64(math.MaxInt64)))
	if hMaxInt == hFloat2p63 {
		t.Fatalf("MaxInt64 and 2^63 float aliased to identical hash %#x", hMaxInt)
	}

	// Deterministic hashing across all 12 types & JSONB kinds.
	tm, _ := record.TimeValue(987654321)
	ts, _ := record.TimestampValue(1700000000, 123456)
	jComplexA, _ := record.JSONTextValue(
		[]byte(`{"a":[null,false,true,12,"hello world long string",{"x":1.5}],"b":9007199254740992}`),
	)
	jComplexB, _ := record.JSONTextValue(
		[]byte(`{"b":9007199254740992.0,"a":[null,false,true,12.0,"hello world long string",{"x":1.5}]}`),
	)
	jComplexC, _ := record.JSONTextValue(
		[]byte(`{"a":[null,false,true,12,"hello world long string",{"x":1.5},2],"b":9007199254740992}`),
	)

	if c, err := valcmp.CompareOrder(jComplexA, jComplexB, valcmp.OrderOptions{}); err != nil || c != 0 {
		t.Fatalf("complex JSON equal failed: (%d, %v)", c, err)
	}
	ha, err := valcmp.HashValue(seed, jComplexA)
	if err != nil {
		t.Fatalf("HashValue jComplexA err: %v", err)
	}
	hb, err := valcmp.HashValue(seed, jComplexB)
	if err != nil {
		t.Fatalf("HashValue jComplexB err: %v", err)
	}
	if ha != hb {
		t.Fatalf("complex JSON hash mismatch: %#x != %#x", ha, hb)
	}
	if c, err := valcmp.CompareOrder(jComplexA, jComplexC, valcmp.OrderOptions{}); err != nil || c >= 0 {
		t.Fatalf("complex JSON array length compare = (%d, %v), want < 0", c, err)
	}

	allTypes := []record.Value{
		record.BoolValue(false),
		record.BoolValue(true),
		record.TextValue("a very long string exceeding eight bytes!"),
		record.BlobValue([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}),
		record.DateValue(20000),
		tm,
		ts,
		record.UUIDValue([16]byte{9, 8, 7, 6}),
		record.EnumValue(11),
	}
	for i, v := range allTypes {
		h1, err := valcmp.HashValue(seed, v)
		if err != nil {
			t.Fatalf("HashValue[%d] err: %v", i, err)
		}
		h2, err := valcmp.HashValue(seed+1, v)
		if err != nil {
			t.Fatalf("HashValue[%d] seed+1 err: %v", i, err)
		}
		if h1 == h2 {
			t.Fatalf("HashValue[%d] ignored seed change", i)
		}
	}

	// JSONB ordering across all JSONB types.
	jsonOrder := []string{`null`, `false`, `true`, `10`, `10.5`, `"abc"`, `[1]`, `[1,2]`, `{"a":1}`, `{"a":1,"b":2}`}
	for i := range len(jsonOrder) - 1 {
		ja, _ := record.JSONTextValue([]byte(jsonOrder[i]))
		jb, _ := record.JSONTextValue([]byte(jsonOrder[i+1]))
		if tri, c, err := valcmp.Compare3VL(
			ja,
			jb,
			valcmp.CompareOptions{},
		); err != nil || tri != valcmp.TriFalse ||
			c != -1 {
			t.Fatalf("JSON %s < %s got (%v, %d, %v)", jsonOrder[i], jsonOrder[i+1], tri, c, err)
		}
	}
}

func TestNarrowNumericBound(t *testing.T) {
	const pow53 = int64(1) << 53
	i64 := func(v int64) *int64 { return &v }

	tests := []struct {
		name string
		op   valcmp.CompareOp
		val  record.Value
		want valcmp.NumericBound
	}{
		{"null", valcmp.OpEq, record.NullValue(), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{"eq_5_5", valcmp.OpEq, record.FloatValue(5.5), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{
			"eq_5_0",
			valcmp.OpEq,
			record.FloatValue(5.0),
			valcmp.NumericBound{
				Kind:           valcmp.BoundExact,
				Lower:          i64(5),
				LowerInclusive: true,
				Upper:          i64(5),
				UpperInclusive: true,
			},
		},
		{
			"eq_neg_zero",
			valcmp.OpEq,
			record.FloatValue(math.Copysign(0, -1)),
			valcmp.NumericBound{
				Kind:           valcmp.BoundExact,
				Lower:          i64(0),
				LowerInclusive: true,
				Upper:          i64(0),
				UpperInclusive: true,
			},
		},
		{
			"gt_5_2",
			valcmp.OpGt,
			record.FloatValue(5.2),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Lower: i64(6), LowerInclusive: true},
		},
		{
			"lte_5_8",
			valcmp.OpLte,
			record.FloatValue(5.8),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Upper: i64(5), UpperInclusive: true},
		},
		{
			"lt_neg0_5",
			valcmp.OpLt,
			record.FloatValue(-0.5),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Upper: i64(-1), UpperInclusive: true},
		},
		{
			"gt_neg0_5",
			valcmp.OpGt,
			record.FloatValue(-0.5),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Lower: i64(0), LowerInclusive: true},
		},
		{"gt_1e30", valcmp.OpGt, record.FloatValue(1e30), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{"lt_1e30", valcmp.OpLt, record.FloatValue(1e30), valcmp.NumericBound{Kind: valcmp.BoundAll}},
		{"lt_nan", valcmp.OpLt, record.FloatValue(math.NaN()), valcmp.NumericBound{Kind: valcmp.BoundAll}},
		{"gt_nan", valcmp.OpGt, record.FloatValue(math.NaN()), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{"eq_nan", valcmp.OpEq, record.FloatValue(math.NaN()), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{"lt_pos_inf", valcmp.OpLt, record.FloatValue(math.Inf(1)), valcmp.NumericBound{Kind: valcmp.BoundAll}},
		{"gt_neg_inf", valcmp.OpGt, record.FloatValue(math.Inf(-1)), valcmp.NumericBound{Kind: valcmp.BoundAll}},
		{"lt_min_int64", valcmp.OpLt, record.IntValue(math.MinInt64), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{"gt_max_int64", valcmp.OpGt, record.IntValue(math.MaxInt64), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{
			"eq_float_max_int64",
			valcmp.OpEq,
			record.FloatValue(float64(math.MaxInt64)),
			valcmp.NumericBound{Kind: valcmp.BoundEmpty},
		},
		{
			"lt_float_max_int64",
			valcmp.OpLt,
			record.FloatValue(float64(math.MaxInt64)),
			valcmp.NumericBound{Kind: valcmp.BoundAll},
		},
		{
			"gt_below_min_int64",
			valcmp.OpGt,
			record.FloatValue(math.Nextafter(-0x1p63, math.Inf(-1))),
			valcmp.NumericBound{Kind: valcmp.BoundAll},
		},
		{
			"eq_pow53_float",
			valcmp.OpEq,
			record.FloatValue(float64(pow53)),
			valcmp.NumericBound{
				Kind:           valcmp.BoundExact,
				Lower:          i64(pow53),
				LowerInclusive: true,
				Upper:          i64(pow53),
				UpperInclusive: true,
			},
		},
		{
			"gt_pow53_nextup",
			valcmp.OpGt,
			record.FloatValue(math.Nextafter(float64(pow53), math.Inf(1))),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Lower: i64(pow53 + 3), LowerInclusive: true},
		},
		{
			"gt_pow53_int_plus1",
			valcmp.OpGt,
			record.IntValue(pow53 + 1),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Lower: i64(pow53 + 2), LowerInclusive: true},
		},
		{"neq_5_5", valcmp.OpNeq, record.FloatValue(5.5), valcmp.NumericBound{Kind: valcmp.BoundAll}},
		{"neq_5", valcmp.OpNeq, record.IntValue(5), valcmp.NumericBound{Kind: valcmp.BoundAll}},
		{
			"lte_5",
			valcmp.OpLte,
			record.IntValue(5),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Upper: i64(5), UpperInclusive: true},
		},
		{
			"gte_5",
			valcmp.OpGte,
			record.IntValue(5),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Lower: i64(5), LowerInclusive: true},
		},
		{
			"lt_5",
			valcmp.OpLt,
			record.IntValue(5),
			valcmp.NumericBound{Kind: valcmp.BoundRange, Upper: i64(4), UpperInclusive: true},
		},
		{"lt_neg_inf", valcmp.OpLt, record.FloatValue(math.Inf(-1)), valcmp.NumericBound{Kind: valcmp.BoundEmpty}},
		{
			"eq_min_int64_float",
			valcmp.OpEq,
			record.FloatValue(float64(math.MinInt64)),
			valcmp.NumericBound{
				Kind:           valcmp.BoundExact,
				Lower:          i64(math.MinInt64),
				LowerInclusive: true,
				Upper:          i64(math.MinInt64),
				UpperInclusive: true,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := valcmp.NarrowNumericBound(tc.op, tc.val)
			if err != nil {
				t.Fatalf("NarrowNumericBound err: %v", err)
			}
			if got.Kind != tc.want.Kind ||
				got.LowerInclusive != tc.want.LowerInclusive ||
				got.UpperInclusive != tc.want.UpperInclusive ||
				!intPtrEqual(got.Lower, tc.want.Lower) ||
				!intPtrEqual(got.Upper, tc.want.Upper) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	if _, err := valcmp.NarrowNumericBound(valcmp.OpEq, record.TextValue("123")); err == nil {
		t.Fatal("expected error narrowing non-numeric bound")
	}
	if _, err := valcmp.NarrowNumericBound(valcmp.CompareOp(99), record.IntValue(1)); err == nil {
		t.Fatal("expected error for invalid CompareOp")
	}
}

func intPtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func tornBuf(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func TestCompareJSONB_HostileDAGAndMalformed(t *testing.T) {
	// Construct a 20-level aliased JSONB DAG (both slots point to the same child).
	leaf := []byte{0x00} // jsonbNull
	cur := leaf
	for range 20 {
		elemOff := uint32(9 + 2*8)
		elemLen := uint32(len(cur))
		totalLen := elemOff + elemLen
		node := make([]byte, totalLen)
		node[0] = 0x05 // jsonbArray
		binary.LittleEndian.PutUint32(node[1:5], totalLen)
		binary.LittleEndian.PutUint32(node[5:9], 2)
		binary.LittleEndian.PutUint32(node[9:13], elemOff)
		binary.LittleEndian.PutUint32(node[13:17], elemLen)
		binary.LittleEndian.PutUint32(node[17:21], elemOff)
		binary.LittleEndian.PutUint32(node[21:25], elemLen)
		copy(node[elemOff:], cur)
		cur = node
	}
	schema, err := record.NewSchema([]record.ColumnSpec{{Name: "j", Type: record.TypeJSON}})
	if err != nil {
		t.Fatalf("NewSchema err: %v", err)
	}
	rowBuf := make([]byte, 7+len(cur))
	rowBuf[0] = 1
	binary.LittleEndian.PutUint16(rowBuf[2:4], 1)
	binary.LittleEndian.PutUint16(rowBuf[5:7], uint16(len(cur)))
	copy(rowBuf[7:], cur)
	vals, err := record.DecodeRow(tornBuf(rowBuf), schema, nil)
	if err != nil {
		t.Fatalf("DecodeRow err: %v", err)
	}
	dagVal := vals[0]
	validArr, _ := record.JSONTextValue([]byte(`[null, null]`))
	if _, _, err := valcmp.Compare3VL(
		dagVal,
		validArr,
		valcmp.CompareOptions{},
	); !errors.Is(
		err,
		record.ErrInvalidJSONB,
	) {
		t.Fatalf("Compare3VL(aliased DAG) = %v, want ErrInvalidJSONB", err)
	}
	if _, err := valcmp.HashValue(1, dagVal); !errors.Is(err, record.ErrInvalidJSONB) {
		t.Fatalf("HashValue(aliased DAG) = %v, want ErrInvalidJSONB", err)
	}

	// Hostile object with overlapping spans.
	obj := make([]byte, 9+32+2)
	obj[0] = 0x06
	binary.LittleEndian.PutUint32(obj[1:5], uint32(len(obj)))
	binary.LittleEndian.PutUint32(obj[5:9], 2)
	binary.LittleEndian.PutUint32(obj[9:13], 41)
	binary.LittleEndian.PutUint32(obj[13:17], 1)
	binary.LittleEndian.PutUint32(obj[17:21], 42)
	binary.LittleEndian.PutUint32(obj[21:25], 1)
	binary.LittleEndian.PutUint32(obj[25:29], 41)
	binary.LittleEndian.PutUint32(obj[29:33], 1)
	binary.LittleEndian.PutUint32(obj[33:37], 42)
	binary.LittleEndian.PutUint32(obj[37:41], 1)
	obj[41] = 'a'
	obj[42] = 0x00
	rowObj := make([]byte, 7+len(obj))
	rowObj[0] = 1
	binary.LittleEndian.PutUint16(rowObj[2:4], 1)
	binary.LittleEndian.PutUint16(rowObj[5:7], uint16(len(obj)))
	copy(rowObj[7:], obj)
	objVals, err := record.DecodeRow(tornBuf(rowObj), schema, nil)
	if err != nil {
		t.Fatalf("DecodeRow obj err: %v", err)
	}
	validObj, _ := record.JSONTextValue([]byte(`{"a":null}`))
	if _, _, err := valcmp.Compare3VL(
		objVals[0],
		validObj,
		valcmp.CompareOptions{},
	); !errors.Is(
		err,
		record.ErrInvalidJSONB,
	) {
		t.Fatalf("Compare3VL(aliased object) = %v, want ErrInvalidJSONB", err)
	}
	if _, err := valcmp.HashValue(1, objVals[0]); !errors.Is(err, record.ErrInvalidJSONB) {
		t.Fatalf("HashValue(aliased object) = %v, want ErrInvalidJSONB", err)
	}

	// Additional hostile cases: truncated buffer, unknown tag, NaN/Inf, depth > MaxJSONBDepth.
	badPayloads := [][]byte{
		{0x03, 1, 2, 3},                // truncated number
		{0x7f},                         // unknown tag
		{0x04, 10, 0, 0, 0, 'a'},       // string length mismatch
		{0x05, 9, 0, 0, 0, 1, 0, 0, 0}, // array count exceeds totalLen
		func() []byte {
			b := make([]byte, 9)
			b[0] = 0x03
			binary.LittleEndian.PutUint64(b[1:9], math.Float64bits(math.NaN()))
			return b
		}(),
		func() []byte {
			b := make([]byte, 9)
			b[0] = 0x03
			binary.LittleEndian.PutUint64(b[1:9], math.Float64bits(math.Inf(1)))
			return b
		}(),
	}
	for idx, raw := range badPayloads {
		rowBad := make([]byte, 7+len(raw))
		rowBad[0] = 1
		binary.LittleEndian.PutUint16(rowBad[2:4], 1)
		binary.LittleEndian.PutUint16(rowBad[5:7], uint16(len(raw)))
		copy(rowBad[7:], raw)
		// Some fail at DecodeRow root O(1) framing; any that pass DecodeRow must fail in valcmp.
		if dv, derr := record.DecodeRow(tornBuf(rowBad), schema, nil); derr == nil {
			if _, _, err := valcmp.Compare3VL(
				dv[0],
				validObj,
				valcmp.CompareOptions{},
			); !errors.Is(
				err,
				record.ErrInvalidJSONB,
			) {
				t.Fatalf("bad[%d] Compare3VL = %v, want ErrInvalidJSONB", idx, err)
			}
			if _, err := valcmp.HashValue(1, dv[0]); !errors.Is(err, record.ErrInvalidJSONB) {
				t.Fatalf("bad[%d] HashValue = %v, want ErrInvalidJSONB", idx, err)
			}
		}
	}

	// Depth > MaxJSONBDepth (valid non-aliased chain of depth MaxJSONBDepth+2).
	deep := []byte{0x00}
	for range record.MaxJSONBDepth + 2 {
		elemOff := uint32(9 + 8)
		elemLen := uint32(len(deep))
		totalLen := elemOff + elemLen
		node := make([]byte, totalLen)
		node[0] = 0x05
		binary.LittleEndian.PutUint32(node[1:5], totalLen)
		binary.LittleEndian.PutUint32(node[5:9], 1)
		binary.LittleEndian.PutUint32(node[9:13], elemOff)
		binary.LittleEndian.PutUint32(node[13:17], elemLen)
		copy(node[elemOff:], deep)
		deep = node
	}
	rowDeep := make([]byte, 7+len(deep))
	rowDeep[0] = 1
	binary.LittleEndian.PutUint16(rowDeep[2:4], 1)
	binary.LittleEndian.PutUint16(rowDeep[5:7], uint16(len(deep)))
	copy(rowDeep[7:], deep)
	deepVals, err := record.DecodeRow(tornBuf(rowDeep), schema, nil)
	if err != nil {
		t.Fatalf("DecodeRow deep err: %v", err)
	}
	if _, _, err := valcmp.Compare3VL(
		deepVals[0],
		deepVals[0],
		valcmp.CompareOptions{},
	); !errors.Is(
		err,
		record.ErrInvalidJSONB,
	) {
		t.Fatalf("Compare3VL(deep) = %v, want ErrInvalidJSONB", err)
	}
	if _, err := valcmp.HashValue(1, deepVals[0]); !errors.Is(err, record.ErrInvalidJSONB) {
		t.Fatalf("HashValue(deep) = %v, want ErrInvalidJSONB", err)
	}

	// Invalid UTF-8 string (inside container) and object key must fail Compare3VL and HashValue with ErrInvalidJSONB.
	badStrArr := make([]byte, 9+8+6)
	badStrArr[0] = 0x05
	binary.LittleEndian.PutUint32(badStrArr[1:5], uint32(len(badStrArr)))
	binary.LittleEndian.PutUint32(badStrArr[5:9], 1)
	binary.LittleEndian.PutUint32(badStrArr[9:13], 17)
	binary.LittleEndian.PutUint32(badStrArr[13:17], 6)
	copy(badStrArr[17:], []byte{0x04, 1, 0, 0, 0, 0xff})
	rowBadStr := make([]byte, 7+len(badStrArr))
	rowBadStr[0] = 1
	binary.LittleEndian.PutUint16(rowBadStr[2:4], 1)
	binary.LittleEndian.PutUint16(rowBadStr[5:7], uint16(len(badStrArr)))
	copy(rowBadStr[7:], badStrArr)
	badStrVals, err := record.DecodeRow(tornBuf(rowBadStr), schema, nil)
	if err != nil {
		t.Fatalf("DecodeRow badStr err: %v", err)
	}
	validStrArr, _ := record.JSONTextValue([]byte(`["a"]`))
	if _, _, err := valcmp.Compare3VL(
		badStrVals[0],
		validStrArr,
		valcmp.CompareOptions{},
	); !errors.Is(err, record.ErrInvalidJSONB) ||
		!errors.Is(err, record.ErrInvalidUTF8) ||
		errors.Is(err, jsonb.ErrInvalidJSONB) {
		t.Fatalf(
			"Compare3VL(invalid utf8 string) = %v, want record.ErrInvalidJSONB+ErrInvalidUTF8 (no jsonb leak)",
			err,
		)
	}
	if _, err := valcmp.HashValue(1, badStrVals[0]); !errors.Is(err, record.ErrInvalidJSONB) ||
		!errors.Is(err, record.ErrInvalidUTF8) ||
		errors.Is(err, jsonb.ErrInvalidJSONB) {
		t.Fatalf(
			"HashValue(invalid utf8 string) = %v, want record.ErrInvalidJSONB+ErrInvalidUTF8 (no jsonb leak)",
			err,
		)
	}

	badKeyObj := make([]byte, 9+16+2)
	badKeyObj[0] = 0x06
	binary.LittleEndian.PutUint32(badKeyObj[1:5], uint32(len(badKeyObj)))
	binary.LittleEndian.PutUint32(badKeyObj[5:9], 1)
	binary.LittleEndian.PutUint32(badKeyObj[9:13], 25)
	binary.LittleEndian.PutUint32(badKeyObj[13:17], 1)
	binary.LittleEndian.PutUint32(badKeyObj[17:21], 26)
	binary.LittleEndian.PutUint32(badKeyObj[21:25], 1)
	badKeyObj[25] = 0xff
	badKeyObj[26] = 0x00
	rowBadKey := make([]byte, 7+len(badKeyObj))
	rowBadKey[0] = 1
	binary.LittleEndian.PutUint16(rowBadKey[2:4], 1)
	binary.LittleEndian.PutUint16(rowBadKey[5:7], uint16(len(badKeyObj)))
	copy(rowBadKey[7:], badKeyObj)
	badKeyVals, err := record.DecodeRow(tornBuf(rowBadKey), schema, nil)
	if err != nil {
		t.Fatalf("DecodeRow badKey err: %v", err)
	}
	if _, _, err := valcmp.Compare3VL(
		badKeyVals[0],
		validObj,
		valcmp.CompareOptions{},
	); !errors.Is(err, record.ErrInvalidJSONB) ||
		!errors.Is(err, record.ErrInvalidUTF8) ||
		errors.Is(err, jsonb.ErrInvalidJSONB) {
		t.Fatalf(
			"Compare3VL(invalid utf8 key) = %v, want record.ErrInvalidJSONB+ErrInvalidUTF8 (no jsonb leak)",
			err,
		)
	}
	if _, err := valcmp.HashValue(1, badKeyVals[0]); !errors.Is(err, record.ErrInvalidJSONB) ||
		!errors.Is(err, record.ErrInvalidUTF8) ||
		errors.Is(err, jsonb.ErrInvalidJSONB) {
		t.Fatalf(
			"HashValue(invalid utf8 key) = %v, want record.ErrInvalidJSONB+ErrInvalidUTF8 (no jsonb leak)",
			err,
		)
	}
}
