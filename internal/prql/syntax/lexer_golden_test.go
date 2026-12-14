package syntax

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ghala.dev/internal/prql/token"
)

// updateGolden rewrites the committed snapshots instead of comparing against
// them. Run `go test ./internal/prql/syntax/ -run 'TestGolden(Tokens|AST)' -update`
// after an intentional syntax change, then review the diff.
var updateGolden = flag.Bool("update", false, "rewrite the golden snapshots")

// TestGoldenTokens tokenizes every input under testdata/golden/lexer and compares the
// resulting token stream against its committed snapshot. The corpus covers the
// lexical surface — operators, every literal and string form, quoted
// identifiers, parameters, whitespace-sensitive ranges, comments, line wraps,
// and Unicode — so a change to any scanning rule shows up as a diff.
func TestGoldenTokens(t *testing.T) {
	inputs, err := filepath.Glob(filepath.Join("testdata", "golden", "lexer", "*.prql"))
	if err != nil {
		t.Fatalf("glob golden inputs: %v", err)
	}
	if len(inputs) == 0 {
		t.Fatal("no golden inputs found under testdata/golden/lexer")
	}

	for _, input := range inputs {
		name := strings.TrimSuffix(filepath.Base(input), ".prql")
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(input)
			if err != nil {
				t.Fatalf("read %s: %v", input, err)
			}
			tokens, err := TokenizeAll(string(src))
			if err != nil {
				t.Fatalf("tokenize %s: %v", input, err)
			}

			got := dumpTokens(tokens)
			golden := strings.TrimSuffix(input, ".prql") + ".golden"

			if *updateGolden {
				if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
					t.Fatalf("write %s: %v", golden, err)
				}
				return
			}

			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read %s (run with -update to create it): %v", golden, err)
			}
			if got != string(want) {
				t.Errorf(
					"token snapshot mismatch for %s\n--- got ---\n%s\n--- want ---\n%s",
					name,
					got,
					want,
				)
			}
		})
	}
}

// dumpTokens renders a token stream as a deterministic snapshot: one token per
// line, with the literal quoted and a `space` marker when inline whitespace
// preceded the token. The marker is included because range binding is
// whitespace-sensitive. Source positions are omitted; they are covered by the
// position tests.
func dumpTokens(tokens []token.Token) string {
	var b strings.Builder
	for _, tok := range tokens {
		fmt.Fprintf(&b, "%s %q", tok.Type, tok.Literal)
		if tok.SpaceBefore {
			b.WriteString(" space")
		}
		b.WriteByte('\n')
	}
	return b.String()
}
