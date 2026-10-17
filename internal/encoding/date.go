package encoding

import (
	"encoding/binary"
	"errors"
	"time"
)

// TypeDate represents a calendar day (DateSize bytes: Int32 days since the
// Unix epoch).
const TypeDate TypeID = 12

// DateSize is the on-disk size in bytes for DATE (Int32 Little-Endian).
const DateSize = 4

// ErrInvalidDateFormat indicates a date string that is neither a date-only
// literal nor a full instant.
var ErrInvalidDateFormat = errors.New(
	"invalid date: must be a calendar day (2026-09-15) or an RFC 3339 instant",
)

// Date represents a calendar day: a signed day count since the Unix epoch
// (1970-01-01 = 0). Stored on disk as 4 bytes Int32 Little-Endian.
type Date struct {
	Days int32
}

// DateFromTime constructs a Date from a Go time.Time, taking the calendar
// day the value itself carries. A bare date is a wall-clock value with no
// zone: the civil date binds as written regardless of the writer's or
// reader's zone. Zone-aware data belongs in a timestamp column.
func DateFromTime(t time.Time) Date {
	y, m, d := t.Date() // civil date in the value's own location
	midnightUTC := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return Date{Days: int32(midnightUTC.Unix() / 86400)}
}

// ToTime converts Date to a Go time.Time at midnight UTC.
func (d Date) ToTime() time.Time {
	return time.Unix(int64(d.Days)*86400, 0).UTC()
}

// String returns the canonical calendar-day rendering (2026-09-15).
func (d Date) String() string {
	return d.ToTime().Format(dateOnlyLayout)
}

// EncodeDate serializes a Date into dst as 4 bytes Little-Endian.
func EncodeDate(dst []byte, val Date) error {
	if len(dst) < DateSize {
		return ErrBufferTooSmall
	}
	binary.LittleEndian.PutUint32(dst[0:4], uint32(val.Days))
	return nil
}

// DecodeDate deserializes a Date from src.
func DecodeDate(src []byte) (Date, error) {
	if len(src) < DateSize {
		return Date{}, ErrBufferTooSmall
	}
	return Date{Days: int32(binary.LittleEndian.Uint32(src[0:4]))}, nil
}

// ParseDate parses a date literal: a date-only string (2026-09-15) or a full
// RFC 3339 instant, taken as the calendar day the literal itself carries.
func ParseDate(s string) (Date, error) {
	if t, err := time.Parse(dateOnlyLayout, s); err == nil {
		return DateFromTime(t), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return DateFromTime(t), nil
	}
	return Date{}, ErrInvalidDateFormat
}
