package syntax

import (
	"errors"
	"testing"
)

// TestParseLexerErrorPropagates verifies a lexing failure surfaces from the
// parser entry points (exercising acquireTokens' error path, where the pooled
// buffer is returned rather than leaked).
func TestParseLexerErrorPropagates(t *testing.T) {
	const bad = `from users | filter name == "unterminated`

	if _, err := ParseExpr(bad); !errors.Is(err, ErrUnterminatedString) {
		t.Errorf("ParseExpr err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParsePipeline(bad); !errors.Is(err, ErrUnterminatedString) {
		t.Errorf("ParsePipeline err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseStatement(bad); !errors.Is(err, ErrUnterminatedString) {
		t.Errorf("ParseStatement err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseStatements(bad); !errors.Is(err, ErrUnterminatedString) {
		t.Errorf("ParseStatements err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseDDL(bad); !errors.Is(err, ErrUnterminatedString) {
		t.Errorf("ParseDDL err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseDML(bad); !errors.Is(err, ErrUnterminatedString) {
		t.Errorf("ParseDML err = %v, want ErrUnterminatedString", err)
	}
}
