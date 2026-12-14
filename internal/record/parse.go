package record

import (
	"encoding/hex"
	"fmt"
	"math"
	"time"
)

const (
	secondsPerDay  = 86_400
	nanosPerSecond = 1_000_000_000
	nanosPerMinute = 60 * nanosPerSecond
	nanosPerHour   = 3600 * nanosPerSecond
	dateOnlyLayout = "2006-01-02"
)

var (
	timeOfDayLayouts = []string{"15:04:05.999999999", "15:04:05", "15:04"}
	timestampLayouts = []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
)

// FloorDivInt64 performs Euclidean floor division (truncating toward -infinity) for b != 0.
func FloorDivInt64(a, b int64) int64 {
	q := a / b
	r := a % b
	if r != 0 && (r < 0) != (b < 0) {
		q--
	}
	return q
}

func dateValueFromTime(t time.Time) (Value, error) {
	days := FloorDivInt64(t.UTC().Unix(), secondsPerDay)
	if days < math.MinInt32 || days > math.MaxInt32 {
		return Value{}, ErrValueOutOfRange
	}
	return DateValue(int32(days)), nil
}

func timestampValueWithOffset(t time.Time) (Value, error) {
	_, offset := t.Zone()
	if offset < -MaxTimezoneOffsetSec || offset > MaxTimezoneOffsetSec {
		return Value{}, fmt.Errorf("%w: timezone offset %d exceeds ±23:59", ErrValueOutOfRange, offset)
	}
	utc := t.UTC()
	return TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
}

// ParseDate parses a date literal string ("YYYY-MM-DD" or RFC3339Nano timestamp).
func ParseDate(s string) (Value, error) {
	if t, err := time.Parse(dateOnlyLayout, s); err == nil {
		return dateValueFromTime(t)
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		_, off := t.Zone()
		if off < -MaxTimezoneOffsetSec || off > MaxTimezoneOffsetSec {
			return Value{}, fmt.Errorf("%w: timezone offset %d exceeds ±23:59", ErrValueOutOfRange, off)
		}
		return dateValueFromTime(t)
	}
	return Value{}, fmt.Errorf("%w: invalid date %q", ErrInvalidArgument, s)
}

// ParseTime parses a time-of-day string ("15:04:05.999999999", "15:04:05", or "15:04").
func ParseTime(s string) (Value, error) {
	for _, layout := range timeOfDayLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			nanos := int64(t.Hour())*nanosPerHour +
				int64(t.Minute())*nanosPerMinute +
				int64(t.Second())*nanosPerSecond +
				int64(t.Nanosecond())
			return TimeValue(nanos)
		}
	}
	return Value{}, fmt.Errorf("%w: invalid time %q", ErrInvalidArgument, s)
}

// ParseTimestampLiteral parses a timestamp string from RFC3339Nano, date-only, or local layouts.
func ParseTimestampLiteral(s string) (Value, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return timestampValueWithOffset(t)
	}
	if t, err := time.Parse(dateOnlyLayout, s); err == nil {
		utc := t.UTC()
		return TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
	}
	for _, layout := range timestampLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			utc := t.UTC()
			return TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
		}
	}
	return Value{}, fmt.Errorf("%w: invalid timestamp %q", ErrInvalidArgument, s)
}

// ParseUUID parses a canonical 36-character hyphenated RFC 4122 UUID string.
func ParseUUID(s string) (Value, error) {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return Value{}, fmt.Errorf("%w: invalid uuid %q", ErrInvalidArgument, s)
	}
	var raw [32]byte
	copy(raw[0:8], s[0:8])
	copy(raw[8:12], s[9:13])
	copy(raw[12:16], s[14:18])
	copy(raw[16:20], s[19:23])
	copy(raw[20:32], s[24:36])
	var u [16]byte
	if _, err := hex.Decode(u[:], raw[:]); err != nil {
		return Value{}, fmt.Errorf("%w: invalid uuid %q: %w", ErrInvalidArgument, s, err)
	}
	return UUIDValue(u), nil
}
