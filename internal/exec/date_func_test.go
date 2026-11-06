package exec

import (
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: the date.* scalar functions evaluate correctly, propagate NULL, and
// reject a non-temporal argument.

func tsLit(t time.Time) prql.Expr {
	return &prql.Literal{Value: encoding.TimestampTZFromTime(t), Type: prql.TypeTimestamp}
}

func dateLit(t time.Time) prql.Expr {
	return &prql.Literal{Value: encoding.DateFromTime(t), Type: prql.TypeDate}
}

func callDate(t *testing.T, fn string, args ...prql.Expr) any {
	t.Helper()
	c := &prql.Call{Func: fn}
	for _, a := range args {
		c.Args = append(c.Args, prql.CallArg{Value: a})
	}
	v, err := Eval(c, &EvalContext{})
	if err != nil {
		t.Fatalf("%s: %v", fn, err)
	}
	return v
}

func TestEvalDateTrunc(t *testing.T) {
	// 2026-09-15T13:45:30.123456789Z
	base := time.Date(2026, 9, 15, 13, 45, 30, 123456789, time.UTC)
	cases := []struct {
		unit string
		want time.Time
	}{
		{"year", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"quarter", time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)},
		{"month", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)},
		{"day", time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)},
		{"hour", time.Date(2026, 9, 15, 13, 0, 0, 0, time.UTC)},
		{"minute", time.Date(2026, 9, 15, 13, 45, 0, 0, time.UTC)},
		{"second", time.Date(2026, 9, 15, 13, 45, 30, 0, time.UTC)},
	}
	for _, tc := range cases {
		t.Run(tc.unit, func(t *testing.T) {
			got := callDate(t, "std.date.trunc", textLit(tc.unit), tsLit(base))
			ts, ok := got.(encoding.TimestampTZ)
			if !ok {
				t.Fatalf("got %T, want TimestampTZ", got)
			}
			if ts.Nanos != tc.want.UnixNano() {
				t.Fatalf("got %v, want %v", time.Unix(0, ts.Nanos).UTC(), tc.want)
			}
		})
	}

	t.Run("week", func(t *testing.T) {
		got := callDate(t, "std.date.trunc", textLit("week"), tsLit(base))
		tt := time.Unix(0, got.(encoding.TimestampTZ).Nanos).UTC()
		if tt.Weekday() != time.Monday {
			t.Fatalf("week truncation = %v (%v), want a Monday", tt, tt.Weekday())
		}
		if tt.After(base) || base.Sub(tt) >= 7*24*time.Hour {
			t.Fatalf("week truncation = %v, want within the week before %v", tt, base)
		}
	})

	t.Run("date keeps its type", func(t *testing.T) {
		got := callDate(t, "std.date.trunc", textLit("month"), dateLit(base))
		d, ok := got.(encoding.Date)
		if !ok {
			t.Fatalf("got %T, want Date", got)
		}
		if want := encoding.DateFromTime(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)); d != want {
			t.Fatalf("got %v, want %v", d, want)
		}
	})
}

func TestEvalDateDiff(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		unit string
		want int64
	}{
		{"year", 0},
		{"quarter", 0},
		{"month", 2},
		{"day", 73},
		{"hour", 73 * 24},
		{"minute", 73 * 24 * 60},
	}
	for _, tc := range cases {
		t.Run(tc.unit, func(t *testing.T) {
			got := callDate(t, "std.date.diff", textLit(tc.unit), tsLit(start), tsLit(end))
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("negative when end precedes start", func(t *testing.T) {
		got := callDate(t, "std.date.diff", textLit("day"), tsLit(end), tsLit(start))
		if got != int64(-73) {
			t.Fatalf("got %v, want -73", got)
		}
	})
}

func TestEvalDateToText(t *testing.T) {
	// 2001-07-08T00:34:00Z — a Sunday, matching the reference examples.
	base := time.Date(2001, 7, 8, 0, 34, 0, 264900000, time.UTC)
	cases := []struct {
		format string
		want   string
	}{
		{"%Y-%m-%d", "2001-07-08"},
		{"%d/%m/%Y", "08/07/2001"},
		{"%F", "2001-07-08"},
		{"%D", "07/08/01"},
		{"%y", "01"},
		{"%-m/%-d", "7/8"},
		{"%b %B", "Jul July"},
		{"%a %A", "Sun Sunday"},
		{"%H:%M:%S", "00:34:00"},
		{"%T", "00:34:00"},
		{"%R", "00:34"},
		{"%I %p", "12 AM"},
		{"%f", "264900"},
		{"100%%", "100%"},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			got := callDate(t, "std.date.to_text", textLit(tc.format), tsLit(base))
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEvalDateFunctionsNullPropagates(t *testing.T) {
	nullLit := &prql.Literal{Value: nil, Type: prql.TypeTimestamp}
	base := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	if got := callDate(t, "std.date.trunc", textLit("day"), nullLit); got != nil {
		t.Fatalf("date.trunc(day, NULL) = %v, want NULL", got)
	}
	if got := callDate(t, "std.date.diff", textLit("day"), nullLit, tsLit(base)); got != nil {
		t.Fatalf("date.diff(day, NULL, x) = %v, want NULL", got)
	}
	if got := callDate(t, "std.date.to_text", textLit("%Y"), nullLit); got != nil {
		t.Fatalf("date.to_text(%%Y, NULL) = %v, want NULL", got)
	}
}

func TestEvalDateFunctionsErrors(t *testing.T) {
	base := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	if _, err := Eval(&prql.Call{Func: "std.date.trunc", Args: []prql.CallArg{
		{Value: textLit("fortnight")}, {Value: tsLit(base)},
	}}, &EvalContext{}); err == nil {
		t.Fatal("expected an error for an unknown trunc unit")
	}
	if _, err := Eval(&prql.Call{Func: "std.date.to_text", Args: []prql.CallArg{
		{Value: textLit("%Q")}, {Value: tsLit(base)},
	}}, &EvalContext{}); err == nil {
		t.Fatal("expected an error for an unknown format specifier")
	}
	if _, err := Eval(&prql.Call{Func: "std.date.diff", Args: []prql.CallArg{
		{Value: textLit("day")}, {Value: textLit("nope")}, {Value: tsLit(base)},
	}}, &EvalContext{}); err == nil {
		t.Fatal("expected an error for a non-temporal argument")
	}
}

func TestEvalPrqlVersion(t *testing.T) {
	if got := callDate(t, "std.prql.version"); got != prqlVersion {
		t.Fatalf("got %v, want %v", got, prqlVersion)
	}
}
