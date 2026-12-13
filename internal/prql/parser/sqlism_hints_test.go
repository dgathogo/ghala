package parser

import (
	"errors"
	"strings"
	"testing"
)

func TestParse_SQLismAndReturningHints(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantHint string
	}{
		{
			name:     "unpiped_insert_returning",
			input:    `insert users [{ id = 1 }] returning { id }`,
			wantHint: "| returning",
		},
		{
			name:     "unpiped_update_returning",
			input:    `from users | update { name = "x" } returning { id }`,
			wantHint: "| returning",
		},
		{
			name:     "unpiped_delete_returning",
			input:    `from users | delete returning { id }`,
			wantHint: "| returning",
		},
		{
			name:     "sql_where_after_delete",
			input:    `from users | delete where id == 1`,
			wantHint: "filter",
		},
		{
			name:     "sql_where_after_update",
			input:    `from users | update { name = "x" } where id == 1`,
			wantHint: "filter",
		},
		{
			name:     "paren_single_eq_assign",
			input:    `from users | filter (id = 1)`,
			wantHint: "==",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseStatement(tc.input)
			if err == nil {
				t.Fatalf("ParseStatement(%q) succeeded, want error containing %q", tc.input, tc.wantHint)
			}
			var perr *ParseError
			if !errors.As(err, &perr) {
				t.Fatalf("err = %T (%v), want *ParseError", err, err)
			}
			if !strings.Contains(perr.Msg, tc.wantHint) {
				t.Fatalf("ParseError msg = %q, want substring %q", perr.Msg, tc.wantHint)
			}
		})
	}
}
