package record

import (
	"errors"
	"testing"
)

func TestParse_FloorDivDateTimeTimestampAndUUID(t *testing.T) {
	if got := FloorDivInt64(-1, 86_400); got != -1 {
		t.Fatalf("FloorDivInt64(-1, 86400) = %d, want -1", got)
	}
	if got := FloorDivInt64(-86_400, 86_400); got != -1 {
		t.Fatalf("FloorDivInt64(-86400, 86400) = %d, want -1", got)
	}
	if got := FloorDivInt64(-86_401, 86_400); got != -2 {
		t.Fatalf("FloorDivInt64(-86401, 86400) = %d, want -2", got)
	}

	// ParseDate
	dLeap, err := ParseDate("2024-02-29")
	if err != nil || dLeap.Type() != TypeDate || dLeap.DateDays() != 19782 {
		t.Fatalf("ParseDate leap = (%+v, %v), want 19782", dLeap, err)
	}
	dPre1970, err := ParseDate("1969-12-31T23:59:59Z")
	if err != nil || dPre1970.DateDays() != -1 {
		t.Fatalf("ParseDate pre-1970 = (%+v, %v), want -1", dPre1970, err)
	}
	dOffsetOK, err := ParseDate("2026-01-01T00:00:00+23:59")
	if err != nil || dOffsetOK.Type() != TypeDate {
		t.Fatalf("ParseDate +23:59 = (%+v, %v)", dOffsetOK, err)
	}
	if _, err := ParseDate("not-a-date"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ParseDate invalid = %v, want ErrInvalidArgument", err)
	}

	// ParseTime
	tm, err := ParseTime("13:14:15.123456789")
	if err != nil || tm.Type() != TypeTime {
		t.Fatalf("ParseTime subsecond = (%+v, %v)", tm, err)
	}
	wantNanos := (int64(13)*3600+14*60+15)*1_000_000_000 + 123_456_789
	if tm.TimeNanos() != wantNanos {
		t.Fatalf("ParseTime nanos = %d, want %d", tm.TimeNanos(), wantNanos)
	}
	if tmShort, err := ParseTime("07:05"); err != nil || tmShort.TimeNanos() != (7*3600+5*60)*1_000_000_000 {
		t.Fatalf("ParseTime HH:MM = (%+v, %v)", tmShort, err)
	}
	if _, err := ParseTime("25:00:00"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ParseTime invalid = %v, want ErrInvalidArgument", err)
	}

	// ParseTimestampLiteral
	for _, validTS := range []string{
		"2026-06-01T12:30:45.5Z",
		"2026-06-01T12:30:45+02:00",
		"2026-06-01",
		"2026-06-01T12:30:45.123456789",
		"2026-06-01 12:30:45.123456789",
		"2026-06-01T12:30:45",
		"2026-06-01 12:30:45",
	} {
		v, err := ParseTimestampLiteral(validTS)
		if err != nil || v.Type() != TypeTimestamp {
			t.Fatalf("ParseTimestampLiteral(%q) = (%+v, %v)", validTS, v, err)
		}
	}
	if _, err := ParseTimestampLiteral("bad-ts"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ParseTimestampLiteral invalid = %v, want ErrInvalidArgument", err)
	}

	// ParseUUID: accepts upper and lowercase canonical 8-4-4-4-12 only.
	uLower, err := ParseUUID("550e8400-e29b-41d4-a716-446655440000")
	if err != nil || uLower.Type() != TypeUUID {
		t.Fatalf("ParseUUID lower = (%+v, %v)", uLower, err)
	}
	uUpper, err := ParseUUID("550E8400-E29B-41D4-A716-446655440000")
	if err != nil || uUpper.UUID() != uLower.UUID() {
		t.Fatalf("ParseUUID upper = (%+v, %v)", uUpper, err)
	}
	for _, badUUID := range []string{
		"550e8400e29b41d4a716446655440000",     // dashless
		"550e8400e29b-41d4-a716-446655440000",  // wrong hyphen placement
		"550e8400-e29b-41d4-a716-44665544000g", // non-hex
		"550e8400-e29b-41d4-a716-44665544000",  // too short
	} {
		if _, err := ParseUUID(badUUID); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("ParseUUID(%q) = %v, want ErrInvalidArgument", badUUID, err)
		}
	}
}
