package encoding

import (
	"errors"
	"testing"
	"time"
)

// Contract tests for the DATE physical type:
//
//   - A date is a 4-byte signed day count since the Unix epoch (little-endian
//     in row payload), covering the full Gregorian range practical for a
//     database.
//   - A date literal is a calendar day: date-only strings parse directly;
//     full instants parse and truncate to their UTC calendar day; anything
//     else is a loud format error.
//   - NULL is owned by the row's null bitmap; the encoding has no sentinel.

func TestDate_RoundTrip(t *testing.T) {
	tests := []struct {
		name string
		day  Date
	}{
		{"epoch", Date{Days: 0}},
		{"positive", Date{Days: 20711}}, // 2026-09-15
		{"negative (pre-1970)", Date{Days: -719528}},
		{"int32 boundary positive", Date{Days: 2147483647}},
		{"int32 boundary negative", Date{Days: -2147483648}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, DateSize)
			if err := EncodeDate(buf, tc.day); err != nil {
				t.Fatalf("EncodeDate: %v", err)
			}
			got, err := DecodeDate(buf)
			if err != nil {
				t.Fatalf("DecodeDate: %v", err)
			}
			if got.Days != tc.day.Days {
				t.Errorf("round trip = %d, want %d", got.Days, tc.day.Days)
			}
		})
	}
}

func TestDate_EncodeRejectsSmallBuffer(t *testing.T) {
	for i := range DateSize {
		if err := EncodeDate(make([]byte, i), Date{Days: 1}); !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("EncodeDate size %d: want ErrBufferTooSmall, got %v", i, err)
		}
		if _, err := DecodeDate(make([]byte, i)); !errors.Is(err, ErrBufferTooSmall) {
			t.Errorf("DecodeDate size %d: want ErrBufferTooSmall, got %v", i, err)
		}
	}
}

func TestDate_Conversions(t *testing.T) {
	day := DateFromTime(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
	if day.Days != 20711 {
		t.Fatalf("DateFromTime = %d, want 20711", day.Days)
	}
	back := day.ToTime()
	if !back.Equal(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("ToTime = %v, want midnight UTC 2026-09-15", back)
	}
	// A non-UTC instant converts by its own calendar day: 00:30 in Paris on
	// the 16th is the 16th, even though its UTC instant falls on the 15th.
	paris := time.Date(2026, 9, 16, 0, 30, 0, 0, time.FixedZone("", 2*3600))
	if got := DateFromTime(paris); got.Days != 20712 {
		t.Errorf("DateFromTime(offset instant) = %d, want the value's own day 20712", got.Days)
	}
	if day.String() != "2026-09-15" {
		t.Errorf("String = %q, want %q", day.String(), "2026-09-15")
	}
}

func TestParseDate(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    Date
		wantErr error
	}{
		{"date-only", "2026-09-15", Date{Days: 20711}, nil},
		{"full instant taken as its own day", "2026-09-15T12:00:00Z", Date{Days: 20711}, nil},
		{"offset instant taken as its own day", "2026-09-15T01:00:00+02:00", Date{Days: 20711}, nil},
		{"garbage is loud", "not-a-date", Date{}, ErrInvalidDateFormat},
		{"time-only is not a date", "12:00:00", Date{}, ErrInvalidDateFormat},
		{"impossible calendar day is loud", "2026-02-30", Date{}, ErrInvalidDateFormat},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseDate(tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ParseDate(%q) err = %v, want %v", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseDate(%q): %v", tc.in, err)
			}
			if got.Days != tc.want.Days {
				t.Errorf("ParseDate(%q) = %d, want %d", tc.in, got.Days, tc.want.Days)
			}
		})
	}
}

// A date column occupies four bytes of row payload; NULL lives in the bitmap.
func TestDateRowEncoding(t *testing.T) {
	schema := RowSchema{Columns: []TypeID{TypeDate}, ParentCount: 0}

	buf := make([]byte, 256)
	n, err := EncodeRow(buf, schema, []any{Date{Days: 20711}}, nil)
	if err != nil {
		t.Fatalf("EncodeRow: %v", err)
	}
	const wantLen = 5 + 4 + 4 // 4-byte header + 1 bitmap byte + 4-byte offset table + 4-byte date
	if n != wantLen {
		t.Fatalf("encoded length = %d, want %d", n, wantLen)
	}
	vals, _, err := DecodeRow(buf[:n], schema)
	if err != nil {
		t.Fatalf("DecodeRow: %v", err)
	}
	got, ok := vals[0].(Date)
	if !ok {
		t.Fatalf("decoded %T, want Date", vals[0])
	}
	if got.Days != 20711 {
		t.Errorf("decoded day = %d, want 20711", got.Days)
	}

	// NULL: no payload bytes at all.
	n, err = EncodeRow(buf, schema, []any{nil}, nil)
	if err != nil {
		t.Fatalf("EncodeRow(null): %v", err)
	}
	if n != 9 {
		t.Fatalf("null row length = %d, want 9", n)
	}
	vals, _, err = DecodeRow(buf[:n], schema)
	if err != nil {
		t.Fatalf("DecodeRow(null): %v", err)
	}
	if vals[0] != nil {
		t.Errorf("null column decoded as %+v, want nil", vals[0])
	}
}
