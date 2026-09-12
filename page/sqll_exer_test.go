package page

import (
	"errors"
	"testing"
)

// tokenDesc converts a token to a readable "type:text" string for assertions.
func tokenDesc(tok Token) string {
	switch tok.Type {
	case TokenEOF:
		return "EOF"
	case TokenIdentifier:
		return "id:" + string(tok.Text)
	case TokenKeyword:
		return "kw:" + string(tok.Text)
	case TokenString:
		return "str:" + string(tok.Text)
	case TokenBlob:
		return "blob:" + string(tok.Text)
	case TokenParameter:
		return "param:" + string(tok.Text)
	case TokenNumber:
		return "num:" + string(tok.Text)
	case TokenOperator:
		return "op:" + string(tok.Text)
	case TokenPunct:
		return "punct:" + string(tok.Text)
	default:
		return "?"
	}
}

// tokenizeAll tokenizes the input and returns the descriptor strings (excluding EOF).
func tokenizeAll(t *testing.T, input []byte) []string {
	lex := NewSQLLexer(input)
	var descs []string
	for {
		tok, err := lex.Next()
		if err != nil {
			t.Fatalf("lex error: %v", err)
		}
		if tok.Type == TokenEOF {
			break
		}
		descs = append(descs, tokenDesc(tok))
	}
	return descs
}

func TestSQLLexer_IdentifiersAndKeywords(t *testing.T) {
	descs := tokenizeAll(t, []byte("select id from user_table"))
	expected := []string{"kw:select", "id:id", "kw:from", "id:user_table"}
	if len(descs) != len(expected) {
		t.Fatalf("token count = %d, expected %d", len(descs), len(expected))
	}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_KeywordsNormalizedToLowercase(t *testing.T) {
	// Keywords are normalized to lowercase even if written uppercase
	descs := tokenizeAll(t, []byte("SELECT Id FROM Users"))
	expected := []string{"kw:select", "id:id", "kw:from", "id:users"}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_StringLiterals(t *testing.T) {
	descs := tokenizeAll(t, []byte("'hello world'"))
	if len(descs) != 1 || descs[0] != "str:hello world" {
		t.Errorf("string literal = %q, expected str:hello world", descs)
	}

	// Escaped single quote (doubled)
	descs = tokenizeAll(t, []byte("'it''s'"))
	if len(descs) != 1 || descs[0] != "str:it's" {
		t.Errorf("escaped quote = %q, expected str:it's", descs)
	}

	// Backslash escape
	descs = tokenizeAll(t, []byte("'a\\b'"))
	if len(descs) != 1 || descs[0] != "str:ab" {
		t.Errorf("backslash escape = %q, expected str:ab", descs)
	}
}

func TestSQLLexer_BlobLiterals(t *testing.T) {
	// Backtick blob literal
	descs := tokenizeAll(t, []byte("`aGVsbG8=`"))
	if len(descs) != 1 || descs[0] != "blob:aGVsbG8=" {
		t.Errorf("blob literal = %q, expected blob:aGVsbG8=", descs)
	}

	// Zero-length blob
	descs = tokenizeAll(t, []byte("``"))
	if len(descs) != 1 || descs[0] != "blob:" {
		t.Errorf("empty blob = %q, expected blob:", descs)
	}
}

func TestSQLLexer_Parameters(t *testing.T) {
	descs := tokenizeAll(t, []byte("$1 $2 $10"))
	expected := []string{"param:1", "param:2", "param:10"}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_Operators(t *testing.T) {
	descs := tokenizeAll(t, []byte("= < > <= >= != <> + - * / %"))
	expected := []string{
		"op:=",
		"op:<",
		"op:>",
		"op:<=",
		"op:>=",
		"op:!=",
		"op:<>",
		"op:+",
		"op:-",
		"op:*",
		"op:/",
		"op:%",
	}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_Punctuation(t *testing.T) {
	descs := tokenizeAll(t, []byte("( , ) . ;"))
	expected := []string{"punct:(", "punct:,", "punct:)", "punct:.", "punct:;"}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_Comments(t *testing.T) {
	// Line comment
	descs := tokenizeAll(t, []byte("select -- comment\n id"))
	expected := []string{"kw:select", "id:id"}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("line comment token %d = %q, expected %q", i, descs[i], exp)
		}
	}

	// Block comment
	descs = tokenizeAll(t, []byte("select /* block */ id"))
	expected = []string{"kw:select", "id:id"}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("block comment token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_DotNotation(t *testing.T) {
	descs := tokenizeAll(t, []byte("address.zip"))
	expected := []string{"id:address", "punct:.", "id:zip"}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("dot notation token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_SelectStatement(t *testing.T) {
	descs := tokenizeAll(t, []byte("select name, age from users where age > $1"))
	expected := []string{
		"kw:select", "id:name", "punct:,", "id:age", "kw:from", "id:users",
		"kw:where", "id:age", "op:>", "param:1",
	}
	if len(descs) != len(expected) {
		t.Fatalf("token count = %d, expected %d", len(descs), len(expected))
	}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}

func TestSQLLexer_Errors(t *testing.T) {
	// Unterminated string
	lex := NewSQLLexer([]byte("'unterminated"))
	_, err := lex.Next()
	if !errors.Is(err, ErrUnterminatedString) {
		t.Errorf("expected ErrUnterminatedString, got %v", err)
	}

	// Unterminated block comment
	lex = NewSQLLexer([]byte("/* unterminated"))
	_, err = lex.Next()
	if !errors.Is(err, ErrUnterminatedComment) {
		t.Errorf("expected ErrUnterminatedComment, got %v", err)
	}

	// Unterminated double-quoted identifier
	lex = NewSQLLexer([]byte("\"unterminated"))
	_, err = lex.Next()
	if !errors.Is(err, ErrUnterminatedIdentifier) {
		t.Errorf("expected ErrUnterminatedIdentifier, got %v", err)
	}

	// Unterminated BLOB literal
	lex = NewSQLLexer([]byte("`unterminated"))
	_, err = lex.Next()
	if !errors.Is(err, ErrUnterminatedBlob) {
		t.Errorf("expected ErrUnterminatedBlob, got %v", err)
	}

	// Invalid character
	lex = NewSQLLexer([]byte("@"))
	_, err = lex.Next()
	if !errors.Is(err, ErrInvalidCharacter) {
		t.Errorf("expected ErrInvalidCharacter, got %v", err)
	}
}

func TestSQLLexer_DoubleQuotedIdentifiers(t *testing.T) {
	// 1. Basic double-quoted identifier
	descs := tokenizeAll(t, []byte(`"username"`))
	if len(descs) != 1 || descs[0] != "id:username" {
		t.Errorf("quoted identifier = %q, expected id:username", descs)
	}

	// 2. Case preservation for double-quoted identifiers (PostgreSQL standard)
	descs = tokenizeAll(t, []byte(`"MixedCaseIdentifier"`))
	if len(descs) != 1 || descs[0] != "id:MixedCaseIdentifier" {
		t.Errorf("quoted identifier case = %q, expected id:MixedCaseIdentifier", descs)
	}

	// 3. Keyword used as quoted identifier
	descs = tokenizeAll(t, []byte(`"select"`))
	if len(descs) != 1 || descs[0] != "id:select" {
		t.Errorf("quoted keyword = %q, expected id:select", descs)
	}

	// 4. Escaped double quote ("" inside quotes)
	descs = tokenizeAll(t, []byte(`"first""last"`))
	if len(descs) != 1 || descs[0] != `id:first"last` {
		t.Errorf("doubled quote = %q, expected id:first\"last", descs)
	}

	// 5. Backslash escape in quoted identifier
	descs = tokenizeAll(t, []byte(`"escaped\"quote"`))
	if len(descs) != 1 || descs[0] != `id:escaped"quote` {
		t.Errorf("backslash quote = %q, expected id:escaped\"quote", descs)
	}

	// 6. Statement with mixed quoted and unquoted identifiers
	descs = tokenizeAll(t, []byte(`select "Name", age from "UserTable"`))
	expected := []string{"kw:select", "id:Name", "punct:,", "id:age", "kw:from", "id:UserTable"}
	if len(descs) != len(expected) {
		t.Fatalf("token count = %d, expected %d", len(descs), len(expected))
	}
	for i, exp := range expected {
		if descs[i] != exp {
			t.Errorf("token %d = %q, expected %q", i, descs[i], exp)
		}
	}
}
