package encoding

import (
	"encoding/binary"
	"errors"
	"time"
)

// TypeTime represents a time of day (TimeOfDaySize bytes: Int64 nanoseconds
// since midnight).
const TypeTime TypeID = 13

// TimeOfDaySize is the on-disk size in bytes for TIME (Int64 Little-Endian).
const TimeOfDaySize = 8

// maxDayNanos is the exclusive upper bound of a time of day: one day of
// nanoseconds.
const maxDayNanos int64 = 86400e9

// ErrInvalidTimeOfDay indicates a nanosecond count outside [0, 86400e9).
var ErrInvalidTimeOfDay = errors.New(
	"invalid time of day: nanoseconds must be in [0, 86400000000000)",
)

// ErrInvalidTimeOfDayFormat indicates a time string that is not a clock time.
var ErrInvalidTimeOfDayFormat = errors.New(
	"invalid time: must be a clock time (12:00, 12:00:00, or 12:00:00.5)",
)

// TimeOfDay represents a clock time: nanoseconds since midnight, in
// [0, 86400e9). It names no day and no zone. Stored on disk as 8 bytes Int64
// Little-Endian.
type TimeOfDay struct {
	Nanos int64
}

// timeOfDayLayouts are the accepted clock-time forms, most specific first.
// Mirrored by the frontend's literal classifier (the frontend imports no
// storage package).
var timeOfDayLayouts = []string{
	"15:04:05.999999999",
	"15:04:05",
	"15:04",
}

// TimeOfDayFromTime constructs a TimeOfDay from a Go time.Time, taking the
// clock the value itself carries. A bare time is a wall-clock value with no
// zone: 9:00 binds as 9:00 regardless of the writer's or reader's zone, and
// every reader sees the stored value verbatim. Zone-aware data belongs in a
// timestamp column, which preserves the offset.
func TimeOfDayFromTime(t time.Time) TimeOfDay {
	h, m, s := t.Clock()
	return TimeOfDay{
		Nanos: int64(h)*3600e9 + int64(m)*60e9 + int64(s)*1e9 + int64(t.Nanosecond()),
	}
}

// String returns the canonical clock rendering (12:00:00, with a fractional
// part only when nonzero).
func (t TimeOfDay) String() string {
	sec := t.Nanos / 1e9
	nsec := t.Nanos % 1e9
	return time.Unix(sec, nsec).UTC().Format("15:04:05.999999999")
}

// EncodeTimeOfDay serializes a TimeOfDay into dst as 8 bytes Little-Endian,
// rejecting out-of-range values.
func EncodeTimeOfDay(dst []byte, val TimeOfDay) error {
	if len(dst) < TimeOfDaySize {
		return ErrBufferTooSmall
	}
	if val.Nanos < 0 || val.Nanos >= maxDayNanos {
		return ErrInvalidTimeOfDay
	}
	binary.LittleEndian.PutUint64(dst[0:8], uint64(val.Nanos))
	return nil
}

// DecodeTimeOfDay deserializes a TimeOfDay from src, rejecting out-of-range
// values.
func DecodeTimeOfDay(src []byte) (TimeOfDay, error) {
	if len(src) < TimeOfDaySize {
		return TimeOfDay{}, ErrBufferTooSmall
	}
	nanos := int64(binary.LittleEndian.Uint64(src[0:8]))
	if nanos < 0 || nanos >= maxDayNanos {
		return TimeOfDay{}, ErrInvalidTimeOfDay
	}
	return TimeOfDay{Nanos: nanos}, nil
}

// ParseTimeOfDay parses a clock-time literal: 12:00, 12:00:00, or
// 12:00:00.5.
func ParseTimeOfDay(s string) (TimeOfDay, error) {
	for _, layout := range timeOfDayLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			tod := TimeOfDayFromTime(t)
			if tod.Nanos < 0 || tod.Nanos >= maxDayNanos {
				return TimeOfDay{}, ErrInvalidTimeOfDayFormat
			}
			return tod, nil
		}
	}
	return TimeOfDay{}, ErrInvalidTimeOfDayFormat
}
