package exec

import (
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: a timestamp literal (@2026-09-15, @2026-09-15T12:00:00Z) is a
// typed value, not a string. Evaluating it materializes an
// encoding.TimestampTZ so comparisons, index keys, and column conversion see
// the real instant. A date-only literal means midnight UTC. A literal that
// does not parse is a loud evaluation error, never a silent string.

// TestEval_DateNow checks that date.now yields the current instant as a
// time.Time, so the statement layer can coerce it to any temporal column type.
func TestEval_DateNow(t *testing.T) {
	before := time.Now()
	v, err := Eval(&prql.Call{Func: "std.date.now"}, &EvalContext{})
	if err != nil {
		t.Fatalf("Eval(date.now): %v", err)
	}
	got, ok := v.(time.Time)
	if !ok {
		t.Fatalf("date.now produced %T, want time.Time", v)
	}
	if got.Before(before) || got.After(time.Now()) {
		t.Errorf("date.now = %v, want within [%v, now]", got, before)
	}

	_, err = Eval(&prql.Call{Func: "std.date.now", Args: []prql.CallArg{
		{Value: &prql.Literal{Value: int64(1), Type: prql.TypeInt}},
	}}, &EvalContext{})
	if err == nil {
		t.Error("expected an error for date.now with an argument")
	}
}

func TestEval_TimestampLiteralMaterializesInstant(t *testing.T) {
	tests := []struct {
		name    string
		literal string
		want    encoding.TimestampTZ
	}{
		{
			name:    "date-only means midnight UTC",
			literal: "2026-09-15",
			want:    encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)),
		},
		{
			name:    "full UTC instant",
			literal: "2026-09-15T12:00:00Z",
			want:    encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)),
		},
		{
			name:    "explicit offset is preserved",
			literal: "2026-09-15T12:00:00+02:00",
			want:    encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.FixedZone("", 2*3600))),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := Eval(&prql.Literal{Value: tc.literal, Type: prql.TypeTimestamp}, &EvalContext{})
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			got, ok := v.(encoding.TimestampTZ)
			if !ok {
				t.Fatalf("Eval produced %T, want encoding.TimestampTZ", v)
			}
			if got.Nanos != tc.want.Nanos {
				t.Errorf("Nanos = %d, want %d", got.Nanos, tc.want.Nanos)
			}
			if got.OffsetMinutes != tc.want.OffsetMinutes {
				t.Errorf("OffsetMinutes = %d, want %d", got.OffsetMinutes, tc.want.OffsetMinutes)
			}
		})
	}
}

func TestEval_TimestampLiteralRejectsGarbage(t *testing.T) {
	for _, bad := range []string{"not-a-date", "2026-13-40", "12:00:00"} {
		v, err := Eval(&prql.Literal{Value: bad, Type: prql.TypeTimestamp}, &EvalContext{})
		if err == nil {
			t.Errorf("literal %q evaluated to %v with no error", bad, v)
		}
		if v != nil {
			t.Errorf("literal %q: value %v returned alongside error", bad, v)
		}
	}
}

// A timestamp literal compared against a stored TimestampTZ column value must
// be equal when they name the same instant, regardless of the literal's
// textual offset form.
func TestCompareValues_TimestampInstantEquality(t *testing.T) {
	stored := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	sameInstantOtherZone := encoding.TimestampTZFromTime(
		time.Date(2026, 9, 15, 14, 0, 0, 0, time.FixedZone("", 2*3600)),
	)
	if stored.Nanos != sameInstantOtherZone.Nanos {
		t.Fatalf("test setup: same instant must produce equal Nanos")
	}
	if CompareValues(stored, sameInstantOtherZone) != 0 {
		t.Error("same instant in different zones must compare equal")
	}

	earlier := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC))
	if CompareValues(earlier, stored) != -1 {
		t.Error("earlier instant must compare less")
	}
	if CompareValues(stored, earlier) != 1 {
		t.Error("later instant must compare greater")
	}
}

// A string on one side of a comparison against a TimestampTZ is coerced by
// parsing; an unparseable string never compares equal.
func TestCompareValues_TimestampCoercesString(t *testing.T) {
	stored := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))

	if CompareValues(stored, "2026-09-15T12:00:00Z") != 0 {
		t.Error("RFC3339 string must coerce to the equal instant")
	}
	if CompareValues("2026-09-15T12:00:00Z", stored) != 0 {
		t.Error("coercion must work with the string on either side")
	}
	if CompareValues(stored, "garbage") == 0 {
		t.Error("unparseable string must not compare equal")
	}
	// A date-only string means midnight UTC of that day: earlier than noon.
	if CompareValues(stored, "2026-09-15") != 1 {
		t.Error("noon must compare greater than the date-only midnight")
	}
}

// A time.Time on one side of a comparison against a TimestampTZ is coerced by
// instant (query parameters arrive as time.Time through the driver).
func TestCompareValues_TimestampCoercesTimeTime(t *testing.T) {
	stored := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	if CompareValues(stored, time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)) != 0 {
		t.Error("equal time.Time must compare equal")
	}
	if CompareValues(stored, time.Date(2026, 9, 15, 13, 0, 0, 0, time.UTC)) != -1 {
		t.Error("later time.Time must compare greater")
	}
}

// A Date compares against a TimestampTZ as its midnight-UTC instant, and
// against another Date by calendar day.
func TestCompareValues_DateCoercion(t *testing.T) {
	day := encoding.Date{Days: 20711} // 2026-09-15
	midnight := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
	noon := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))

	if CompareValues(day, encoding.Date{Days: 20711}) != 0 {
		t.Error("equal days must compare equal")
	}
	if CompareValues(day, encoding.Date{Days: 20712}) != -1 {
		t.Error("earlier day must compare less")
	}
	if CompareValues(day, midnight) != 0 {
		t.Error("a date must compare equal to its midnight-UTC instant")
	}
	if CompareValues(day, noon) != -1 {
		t.Error("midnight must compare less than noon of the same day")
	}
}

// A time-of-day compares by nanos since midnight; strings coerce by parsing;
// an unparseable string never compares equal.
func TestCompareValues_TimeOfDay(t *testing.T) {
	noon := encoding.TimeOfDay{Nanos: 12 * 3600e9}

	if CompareValues(noon, encoding.TimeOfDay{Nanos: 12 * 3600e9}) != 0 {
		t.Error("equal times must compare equal")
	}
	if CompareValues(noon, encoding.TimeOfDay{Nanos: 13 * 3600e9}) != -1 {
		t.Error("earlier time must compare less")
	}
	if CompareValues(noon, "12:00:00") != 0 {
		t.Error("clock string must coerce to the equal time")
	}
	if CompareValues(noon, "12:00") != 0 {
		t.Error("minutes-only clock string must coerce to the equal time")
	}
	if CompareValues(noon, "garbage") == 0 {
		t.Error("unparseable string must not compare equal")
	}
	// An offset time.Time coerces to the clock it carries.
	if CompareValues(noon, time.Date(2026, 9, 15, 14, 0, 0, 0, time.FixedZone("", 2*3600))) != -1 {
		t.Error("offset time.Time must coerce to its own clock (14:00 > 12:00)")
	}
}
