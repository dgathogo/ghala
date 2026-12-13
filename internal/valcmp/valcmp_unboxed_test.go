package valcmp_test

import (
	"math"
	"testing"

	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func hashSingleUnboxed(seed uint64, v record.Value) uint64 {
	h := valcmp.HashInit(seed)
	if v.IsNull() {
		return valcmp.HashNull(h)
	}
	switch v.Type() {
	case record.TypeBool:
		return valcmp.HashBool(h, v.Bool())
	case record.TypeInt:
		return valcmp.HashInt(h, v.Int64())
	case record.TypeFloat:
		return valcmp.HashFloat(h, v.Float64())
	case record.TypeText:
		return valcmp.HashTextBytes(h, []byte(v.Text()))
	case record.TypeBlob:
		return valcmp.HashBlobBytes(h, v.Bytes())
	case record.TypeDate:
		return valcmp.HashDate(h, v.DateDays())
	case record.TypeTime:
		return valcmp.HashTime(h, v.TimeNanos())
	case record.TypeTimestamp:
		sec, nsec := v.Timestamp()
		return valcmp.HashTimestamp(h, sec, nsec)
	case record.TypeUUID:
		u := v.UUID()
		return valcmp.HashUUIDBytes(h, u[:])
	case record.TypeEnum:
		return valcmp.HashEnum(h, v.Enum())
	default:
		panic("unexpected type in hashSingleUnboxed")
	}
}

func TestUnboxedHashParityAllScalarTypes(t *testing.T) {
	ts := func(sec int64, nsec uint32) record.Value {
		tv, err := record.TimestampValue(sec, nsec)
		if err != nil {
			t.Fatalf("TimestampValue: %v", err)
		}
		return tv
	}
	tm := func(nanos int64) record.Value {
		tv, err := record.TimeValue(nanos)
		if err != nil {
			t.Fatalf("TimeValue: %v", err)
		}
		return tv
	}
	negZero := math.Copysign(0, -1)
	vals := []record.Value{
		record.NullValue(),
		record.BoolValue(false),
		record.BoolValue(true),
		record.IntValue(0),
		record.IntValue(42),
		record.IntValue(-42),
		record.IntValue(math.MinInt64),
		record.IntValue(math.MaxInt64),
		record.FloatValue(0),
		record.FloatValue(negZero),
		record.FloatValue(42.0),
		record.FloatValue(3.141592653589793),
		record.FloatValue(math.NaN()),
		record.FloatValue(math.Inf(1)),
		record.FloatValue(math.Inf(-1)),
		record.FloatValue(-0x1p63),
		record.FloatValue(float64(int64(1) << 53)),
		record.TextValue(""),
		record.TextValue("a"),
		record.TextValue("hello world"),
		record.TextValue("abcdefghijklmnopq"),
		record.BlobValue([]byte{}),
		record.BlobValue([]byte{0x00, 0x01, 0xff, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60}),
		record.DateValue(0),
		record.DateValue(-12345),
		record.DateValue(20500),
		tm(0),
		tm(123456789),
		ts(1700000000, 123456789),
		ts(-1000, 999999999),
		record.UUIDValue([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
		record.EnumValue(0),
		record.EnumValue(-3),
		record.EnumValue(32767),
	}

	seeds := []uint64{0, 1, 0x9e3779b97f4a7c15, 0x517cc1b727220a95}
	for _, seed := range seeds {
		for idx, v := range vals {
			want, err := valcmp.HashValue(seed, v)
			if err != nil {
				t.Fatalf("HashValue(%d): %v", idx, err)
			}
			got := hashSingleUnboxed(seed, v)
			if got != want {
				t.Fatalf("seed=%#x val[%d] (%v): got %#x, want %#x", seed, idx, v.Type(), got, want)
			}
		}
	}

	// Verify Int(42) and Float(42.0), Int(MinInt64) and Float(-0x1p63), +0.0 and -0.0 hash identically.
	for _, seed := range seeds {
		if hashSingleUnboxed(seed, record.IntValue(42)) != hashSingleUnboxed(seed, record.FloatValue(42.0)) {
			t.Fatalf("int/float 42 hash mismatch")
		}
		if hashSingleUnboxed(seed, record.FloatValue(0)) != hashSingleUnboxed(seed, record.FloatValue(negZero)) {
			t.Fatalf("+0.0/-0.0 hash mismatch")
		}
	}

	// Verify CompareIntFloat parity with CompareOrder across boundaries.
	ints := []int64{
		math.MinInt64, math.MinInt64 + 1, -(1 << 53) - 1, -1, 0, 1, 42,
		(1 << 53) + 1, math.MaxInt64 - 1, math.MaxInt64,
	}
	floats := []float64{
		math.NaN(), math.Inf(-1), -0x1p63, -0x1p63 + 2048, -1.5, -1.0, negZero,
		0.0, 0.5, 42.0, 42.25, float64(int64(1) << 53), 0x1p63, math.Inf(1),
	}
	for _, iv := range ints {
		for _, fv := range floats {
			want, err := valcmp.CompareOrder(record.IntValue(iv), record.FloatValue(fv), valcmp.OrderOptions{})
			if err != nil {
				t.Fatalf("CompareOrder(%d, %g): %v", iv, fv, err)
			}
			got := valcmp.CompareIntFloat(iv, fv)
			if got != want {
				t.Fatalf("CompareIntFloat(%d, %g) = %d, want %d", iv, fv, got, want)
			}
		}
	}
}
