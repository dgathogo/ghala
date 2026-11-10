package parser

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/lexer"
)

// TestParseLexerErrorPropagates verifies a lexing failure surfaces from the
// parser entry points (exercising acquireTokens' error path, where the pooled
// buffer is returned rather than leaked).
func TestParseLexerErrorPropagates(t *testing.T) {
	const bad = `from users | filter name == "unterminated`

	if _, err := ParseExpr(bad); !errors.Is(err, lexer.ErrUnterminatedString) {
		t.Errorf("ParseExpr err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParsePipeline(bad); !errors.Is(err, lexer.ErrUnterminatedString) {
		t.Errorf("ParsePipeline err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseStatement(bad); !errors.Is(err, lexer.ErrUnterminatedString) {
		t.Errorf("ParseStatement err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseStatements(bad); !errors.Is(err, lexer.ErrUnterminatedString) {
		t.Errorf("ParseStatements err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseDDL(bad); !errors.Is(err, lexer.ErrUnterminatedString) {
		t.Errorf("ParseDDL err = %v, want ErrUnterminatedString", err)
	}
	if _, err := ParseDML(bad); !errors.Is(err, lexer.ErrUnterminatedString) {
		t.Errorf("ParseDML err = %v, want ErrUnterminatedString", err)
	}
}
