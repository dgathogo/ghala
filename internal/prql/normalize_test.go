package prql

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeQuery_RedactionAndBounds(t *testing.T) {
	t.Run("redacts all literal kinds and strips comments", func(t *testing.T) {
		src := `
# lookup sensitive user record
from users
filter name == "alice_secret" && pin == '1234' && raw_tok == r"raw\nsecret" &&
  tag == f"prefix_{id}" && payload == x"deadbeef" && age >= 42 && score > 3.14 &&
  born == @2026-01-01 && active == true && deleted_at == null && ` + "`My Col`" + ` == $1
select { id, name, $label }
`
		got := NormalizeQuery(src)
		for _, leak := range []string{
			"alice_secret",
			"1234",
			"raw\\nsecret",
			"prefix_",
			"deadbeef",
			"42",
			"3.14",
			"2026-01-01",
			"lookup sensitive",
		} {
			if strings.Contains(got, leak) {
				t.Errorf("NormalizeQuery leaked %q in %q", leak, got)
			}
		}
		for _, keep := range []string{"from", "users", "`My Col`", "$1", "$label", "true", "null", "?"} {
			if !strings.Contains(got, keep) {
				t.Errorf("NormalizeQuery missing preserved token %q in %q", keep, got)
			}
		}
	})

	t.Run("lex error never leaks unclosed tail or removed s-string", func(t *testing.T) {
		for _, bad := range []string{
			`from users | filter token == "unterminated_super_secret_token`,
			`from users | derive { q = s"SELECT * FROM secrets WHERE key='abc'" }`,
		} {
			got := NormalizeQuery(bad)
			if strings.Contains(got, "unterminated_super_secret_token") || strings.Contains(got, "secrets") {
				t.Fatalf("NormalizeQuery(%q) leaked tail: %q", bad, got)
			}
			if !strings.Contains(got, "/* redacted */") {
				t.Fatalf("NormalizeQuery(%q) = %q, want /* redacted */ marker", bad, got)
			}
		}
	})

	t.Run("UTF-8 safe truncation", func(t *testing.T) {
		ident := strings.Repeat("α", 40)
		src := "from " + ident + " | filter id == 99"
		got := NormalizeQueryWithLimit(src, 25)
		if len(got) > 25 {
			t.Fatalf("len(got) = %d > 25: %q", len(got), got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8 after truncation: %q", got)
		}
	})

	t.Run("invalid UTF-8 in backtick identifier sanitized", func(t *testing.T) {
		src := "from `bad_\xff\xfe_col` | filter secret == \"leak_me\""
		got := NormalizeQuery(src)
		if !utf8.ValidString(got) {
			t.Fatalf("NormalizeQuery emitted invalid UTF-8: %q", got)
		}
		if strings.Contains(got, "leak_me") {
			t.Fatalf("literal leaked: %q", got)
		}
	})
}
