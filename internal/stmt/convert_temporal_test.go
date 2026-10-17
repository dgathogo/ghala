package stmt

import (
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: a timestamp column accepts an encoding.TimestampTZ, a Go
// time.Time (query parameters arrive as driver values), or a string naming
// an instant (RFC 3339, or a date-only literal meaning midnight UTC). A
// string that does not parse is a loud type error, never a silent store.

func TestValidateAndConvertValue_TimestampColumn(t *testing.T) {
	meta := table.ColumnMeta{Name: "at", TypeID: encoding.TypeTimestampTZ}
	want := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))

	tests := []struct {
		name    string
		val     any
		want    encoding.TimestampTZ
		wantErr error
	}{
		{"TimestampTZ passes through", want, want, nil},
		{"time.Time converts by instant", time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC), want, nil},
		{"RFC3339 string parses", "2026-09-15T12:00:00Z", want, nil},
		{
			"offset string parses to the same instant, offset preserved",
			"2026-09-15T14:00:00+02:00",
			encoding.TimestampTZ{Nanos: want.Nanos, OffsetMinutes: 120},
			nil,
		},
		{
			"date-only string means midnight UTC",
			"2026-09-15",
			encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)),
			nil,
		},
		{"garbage string is loud", "not-a-date", encoding.TimestampTZ{}, exec.ErrTypeMismatch},
		{"int is not a timestamp", int64(1), encoding.TimestampTZ{}, exec.ErrTypeMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateAndConvertValue(meta, tc.val)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("val %v: no error, want %v", tc.val, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("val %v: %v", tc.val, err)
			}
			gotTS, ok := got.(encoding.TimestampTZ)
			if !ok {
				t.Fatalf("val %v: produced %T, want TimestampTZ", tc.val, got)
			}
			if gotTS.Nanos != tc.want.Nanos || gotTS.OffsetMinutes != tc.want.OffsetMinutes {
				t.Errorf("val %v: got %+v, want %+v", tc.val, gotTS, tc.want)
			}
		})
	}
}

// A temporal value landing in a text column stores its canonical string form
// rather than erroring: scripts that interpolate date literals into text
// columns keep working, with the canonical rendering.
func TestValidateAndConvertValue_TemporalIntoText(t *testing.T) {
	meta := table.ColumnMeta{Name: "s", TypeID: encoding.TypeVarchar}
	ts := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))

	got, err := ValidateAndConvertValue(meta, ts)
	if err != nil {
		t.Fatalf("TimestampTZ into text: %v", err)
	}
	s, ok := got.(string)
	if !ok {
		t.Fatalf("produced %T, want string", got)
	}
	if s != "2026-09-15T12:00:00Z" {
		t.Errorf("canonical form = %q, want %q", s, "2026-09-15T12:00:00Z")
	}

	day := encoding.Date{Days: 20711}
	got, err = ValidateAndConvertValue(meta, day)
	if err != nil {
		t.Fatalf("Date into text: %v", err)
	}
	if s, ok := got.(string); !ok || s != "2026-09-15" {
		t.Errorf("Date into text = %v (%T), want \"2026-09-15\"", got, got)
	}
}

// Contract: a date column accepts an encoding.Date, a Go time.Time (its UTC
// calendar day), or a string naming a day. A timestamp column also accepts a
// Date, meaning its midnight-UTC instant.
func TestValidateAndConvertValue_DateColumn(t *testing.T) {
	meta := table.ColumnMeta{Name: "day", TypeID: encoding.TypeDate}

	tests := []struct {
		name    string
		val     any
		want    encoding.Date
		wantErr error
	}{
		{"Date passes through", encoding.Date{Days: 20711}, encoding.Date{Days: 20711}, nil},
		{
			"time.Time converts to its UTC day",
			time.Date(2026, 9, 15, 23, 0, 0, 0, time.UTC),
			encoding.Date{Days: 20711},
			nil,
		},
		{"date-only string parses", "2026-09-15", encoding.Date{Days: 20711}, nil},
		{
			"full instant truncates to UTC day",
			"2026-09-15T23:00:00Z",
			encoding.Date{Days: 20711},
			nil,
		},
		{"garbage string is loud", "nope", encoding.Date{}, exec.ErrTypeMismatch},
		{"int is not a date", int64(20711), encoding.Date{}, exec.ErrTypeMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateAndConvertValue(meta, tc.val)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("val %v: no error, want %v", tc.val, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("val %v: %v", tc.val, err)
			}
			gotDay, ok := got.(encoding.Date)
			if !ok {
				t.Fatalf("val %v: produced %T, want Date", tc.val, got)
			}
			if gotDay.Days != tc.want.Days {
				t.Errorf("val %v: got day %d, want %d", tc.val, gotDay.Days, tc.want.Days)
			}
		})
	}
}

// A timestamp column accepts a Date operand: the date means its midnight-UTC
// instant (the `at = @2026-09-15` pattern after the literal typing split).
func TestValidateAndConvertValue_TimestampColumnAcceptsDate(t *testing.T) {
	meta := table.ColumnMeta{Name: "at", TypeID: encoding.TypeTimestampTZ}
	want := encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))

	got, err := ValidateAndConvertValue(meta, encoding.Date{Days: 20711})
	if err != nil {
		t.Fatalf("Date into timestamp column: %v", err)
	}
	ts, ok := got.(encoding.TimestampTZ)
	if !ok {
		t.Fatalf("produced %T, want TimestampTZ", got)
	}
	if ts.Nanos != want.Nanos || ts.OffsetMinutes != want.OffsetMinutes {
		t.Errorf("got %+v, want %+v", ts, want)
	}
}
