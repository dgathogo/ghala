package exec

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// The date.* scalar functions. They operate on the engine's temporal values
// (encoding.Date, encoding.TimestampTZ, encoding.TimeOfDay, and time.Time) and
// are null-propagating.

// evalDateTrunc implements `date.trunc unit col`: col truncated to the start of
// the given unit. The unit is a string literal; the result keeps col's type.
func evalDateTrunc(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 2 {
		return nil, fmt.Errorf("date.trunc expects 2 arguments, got %d", len(c.Args))
	}
	unitV, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	colV, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return nil, err
	}
	if isNullValue(unitV) || isNullValue(colV) {
		return nil, nil
	}
	unit, ok := unitV.(string)
	if !ok {
		return nil, fmt.Errorf("date.trunc expects a text unit, got %T", unitV)
	}
	switch v := colV.(type) {
	case encoding.Date:
		t, err := truncTime(v.ToTime(), unit)
		if err != nil {
			return nil, err
		}
		return encoding.DateFromTime(t), nil
	case encoding.TimestampTZ:
		t, err := truncTime(time.Unix(0, v.Nanos).UTC(), unit)
		if err != nil {
			return nil, err
		}
		return encoding.TimestampTZFromTime(t), nil
	case encoding.TimeOfDay:
		t, err := truncTime(time.Unix(0, v.Nanos).UTC(), unit)
		if err != nil {
			return nil, err
		}
		return encoding.TimeOfDayFromTime(t), nil
	case time.Time:
		t, err := truncTime(v, unit)
		if err != nil {
			return nil, err
		}
		return encoding.TimestampTZFromTime(t), nil
	default:
		return nil, fmt.Errorf("date.trunc expects a date, time, or timestamp, got %T", colV)
	}
}

// truncTime truncates t (interpreted in UTC) to the start of unit. The units
// are year, quarter, month, week (Monday-based), day, hour, minute, second,
// millisecond, and microsecond.
func truncTime(t time.Time, unit string) (time.Time, error) {
	t = t.UTC()
	switch unit {
	case "year":
		return time.Date(t.Year(), 1, 1, 0, 0, 0, 0, time.UTC), nil
	case "quarter":
		q := (int(t.Month()) - 1) / 3
		return time.Date(t.Year(), time.Month(q*3+1), 1, 0, 0, 0, 0, time.UTC), nil
	case "month":
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC), nil
	case "week":
		day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		offset := (int(t.Weekday()) + 6) % 7 // Monday = 0
		return day.AddDate(0, 0, -offset), nil
	case "day":
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
	case "hour":
		return t.Truncate(time.Hour), nil
	case "minute":
		return t.Truncate(time.Minute), nil
	case "second":
		return t.Truncate(time.Second), nil
	case "millisecond":
		return t.Truncate(time.Millisecond), nil
	case "microsecond":
		return t.Truncate(time.Microsecond), nil
	default:
		return time.Time{}, fmt.Errorf("date.trunc: unknown unit %q", unit)
	}
}

// evalDateDiff implements `date.diff unit start end`: end minus start, measured
// in unit. The unit is a bare keyword (`date.diff day start end`), which sema
// lowers to a text literal.
func evalDateDiff(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 3 {
		return nil, fmt.Errorf("date.diff expects 3 arguments, got %d", len(c.Args))
	}
	unitV, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	startV, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return nil, err
	}
	endV, err := Eval(c.Args[2].Value, ctx)
	if err != nil {
		return nil, err
	}
	if isNullValue(unitV) || isNullValue(startV) || isNullValue(endV) {
		return nil, nil
	}
	unit, ok := unitV.(string)
	if !ok {
		return nil, fmt.Errorf("date.diff expects a text unit, got %T", unitV)
	}
	start, ok := asTimestamp(startV)
	if !ok {
		return nil, fmt.Errorf("date.diff expects date or timestamp arguments, got %T", startV)
	}
	end, ok := asTimestamp(endV)
	if !ok {
		return nil, fmt.Errorf("date.diff expects date or timestamp arguments, got %T", endV)
	}
	return diffTimestamps(start, end, unit)
}

// diffTimestamps returns end minus start measured in unit. Sub-month units are
// duration-based (a day is 24 hours); month, quarter, and year are
// calendar-based (whole units between the two instants).
func diffTimestamps(start, end encoding.TimestampTZ, unit string) (int64, error) {
	st := time.Unix(0, start.Nanos).UTC()
	en := time.Unix(0, end.Nanos).UTC()
	switch unit {
	case "year":
		return int64(en.Year() - st.Year()), nil
	case "quarter":
		return int64((en.Year()-st.Year())*4 + (int(en.Month())-1)/3 - (int(st.Month())-1)/3), nil
	case "month":
		return int64((en.Year()-st.Year())*12 + int(en.Month()) - int(st.Month())), nil
	case "week":
		return int64(en.Sub(st) / (7 * 24 * time.Hour)), nil
	case "day":
		return int64(en.Sub(st) / (24 * time.Hour)), nil
	case "hour":
		return int64(en.Sub(st) / time.Hour), nil
	case "minute":
		return int64(en.Sub(st) / time.Minute), nil
	case "second":
		return int64(en.Sub(st) / time.Second), nil
	case "millisecond":
		return en.Sub(st).Milliseconds(), nil
	case "microsecond":
		return en.Sub(st).Microseconds(), nil
	default:
		return 0, fmt.Errorf("date.diff: unknown unit %q", unit)
	}
}

// evalDateToText implements `date.to_text format col`: col rendered with a
// chrono-style format string (the subset of specifiers PRQL documents).
func evalDateToText(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 2 {
		return nil, fmt.Errorf("date.to_text expects 2 arguments, got %d", len(c.Args))
	}
	formatV, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	colV, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return nil, err
	}
	if isNullValue(formatV) || isNullValue(colV) {
		return nil, nil
	}
	format, ok := formatV.(string)
	if !ok {
		return nil, fmt.Errorf("date.to_text expects a text format, got %T", formatV)
	}
	t, ok := temporalToTime(colV)
	if !ok {
		return nil, fmt.Errorf("date.to_text expects a date, time, or timestamp, got %T", colV)
	}
	return formatTime(t, format)
}

// temporalToTime converts a temporal value to a time.Time for formatting.
func temporalToTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case encoding.TimestampTZ:
		return time.Unix(0, t.Nanos).UTC(), true
	case encoding.Date:
		return t.ToTime(), true
	case encoding.TimeOfDay:
		return time.Unix(0, t.Nanos).UTC(), true
	case time.Time:
		return t, true
	default:
		return time.Time{}, false
	}
}

// formatTime renders t with a chrono-style format string. The supported
// specifiers are the subset PRQL documents; a `-` between `%` and the specifier
// suppresses zero-padding where it applies.
func formatTime(t time.Time, format string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			b.WriteByte(format[i])
			continue
		}
		i++
		if i >= len(format) {
			return "", errors.New("date.to_text: trailing % in format")
		}
		pad := true
		if format[i] == '-' {
			pad = false
			i++
			if i >= len(format) {
				return "", errors.New("date.to_text: trailing %- in format")
			}
		}
		switch format[i] {
		case 'Y':
			fmt.Fprintf(&b, "%04d", t.Year())
		case 'y':
			fmt.Fprintf(&b, "%02d", t.Year()%100)
		case 'm':
			writePadded(&b, int(t.Month()), pad)
		case 'b':
			b.WriteString(t.Format("Jan"))
		case 'B':
			b.WriteString(t.Format("January"))
		case 'd':
			writePadded(&b, t.Day(), pad)
		case 'a':
			b.WriteString(t.Format("Mon"))
		case 'A':
			b.WriteString(t.Format("Monday"))
		case 'D', 'x':
			b.WriteString(t.Format("01/02/06"))
		case 'F':
			b.WriteString(t.Format("2006-01-02"))
		case 'H':
			writePadded(&b, t.Hour(), pad)
		case 'I':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			writePadded(&b, h, pad)
		case 'p':
			if t.Hour() < 12 {
				b.WriteString("AM")
			} else {
				b.WriteString("PM")
			}
		case 'M':
			writePadded(&b, t.Minute(), pad)
		case 'S':
			writePadded(&b, t.Second(), pad)
		case 'f':
			fmt.Fprintf(&b, "%06d", t.Nanosecond()/1000)
		case 'R':
			b.WriteString(t.Format("15:04"))
		case 'T', 'X':
			b.WriteString(t.Format("15:04:05"))
		case 'r':
			b.WriteString(t.Format("03:04:05 PM"))
		case '+':
			b.WriteString(t.Format(time.RFC3339Nano))
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case '%':
			b.WriteByte('%')
		default:
			return "", fmt.Errorf("date.to_text: unknown specifier %%%c", format[i])
		}
	}
	return b.String(), nil
}

// writePadded writes n, zero-padded to two digits when pad is true.
func writePadded(b *strings.Builder, n int, pad bool) {
	if pad {
		fmt.Fprintf(b, "%02d", n)
		return
	}
	fmt.Fprintf(b, "%d", n)
}
