package sema

import (
	"fmt"
	"time"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
)

// Date-literal classification. The frontend validates the literal's form at
// compile time and stamps the IR type; the backend parses the value against
// the same layouts. The layouts are mirrored here because the frontend
// imports no storage package.

const (
	dateOnlyLayout = "2006-01-02"
)

// timeOfDayLayouts are the accepted clock-time forms, most specific first.
var timeOfDayLayouts = []string{
	"15:04:05.999999999",
	"15:04:05",
	"15:04",
}

// classifyDateLiteral determines an @ literal's type by its form: a
// date-only literal is a date, a full instant is a timestamp, a clock time is
// a time of day. Anything else is a loud compile error naming the accepted
// forms.
func classifyDateLiteral(s string) (ir.Type, error) {
	if _, err := time.Parse(dateOnlyLayout, s); err == nil {
		return ir.TypeDate, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		// Mirror the backend's encodable-offset bound (encoding.ParseTimestampTZ):
		// Go accepts ±24:00, but the on-disk timestamp holds at most ±23:59.
		if _, off := t.Zone(); off >= -86340 && off <= 86340 {
			return ir.TypeTimestamp, nil
		}
	}
	for _, layout := range timeOfDayLayouts {
		if _, err := time.Parse(layout, s); err == nil {
			return ir.TypeTime, nil
		}
	}
	return ir.TypeNull, fmt.Errorf(
		"%w: %q is not a date (@2026-09-15), timestamp (@2026-09-15T12:00:00Z), or time (@12:00:00)",
		ErrInvalidLiteral,
		s,
	)
}
