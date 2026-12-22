package prql_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/syntax"
)

func TestRenameColumnInExpr_FStringNoFallthroughCorruption(t *testing.T) {
	cases := []struct {
		name string
		expr string
		want string
	}{
		{
			name: "escaped_nested_string_brace_b",
			expr: `f"{coalesce a \"{b}\"}"`,
			want: `f"{coalesce a \"{b}\"}"`,
		},
		{
			name: "raw_nested_string_brace_b",
			expr: `f"{coalesce a "{b}"}"`,
			want: `f"{coalesce a "{b}"}"`,
		},
		{
			name: "comment_brace_b",
			expr: "f\"{a # {b}\n}\"",
			want: "f\"{a # {b}\n}\"",
		},
		{
			name: "outer_escaped_comment_close",
			expr: "f\"{b \\x23 }\n}\"",
			want: "f\"{c \\x23 }\n}\"",
		},
		{
			name: "outer_escaped_open_brace",
			expr: `f"{\x7b x = b }}"`,
			want: `f"{\x7b x = c } }"`,
		},
		{
			name: "multibyte_escaped_close_brace_x7d",
			expr: `f"{a\x7d"`,
			want: `f"{a\x7d"`,
		},
		{
			name: "escaped_close_brace_backslash",
			expr: `f"{a\}"`,
			want: `f"{a\}"`,
		},
		{
			name: "multibyte_escaped_close_brace_unicode",
			expr: `f"{b\u{7d}"`,
			want: `f"{c\u{7d}"`,
		},
		{
			name: "triple_quoted_outer_escaped_nested_quote",
			expr: `f"""{coalesce b "a\"b"}"""`,
			want: `f"""{coalesce c "a\"b"}"""`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := prql.RenameColumnInExpr(tc.expr, "b", "c")
			if err != nil {
				t.Fatalf("RenameColumnInExpr(%q) err = %v", tc.expr, err)
			}
			if got != tc.want {
				t.Fatalf("RenameColumnInExpr(%q) = %q, want %q", tc.expr, got, tc.want)
			}
		})
	}
}

func TestRenameColumnInExpr_LinearQuoteRun(t *testing.T) {
	// Valid expression under MaxQueryBytes with long non-closing quote runs inside f-string.
	run := strings.Repeat(`"`, 30000)
	expr := "f" + run + `"` + "{b}" + run + "x" + run + `"`
	start := time.Now()
	got, err := prql.RenameColumnInExpr(expr, "b", "c")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RenameColumnInExpr err = %v", err)
	}
	if !strings.Contains(got, "{c}") {
		t.Fatalf("expected {b} renamed to {c}")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("RenameColumnInExpr took %v (expected linear time)", elapsed)
	}
}

type repeatCommentReader struct {
	prefix  []byte
	bodyRem int
	suffix  []byte
	stage   int
}

func (r *repeatCommentReader) Read(p []byte) (int, error) {
	switch r.stage {
	case 0:
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		if len(r.prefix) == 0 {
			r.stage = 1
		}
		return n, nil
	case 1:
		if r.bodyRem <= 0 {
			r.stage = 2
			return r.Read(p)
		}
		n := min(len(p), r.bodyRem)
		for i := range n {
			p[i] = 'a'
		}
		r.bodyRem -= n
		return n, nil
	case 2:
		if len(r.suffix) == 0 {
			return 0, io.EOF
		}
		n := copy(p, r.suffix)
		r.suffix = r.suffix[n:]
		return n, nil
	default:
		return 0, io.EOF
	}
}

func TestStatementScanner_LongLeadingCommentBounded(t *testing.T) {
	r := &repeatCommentReader{
		prefix:  []byte("#"),
		bodyRem: 4 << 20, // 4 MiB comment
		suffix:  []byte("\nfrom users"),
	}
	sc := prql.NewStatementScanner(r, 4096)
	if !sc.Scan() {
		t.Fatalf("Scan() = false, err = %v", sc.Err())
	}
	if got := sc.Text(); got != "from users" {
		t.Fatalf("Text() = %q, want %q", got, "from users")
	}
}

func TestStatementScanner_LinearQuoteRuns(t *testing.T) {
	t.Run("quoted_string", func(t *testing.T) {
		run := strings.Repeat(`"`, 50001)
		src := "select " + run + "a" + strings.Repeat(`"`, 50000)
		sc := prql.NewStatementScanner(strings.NewReader(src), 2<<20)
		start := time.Now()
		if sc.Scan() || !errors.Is(sc.Err(), prql.ErrUnterminatedString) {
			t.Fatalf("Scan = (%q, %v), want ErrUnterminatedString", sc.Text(), sc.Err())
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Fatalf("scanQuotedString took %v (expected linear time)", d)
		}
	})

	t.Run("fstring", func(t *testing.T) {
		run := strings.Repeat(`"`, 50001)
		src := "select f" + run + "a" + strings.Repeat(`"`, 50000)
		sc := prql.NewStatementScanner(strings.NewReader(src), 2<<20)
		start := time.Now()
		if sc.Scan() || !errors.Is(sc.Err(), prql.ErrUnterminatedString) {
			t.Fatalf("Scan = (%q, %v), want ErrUnterminatedString", sc.Text(), sc.Err())
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Fatalf("scanFString took %v (expected linear time)", d)
		}
	})
}

func TestStatementScanner_OuterEscapedFStringParity(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"outer_escaped_comment_close", "from t | select { v = f\"{\\x23 \\\"}\n1}\" }"},
		{"outer_escaped_open_brace", `from t | select { v = f"{\x7b a = 1 }}" }`},
		{"outer_escaped_backtick_ident", "from t | select { v = f\"{\\x60a;b`}\" }"},
		{"triple_quoted_nested_quote", `from t | select { v = f"""{"a\"b"}""" }`},
		{"triple_quoted_nested_double_quote_run", `from t | select { v = f"""{"a\"\"b"}""" }`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := prql.NewStatementScanner(strings.NewReader(tc.src), 4096)
			if !sc.Scan() {
				t.Fatalf("Scan(%q) failed: %v", tc.src, sc.Err())
			}
			if sc.Text() != tc.src {
				t.Fatalf("Text() = %q, want %q", sc.Text(), tc.src)
			}
		})
	}
}

type dataPlusErrReader struct {
	data []byte
	err  error
	done bool
}

func (r *dataPlusErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	n := copy(p, r.data)
	return n, r.err
}

type zeroProgressReader struct{}

func (zeroProgressReader) Read([]byte) (int, error) { return 0, nil }

func TestStatementScanner_ReaderContracts(t *testing.T) {
	t.Run("preserves_error_returned_with_bytes", func(t *testing.T) {
		boom := errors.New("disk read boom")
		sc := prql.NewStatementScanner(&dataPlusErrReader{
			data: []byte("from users; from orders"),
			err:  boom,
		}, 4096)
		if !sc.Scan() || sc.Text() != "from users" {
			t.Fatalf("first Scan = (%q, %v), want from users", sc.Text(), sc.Err())
		}
		if sc.Scan() {
			t.Fatalf("expected second Scan to fail with boom, got %q", sc.Text())
		}
		if !errors.Is(sc.Err(), boom) {
			t.Fatalf("Err() = %v, want %v", sc.Err(), boom)
		}
	})

	t.Run("no_progress_guard", func(t *testing.T) {
		sc := prql.NewStatementScanner(zeroProgressReader{}, 4096)
		if sc.Scan() {
			t.Fatal("expected Scan to fail with io.ErrNoProgress")
		}
		if !errors.Is(sc.Err(), io.ErrNoProgress) {
			t.Fatalf("Err() = %v, want io.ErrNoProgress", sc.Err())
		}
	})

	t.Run("invalid_utf8_sentinel", func(t *testing.T) {
		sc := prql.NewStatementScanner(bytes.NewReader([]byte{0xff, 0xfe}), 4096)
		if sc.Scan() {
			t.Fatal("expected Scan to fail on invalid UTF-8")
		}
		if !errors.Is(sc.Err(), prql.ErrInvalidUTF8) {
			t.Fatalf("Err() = %v, want prql.ErrInvalidUTF8", sc.Err())
		}
	})
}

func TestFacadeReexportedSyntaxSentinels(t *testing.T) {
	if prql.MaxQueryBytes != syntax.MaxQueryBytes {
		t.Fatalf("MaxQueryBytes = %d, want %d", prql.MaxQueryBytes, syntax.MaxQueryBytes)
	}
	pairs := []struct {
		got  error
		want error
	}{
		{prql.ErrUnterminatedString, syntax.ErrUnterminatedString},
		{prql.ErrUnterminatedQuotedIdent, syntax.ErrUnterminatedQuotedIdent},
		{prql.ErrInvalidDate, syntax.ErrInvalidDate},
		{prql.ErrInvalidEscape, syntax.ErrInvalidEscape},
		{prql.ErrInputTooLarge, syntax.ErrInputTooLarge},
		{prql.ErrIdentTooLong, syntax.ErrIdentTooLong},
		{prql.ErrEmptyIdent, syntax.ErrEmptyIdent},
		{prql.ErrInvalidBlob, syntax.ErrInvalidBlob},
		{prql.ErrUnsupportedSyntax, syntax.ErrUnsupportedSyntax},
	}
	for _, p := range pairs {
		if !errors.Is(p.got, p.want) {
			t.Fatalf("re-exported %v does not match %v", p.got, p.want)
		}
	}
}

func TestNestedFStringBacktickScannerAndRename(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"triple_deep", "from t | select { s = f\"\"\"{f\"\"\"{f\"{`a\"b`}\"}\"\"\"}\"\"\" }"},
		{"double_escaped_both_quotes", "from t | select { s = f\"{f\\\"{`a\\\"b'c`}\\\"}\" }"},
		{"indirect_nested", "from t | select { s = f\"\"\"{coalesce f\"{`a\"b`}\" \"x\"}\"\"\" }"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := prql.NewStatementScanner(strings.NewReader(tc.input+";\nfrom u | take 1"), 4096)
			var stmts []string
			for sc.Scan() {
				stmts = append(stmts, sc.Text())
			}
			if err := sc.Err(); err != nil {
				t.Fatalf("StatementScanner: %v", err)
			}
			if len(stmts) != 2 {
				t.Fatalf("len(stmts) = %d, want 2: %q", len(stmts), stmts)
			}
			exprSrc := stmts[0][len("from t | select { s = ") : len(stmts[0])-2]
			got, err := prql.RenameColumnInExpr(exprSrc, `a"b`, "renamed")
			if err != nil {
				t.Fatalf("RenameColumnInExpr: %v", err)
			}
			if tc.name != "double_escaped_both_quotes" && got == exprSrc {
				t.Fatalf("expected rename change for %s, got unchanged %q", tc.name, got)
			}
		})
	}
}

func TestStatementScanner_RejectsSingleQuotedStrings(t *testing.T) {
	for _, bad := range []string{
		`from t | filter name == 'abc'`,
		`from t | filter name == '''abc'''`,
		`from t | filter name == r'abc'`,
		`from t | filter name == f'abc'`,
		`from t | filter data == x'00'`,
		`from t | select { v = f"{ 'a' }" }`,
	} {
		sc := prql.NewStatementScanner(strings.NewReader(bad), 4096)
		if sc.Scan() {
			t.Fatalf("Scan(%q) succeeded, want error", bad)
		}
		if err := sc.Err(); !errors.Is(err, prql.ErrUnsupportedSyntax) ||
			!strings.Contains(err.Error(), "single-quoted strings are not supported; use double quotes") {
			t.Fatalf("Scan(%q) err = %v, want ErrUnsupportedSyntax with double-quote hint", bad, err)
		}
	}
}
