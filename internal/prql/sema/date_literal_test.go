package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// Contract: the @ literal's form determines its type at compile time.
//
//   - @2026-09-15 (date-only) is a date.
//   - @2026-09-15T12:00:00Z (full instant) is a timestamp.
//   - @12:00:00 (clock time) is a time of day.
//   - Anything else is a loud compile error naming the accepted forms.
//
// The frontend validates the format; the backend parses the value.

func TestDateLiteralClassification(t *testing.T) {
	cols := usersProvider()["users"]

	tests := []struct {
		name string
		expr string
		typ  ir.Type
	}{
		{"date-only is a date", "@2026-09-15", ir.TypeDate},
		{"full instant is a timestamp", "@2026-09-15T12:00:00Z", ir.TypeTimestamp},
		{"instant with offset is a timestamp", "@2026-09-15T12:00:00+02:00", ir.TypeTimestamp},
		{"clock time is a time", "@12:00:00", ir.TypeTime},
		{"clock time with minutes only is a time", "@12:00", ir.TypeTime},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, err := parser.ParseExpr(tc.expr)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.expr, err)
			}
			r, err := ResolveExpr(e, cols)
			if err != nil {
				t.Fatalf("resolve %q: %v", tc.expr, err)
			}
			lit, ok := r.(*ir.Literal)
			if !ok {
				t.Fatalf("resolved %T, want *ir.Literal", r)
			}
			if lit.Type != tc.typ {
				t.Errorf("literal type = %v, want %v", lit.Type, tc.typ)
			}
			// The literal's value stays the source text; the backend parses it.
			if lit.Value != tc.expr[1:] {
				t.Errorf("literal value = %v, want the source text %q", lit.Value, tc.expr[1:])
			}
		})
	}
}

func TestDateLiteralClassificationRejectsGarbage(t *testing.T) {
	cols := usersProvider()["users"]

	// @not-a-date is rejected even earlier, by the lexer (letters are not
	// date characters); these literals lex but fail classification.
	// @…+24:00 parses under Go's lenient RFC 3339 reader but names an offset
	// outside the on-disk range (±23:59), so it is rejected here to match the
	// backend's encodable-offset bound.
	for _, bad := range []string{"@2026-13-99", "@2026-99-99T99:99:99Z", "@2026-09-15T12:00:00+24:00"} {
		e, err := parser.ParseExpr(bad)
		if err != nil {
			t.Fatalf("parse %q: %v", bad, err)
		}
		if _, err := ResolveExpr(e, cols); err == nil {
			t.Errorf("literal %q resolved with no error", bad)
		}
	}
}

// A zoneless instant (@2026-09-15T12:00:00, no offset) is rejected at compile
// time. An instant requires an explicit offset (RFC 3339 mandates it);
// assuming one — UTC or the server's local zone — would make the same script
// store different instants on different machines. Zone-aware data names its
// offset; wall-clock data uses the date or time types.
func TestDateLiteralClassification_ZonelessInstantRejected(t *testing.T) {
	cols := usersProvider()["users"]

	for _, zoneless := range []string{"@2026-09-15T12:00:00", "@2026-09-15T12:00:00.5"} {
		e, err := parser.ParseExpr(zoneless)
		if err != nil {
			t.Fatalf("parse %q: %v", zoneless, err)
		}
		if _, err := ResolveExpr(e, cols); err == nil {
			t.Errorf("zoneless instant %q resolved with no error", zoneless)
		}
	}
}
