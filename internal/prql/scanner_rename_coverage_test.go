package prql

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func scanAllStatements(src string, maxBytes int) ([]string, error) {
	sc := NewStatementScanner(strings.NewReader(src), maxBytes)
	var out []string
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out, sc.Err()
}

func TestStatementScanner_ContinuationsEscapesAndBackticks(t *testing.T) {
	t.Run("multiline_continuations_and_boundaries", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
			want []string
		}{
			{
				name: "pipe_and_comment_continuation",
				src: "from t\n# keep going\n| filter id == 1\n  # another comment\n" +
					"select { id }\nfrom u\ninsert u [{ id = 2 }]\ncommit\n",
				want: []string{
					"from t\n# keep going\n| filter id == 1\n  # another comment\nselect { id }",
					"from u",
					"insert u [{ id = 2 }]",
					"commit",
				},
			},
			{
				name: "backslash_continuation_and_double_pipe_split",
				src:  "from t\n\\\nfilter a == 1\n|| true\ncreate table z { id = int }",
				want: []string{
					"from t\n\\\nfilter a == 1",
					"|| true",
					"create table z { id = int }",
				},
			},
			{
				name: "pipeline_transforms_vs_new_statement",
				src:  "from t\nderive { y = id + 1 }\ntake 5\nfrom t2\nselect { id }",
				want: []string{
					"from t\nderive { y = id + 1 }\ntake 5",
					"from t2\nselect { id }",
				},
			},
			{
				name: "trailing_comment_only_at_eof",
				src:  "from t\n# trailing comment without newline",
				want: []string{"from t"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := scanAllStatements(tc.src, 4096)
				if err != nil {
					t.Fatalf("scanAllStatements(%q) err = %v", tc.src, err)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("got %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("outer_escaped_fstrings_braces_backticks_and_escapes", func(t *testing.T) {
		valid := []string{
			// Doubled braces inside outer-escaped nested f-string.
			`from t | select { s = f"{f\"\{\{lit\}\}\"}" }`,
			`from t | select { s = f"{f\"{\{lit\}}\"}" }`,
			// Outer-escaped nested f-string with comment line and brace.
			"from t | select { s = f\"{f\\\"{ # comment }\n a }\\\"}\" }",
			// Outer-escaped nested f-string with valid escaped backtick and hex/unicode escapes.
			`from t | select { s = f"{f\"{\x60a\x41\u{0042}` + "`" + `}\"}" }`,
			// Outer-escaped nested raw string containing an escaped closing brace.
			`from t | select { s = f"{f\"{r\"a\}b\"}\"}" }`,
			// Multi-quote triple-double-quoted f-string with nested f-string.
			`from t | select { s = f"""{f"{a}"}""" }`,
			// Valid hex and unicode escapes in outer-escaped interpolation.
			`from t | select { s = f"{coalesce a \"\x41\u{1F600}\"}" }`,
			// Exact 128-byte ASCII and multi-byte UTF-8 backtick identifiers succeed.
			"from t | select { `" + strings.Repeat("a", 128) + "` }",
			"from t | select { `" + strings.Repeat("é", 64) + "` }",
			// Nested f-string at exact maxScannerFStringDepth succeeds.
			`from t | select { s = ` + buildNestedFString(maxScannerFStringDepth) + ` }`,
		}
		for _, stmt := range valid {
			got, err := scanAllStatements(stmt+";\ncommit", 16384)
			if err != nil {
				t.Fatalf("scanAllStatements(%q) err = %v", stmt, err)
			}
			if want := []string{stmt, "commit"}; !slices.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			// Confirm parser parity on every scanned statement (excluding max-depth stress).
			if !strings.Contains(stmt, strings.Repeat(`f"""`, 4)) {
				if _, perr := ParseStatements(stmt); perr != nil {
					t.Fatalf("ParseStatements(%q) err = %v", stmt, perr)
				}
			}
		}
	})

	t.Run("backtick_and_outer_escaped_errors_and_limits", func(t *testing.T) {
		const maxDepthMsg = "maximum f-string nesting depth exceeded"
		errCases := []struct {
			name    string
			src     string
			wantErr error
			wantMsg string
		}{
			{
				name:    "empty_escaped_backtick_body",
				src:     `from t | select { s = f"{\x60` + "`" + `}" }`,
				wantErr: ErrEmptyIdent,
			},
			{
				name:    "too_long_escaped_backtick_body_ascii_129",
				src:     `from t | select { s = f"{\x60` + strings.Repeat("a", 129) + "`" + `}" }`,
				wantErr: ErrIdentTooLong,
			},
			{
				name:    "too_long_unescaped_backtick_utf8_129",
				src:     "from t | select { `" + strings.Repeat("é", 64) + "a` }",
				wantErr: ErrIdentTooLong,
			},
			{
				name:    "unterminated_escaped_backtick_body",
				src:     `from t | select { s = f"{\x60abc" }`,
				wantErr: ErrUnterminatedQuotedIdent,
			},
			{
				name:    "unterminated_escaped_backtick_body_at_eof",
				src:     `from t | select { s = f"{\x60abc`,
				wantErr: ErrUnterminatedQuotedIdent,
			},
			// Nested cases actually hitting scanOuterEscapedBacktick.
			{
				name:    "nested_outer_escaped_backtick_empty",
				src:     `from t | select { s = f"{f\"{\x60` + "`" + `}\"}" }`,
				wantErr: ErrEmptyIdent,
			},
			{
				name:    "nested_outer_escaped_backtick_too_long_decoded",
				src:     `from t | select { s = f"{f\"{\x60` + strings.Repeat(`\x41`, 129) + "`" + `}\"}" }`,
				wantErr: ErrIdentTooLong,
			},
			{
				name:    "nested_outer_escaped_backtick_hit_outer_quote",
				src:     `from t | select { s = f"{f\"{\x60abc" }`,
				wantErr: ErrUnterminatedQuotedIdent,
			},
			{
				name:    "nested_outer_escaped_backtick_eof",
				src:     `from t | select { s = f"{f\"{\x60abc`,
				wantErr: ErrUnterminatedQuotedIdent,
			},
			{
				name:    "short_hex_escape",
				src:     `from t | select { s = f"{\x1}" }`,
				wantErr: ErrInvalidEscape,
			},
			{
				name:    "unicode_escape_missing_brace",
				src:     `from t | select { s = f"{\u1234}" }`,
				wantErr: ErrInvalidEscape,
			},
			{
				name:    "unicode_escape_unterminated",
				src:     `from t | select { s = f"{\u{1234`,
				wantErr: ErrInvalidEscape,
			},
			{
				name:    "nested_unterminated_outer_escaped_string",
				src:     `from t | select { s = f"{f\"unclosed" }`,
				wantErr: ErrUnterminatedString,
			},
			{
				name:    "nested_fstring_depth_exceeded",
				src:     `from t | select { s = ` + buildNestedFString(maxScannerFStringDepth+2) + ` }`,
				wantMsg: maxDepthMsg,
			},
			{
				name:    "outer_escaped_nested_fstring_depth_exceeded",
				src:     `from t | select { s = ` + buildOuterEscapedNestedFString(maxScannerFStringDepth+2) + ` }`,
				wantMsg: maxDepthMsg,
			},
		}
		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := scanAllStatements(tc.src, 32768)
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("%s err = %v, want %v", tc.name, err, tc.wantErr)
				}
				if tc.wantMsg != "" && err.Error() != tc.wantMsg {
					t.Fatalf("%s err = %q, want %q", tc.name, err.Error(), tc.wantMsg)
				}
			})
		}
	})
}

func buildNestedFString(depth int) string {
	expr := "x"
	for range depth {
		expr = `f"""{` + expr + `}"""`
	}
	return expr
}

func buildOuterEscapedNestedFString(depth int) string {
	var b strings.Builder
	b.WriteString(`f"""{f\"`)
	for range depth {
		b.WriteString(`{f"`)
	}
	b.WriteByte('x')
	for range depth {
		b.WriteString(`"}`)
	}
	b.WriteString(`\"` + `}"""`)
	return b.String()
}

func TestRenameColumnInExpr_OuterEscapedAndMultiQuote(t *testing.T) {
	cases := []struct {
		name   string
		expr   string
		oldCol string
		newCol string
		want   string
	}{
		{
			name:   "outer_escaped_nested_doubled_braces",
			expr:   `f"{f\"\{\{oldcol\}\} {oldcol}\"}"`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"{f"{{oldcol}} {newcol}"}"`,
		},
		{
			name:   "outer_escaped_mixed_doubled_brace_and_rename",
			expr:   `f"{f\"{\{oldcol\}} + {oldcol}\"}"`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"{f"{{oldcol}} + {newcol}"}"`,
		},
		{
			name:   "outer_escaped_backtick_renamed",
			expr:   `f"{\x60oldcol` + "`" + ` + 1}"`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"{newcol + 1}"`,
		},
		{
			name:   "outer_escaped_backtick_non_matching_preserved",
			expr:   `f"{\x60other` + "`" + ` + oldcol}"`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"{\x60other` + "`" + ` + newcol}"`,
		},
		{
			name:   "outer_escaped_comment_with_close_brace",
			expr:   "f\"{f\\\"{ # oldcol }\n oldcol }\\\"}\"",
			oldCol: "oldcol",
			newCol: "newcol",
			want:   "f\"{f\"{ # oldcol }\n newcol }\"}\"",
		},
		{
			name:   "outer_escaped_raw_string_with_brace",
			expr:   `f"{f\"{coalesce r\"oldcol}\" oldcol}\"}"`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"{f"{coalesce r"oldcol}" newcol}"}"`,
		},
		{
			name:   "triple_quote_nested_fstring",
			expr:   `f"""{f"{oldcol + 1}" + "oldcol"}"""`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"""{f"{newcol + 1}" + "oldcol"}"""`,
		},
		{
			name:   "quintuple_quote_nested_triple",
			expr:   `f"""""{f"""{oldcol}"""}"""""`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"""""{f"""{newcol}"""}"""""`,
		},
		{
			name:   "nested_fstring_escaped_close_brace",
			expr:   `f"{oldcol + 1\x7d"`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"{newcol + 1\x7d"`,
		},
		{
			name:   "outer_escaped_nested_double_quote_in_call",
			expr:   `f"{f\"{coalesce oldcol \"oldcol\"}\"}"`,
			oldCol: "oldcol",
			newCol: "newcol",
			want:   `f"{f"{coalesce newcol "oldcol"}"}"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RenameColumnInExpr(tc.expr, tc.oldCol, tc.newCol)
			if err != nil {
				t.Fatalf("RenameColumnInExpr(%q) err = %v", tc.expr, err)
			}
			if got != tc.want {
				t.Fatalf("RenameColumnInExpr(%q) = %q, want %q", tc.expr, got, tc.want)
			}
		})
	}

	malformed := []struct {
		name    string
		expr    string
		wantErr error
	}{
		{"invalid_hex_escape_in_fstring", `f"{\xZZ}"`, ErrInvalidEscape},
		{"unterminated_outer_escaped_backtick", `f"{\x60abc"`, ErrUnterminatedQuotedIdent},
		{"unterminated_nested_fstring", `f"{f\"unclosed"`, ErrUnterminatedString},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RenameColumnInExpr(tc.expr, "oldcol", "newcol"); !errors.Is(err, tc.wantErr) {
				t.Fatalf("RenameColumnInExpr(%q) err = %v, want %v", tc.expr, err, tc.wantErr)
			}
		})
	}
}
