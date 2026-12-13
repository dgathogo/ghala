package sema

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/prql/parser"
)

func TestSema_SQLismHintsAndPositiveGuards(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		wantErr  error
		wantHint string
	}{
		{"where_lower", `from users | where id == 1`, ErrUnknownFunction, "filter"},
		{"where_upper", `from users | WHERE id == 1`, ErrUnknownFunction, "filter"},
		{"order_lower", `from users | order id`, ErrUnknownFunction, "sort"},
		{"order_by_upper", `from users | ORDER_BY id`, ErrUnknownFunction, "sort"},
		{"limit_lower", `from users | limit 10`, ErrUnknownFunction, "take"},
		{"limit_upper", `from users | LIMIT 10`, ErrUnknownFunction, "take"},
		{"from_trailing_where", `from users where id == 1`, ErrInvalidArgument, "| filter"},
		{"missing_from_select", `select { id }`, ErrPipelineSource, "from"},
		{"filter_single_eq", `from users | filter id = 1`, ErrInvalidArgument, "=="},
	}

	prov := usersProvider()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := parser.ParseStatement(tc.query)
			if err != nil {
				t.Fatalf("ParseStatement(%q): %v", tc.query, err)
			}
			_, err = LowerStatement(st, prov)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("LowerStatement(%q) err = %v, want errors.Is(..., %v)", tc.query, err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantHint) {
				t.Fatalf("LowerStatement(%q) err = %q, want hint %q", tc.query, err.Error(), tc.wantHint)
			}
		})
	}

	// Valid derive assignments and string literals containing SQL words must still compile cleanly.
	valid := `from users | derive { x = 1 } | filter name == "where limit order"`
	st, err := parser.ParseStatement(valid)
	if err != nil {
		t.Fatalf("ParseStatement(valid): %v", err)
	}
	if _, err := LowerStatement(st, prov); err != nil {
		t.Fatalf("LowerStatement(valid): %v", err)
	}
}
