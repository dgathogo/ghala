package encoding

import (
	"errors"
	"testing"
	"time"
)

// Contract tests for the TIME (time-of-day) physical type:
//
//   - A time of day is an 8-byte signed nanosecond count since midnight
//     (little-endian in row payload), valid in [0, 86400e9).
//   - A time literal is a clock time: @12:00, @12:00:00, @12:00:00.5.
//   - NULL is owned by the row's null bitmap; the encoding has no sentinel.

func TestTimeOfDay_RoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		nanos int64
	}{
		{"midnight", 0},
		{"noon", 43200e9},
		{"with fraction", 43200e9 + 500000000},
		{"last representable nanosecond", maxDayNanos - 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, TimeOfDaySize)
			if err := EncodeTimeOfDay(buf, TimeOfDay{Nanos: tc.nanos}); err != nil {
				t.Fatalf("EncodeTimeOfDay: %v", err)
			}
			got, err := DecodeTimeOfDay(buf)
			if err != nil {
				t.Fatalf("DecodeTimeOfDay: %v", err)
			}
			if got.Nanos != tc.nanos {
				t.Errorf("round trip = %d, want %d", got.Nanos, tc.nanos)
			}
		})
	}
}

func TestTimeOfDay_EncodeRejectsOutOfRange(t *testing.T) {
	buf := make([]byte, TimeOfDaySize)
	for _, bad := range []int64{-1, maxDayNanos} {
		if err := EncodeTimeOfDay(buf, TimeOfDay{Nanos: bad}); !errors.Is(err, ErrInvalidTimeOfDay) {
			t.Errorf("EncodeTimeOfDay(%d): want ErrInvalidTimeOfDay, got %v", bad, err)
		}
	}
	for i := range TimeOfDaySize {
		if err := EncodeTimeOfDay(make([]byte, i), TimeOfDay{Nanos: 1}); !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("EncodeTimeOfDay size %d: want ErrBufferTooSmall, got %v", i, err)
		}
		if _, err := DecodeTimeOfDay(make([]byte, i)); !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("DecodeTimeOfDay size %d: want ErrBufferTooSmall, got %v", i, err)
		}
	}
}

func TestTimeOfDay_Conversions(t *testing.T) {
	noon := TimeOfDayFromTime(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	if noon.Nanos != 43200e9 {
		t.Fatalf("TimeOfDayFromTime(noon) = %d, want 43200e9", noon.Nanos)
	}
	// The clock part is taken as the value's own wall clock: 9:00 binds as
	// 9:00, whatever zone the value carries.
	paris := time.Date(2026, 9, 15, 14, 0, 0, 0, time.FixedZone("", 2*3600))
	if got := TimeOfDayFromTime(paris); got.Nanos != 14*3600e9 {
		t.Errorf("TimeOfDayFromTime(offset instant) = %d, want the value's own clock 14*3600e9", got.Nanos)
	}
	if noon.String() != "12:00:00" {
		t.Errorf("String = %q, want %q", noon.String(), "12:00:00")
	}
	halfPast := TimeOfDay{Nanos: 43200e9 + 500000000}
	if got := halfPast.String(); got != "12:00:00.5" {
		t.Errorf("String = %q, want %q", got, "12:00:00.5")
	}
}

func TestParseTimeOfDay(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    TimeOfDay
		wantErr error
	}{
		{"hours and minutes", "12:00", TimeOfDay{Nanos: 43200e9}, nil},
		{"with seconds", "12:00:00", TimeOfDay{Nanos: 43200e9}, nil},
		{"with fraction", "12:00:00.5", TimeOfDay{Nanos: 43200e9 + 500000000}, nil},
		{"garbage is loud", "noon", TimeOfDay{}, ErrInvalidTimeOfDayFormat},
		{"a date is not a time", "2026-09-15", TimeOfDay{}, ErrInvalidTimeOfDayFormat},
		{"out of range clock is loud", "24:00:00", TimeOfDay{}, ErrInvalidTimeOfDayFormat},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseTimeOfDay(tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ParseTimeOfDay(%q) err = %v, want %v", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTimeOfDay(%q): %v", tc.in, err)
			}
			if got.Nanos != tc.want.Nanos {
				t.Errorf("ParseTimeOfDay(%q) = %d, want %d", tc.in, got.Nanos, tc.want.Nanos)
			}
		})
	}
}

// A zoneless instant string is rejected: an instant requires an explicit
// offset (RFC 3339 mandates it), and assuming a zone would make the same
// string store different instants depending on the server's configuration.
// Zone-aware data names its offset; wall-clock data uses the date or time
// types.
func TestParseTimestampTZ_ZonelessRejected(t *testing.T) {
	for _, s := range []string{"2026-09-15T12:00:00", "2026-09-15T12:00:00.5"} {
		if _, err := ParseTimestampTZ(s); !errors.Is(err, ErrInvalidTimestampFormat) {
			t.Errorf("ParseTimestampTZ(%q) err = %v, want ErrInvalidTimestampFormat", s, err)
		}
	}
}

// A time column occupies eight bytes of row payload; NULL lives in the bitmap.
func TestTimeOfDayRowEncoding(t *testing.T) {
	schema := RowSchema{Columns: []TypeID{TypeTime}, ParentCount: 0}

	buf := make([]byte, 256)
	n, err := EncodeRow(buf, schema, []any{TimeOfDay{Nanos: 43200e9}}, nil)
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}
	const wantLen = 5 + 4 + 8 // 4-byte header + 1 bitmap byte + 4-byte offset table + 8-byte time
	if n != wantLen {
		t.Fatalf("encoded length = %d, want %d", n, wantLen)
	}
	vals, _, err := DecodeRow(buf[:n], schema)
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	got, ok := vals[0].(TimeOfDay)
	if !ok {
		t.Fatalf("decoded %T, want TimeOfDay", vals[0])
	}
	if got.Nanos != 43200e9 {
		t.Errorf("decoded nanos = %d, want 43200e9", got.Nanos)
	}

	n, err = EncodeRow(buf, schema, []any{nil}, nil)
	if err != nil {
		t.Fatalf("EncodeRow(null): %v", err)
	}
	if n != 9 {
		t.Fatalf("null row length = %d, want 9", n)
	}
}
