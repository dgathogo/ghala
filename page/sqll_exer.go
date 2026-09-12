package page

import (
	"errors"
)

// TokenType enumerates SQL lexer token types.
type TokenType uint8

const (
	// TokenEOF marks the end of input.
	TokenEOF TokenType = 0

	// TokenIdentifier is a table/column identifier ([a-z0-9_]+).
	TokenIdentifier TokenType = 1

	// TokenKeyword is a lowercase SQL keyword.
	TokenKeyword TokenType = 2

	// TokenString is a single-quoted string literal.
	TokenString TokenType = 3

	// TokenBlob is a backtick-delimited base64 BLOB literal.
	TokenBlob TokenType = 4

	// TokenParameter is a positional parameter ($1, $2, ...).
	TokenParameter TokenType = 5

	// TokenNumber is a numeric literal.
	TokenNumber TokenType = 6

	// TokenOperator is a comparison/arithmetic operator.
	TokenOperator TokenType = 7

	// TokenPunct is punctuation (parens, comma, dot, semicolon).
	TokenPunct TokenType = 8
)

var (
	// ErrUnterminatedString indicates a string literal was not closed.
	ErrUnterminatedString = errors.New("unterminated string literal")

	// ErrUnterminatedIdentifier indicates a quoted identifier was not closed.
	ErrUnterminatedIdentifier = errors.New("unterminated quoted identifier")

	// ErrUnterminatedBlob indicates a BLOB literal was not closed.
	ErrUnterminatedBlob = errors.New("unterminated blob literal")

	// ErrUnterminatedComment indicates a block comment was not closed.
	ErrUnterminatedComment = errors.New("unterminated block comment")

	// ErrInvalidCharacter indicates an unexpected character in the input.
	ErrInvalidCharacter = errors.New("invalid character in SQL input")
)

// Token represents a single SQL lexer token.
type Token struct {
	Type TokenType
	Text []byte
	Pos  int
}

// SQLLexer tokenizes a SQL statement into a stream of tokens (SPEC.md Section 6).
type SQLLexer struct {
	input []byte
	pos   int
}

// NewSQLLexer creates a lexer over the given SQL input.
func NewSQLLexer(input []byte) *SQLLexer {
	return &SQLLexer{input: input}
}

// isIdentChar reports whether c is a valid identifier character ([a-zA-Z0-9_], normalized to lowercase).
func isIdentChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// isDigit reports whether c is a decimal digit.
func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// peek returns the byte at the current position, or 0 at EOF.
func (lx *SQLLexer) peek() byte {
	if lx.pos >= len(lx.input) {
		return 0
	}
	return lx.input[lx.pos]
}

// peekNext returns the byte one position ahead, or 0 at EOF.
func (lx *SQLLexer) peekNext() byte {
	if lx.pos+1 >= len(lx.input) {
		return 0
	}
	return lx.input[lx.pos+1]
}

// skipWhitespaceAndComments advances past whitespace and comments.
func (lx *SQLLexer) skipWhitespaceAndComments() error {
	for {
		c := lx.peek()
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			lx.pos++
			continue
		}
		if c == '-' && lx.peekNext() == '-' {
			// Line comment: skip to end of line
			for lx.pos < len(lx.input) && lx.input[lx.pos] != '\n' {
				lx.pos++
			}
			continue
		}
		if c == '/' && lx.peekNext() == '*' {
			// Block comment: skip to closing */
			lx.pos += 2
			closed := false
			for lx.pos < len(lx.input) {
				if lx.input[lx.pos] == '*' && lx.pos+1 < len(lx.input) && lx.input[lx.pos+1] == '/' {
					lx.pos += 2
					closed = true
					break
				}
				lx.pos++
			}
			if !closed {
				return ErrUnterminatedComment
			}
			continue
		}
		break
	}
	return nil
}

// Next returns the next token from the input, or TokenEOF at the end.
func (lx *SQLLexer) Next() (Token, error) {
	if err := lx.skipWhitespaceAndComments(); err != nil {
		return Token{}, err
	}

	start := lx.pos
	c := lx.peek()
	if c == 0 {
		return Token{Type: TokenEOF, Pos: start}, nil
	}

	// Identifier or keyword
	if isIdentChar(c) {
		for lx.pos < len(lx.input) && isIdentChar(lx.input[lx.pos]) {
			lx.pos++
		}
		text := lx.input[start:lx.pos]
		// Normalize to lowercase
		lower := make([]byte, len(text))
		for i, b := range text {
			if b >= 'A' && b <= 'Z' {
				lower[i] = b + 32
			} else {
				lower[i] = b
			}
		}
		if isKeyword(lower) {
			return Token{Type: TokenKeyword, Text: lower, Pos: start}, nil
		}
		return Token{Type: TokenIdentifier, Text: lower, Pos: start}, nil
	}

	// Number
	if isDigit(c) {
		for lx.pos < len(lx.input) && isDigit(lx.input[lx.pos]) {
			lx.pos++
		}
		if lx.peek() == '.' && isDigit(lx.peekNext()) {
			lx.pos++
			for lx.pos < len(lx.input) && isDigit(lx.input[lx.pos]) {
				lx.pos++
			}
		}
		return Token{Type: TokenNumber, Text: lx.input[start:lx.pos], Pos: start}, nil
	}

	// String literal
	if c == '\'' {
		return lx.lexString(start)
	}

	// Double-quoted identifier (case-preserving, SPEC.md / PostgreSQL standard)
	if c == '"' {
		return lx.lexQuotedIdentifier(start)
	}

	// BLOB literal
	if c == '`' {
		return lx.lexBlob(start)
	}

	// Positional parameter
	if c == '$' {
		if isDigit(lx.peekNext()) {
			lx.pos++
			for lx.pos < len(lx.input) && isDigit(lx.input[lx.pos]) {
				lx.pos++
			}
			return Token{Type: TokenParameter, Text: lx.input[start+1 : lx.pos], Pos: start}, nil
		}
		return Token{}, ErrInvalidCharacter
	}

	// Operators
	if c == '=' || c == '<' || c == '>' || c == '!' || c == '+' || c == '-' || c == '*' || c == '/' || c == '%' {
		if (c == '<' && lx.peekNext() == '=') || (c == '>' && lx.peekNext() == '=') ||
			(c == '!' && lx.peekNext() == '=') || (c == '<' && lx.peekNext() == '>') {
			lx.pos += 2
			return Token{Type: TokenOperator, Text: lx.input[start:lx.pos], Pos: start}, nil
		}
		lx.pos++
		return Token{Type: TokenOperator, Text: lx.input[start:lx.pos], Pos: start}, nil
	}

	// Punctuation
	if c == '(' || c == ')' || c == ',' || c == '.' || c == ';' {
		lx.pos++
		return Token{Type: TokenPunct, Text: lx.input[start:lx.pos], Pos: start}, nil
	}

	return Token{}, ErrInvalidCharacter
}

// lexString tokenizes a single-quoted string literal, handling ” and backslash escapes.
func (lx *SQLLexer) lexString(start int) (Token, error) {
	lx.pos++ // consume opening quote
	var out []byte
	for {
		if lx.pos >= len(lx.input) {
			return Token{}, ErrUnterminatedString
		}
		c := lx.input[lx.pos]
		if c == '\'' {
			if lx.pos+1 < len(lx.input) && lx.input[lx.pos+1] == '\'' {
				// Escaped single quote
				out = append(out, '\'')
				lx.pos += 2
				continue
			}
			lx.pos++ // consume closing quote
			return Token{Type: TokenString, Text: out, Pos: start}, nil
		}
		if c == '\\' && lx.pos+1 < len(lx.input) {
			// Backslash escape: take the next character literally
			out = append(out, lx.input[lx.pos+1])
			lx.pos += 2
			continue
		}
		out = append(out, c)
		lx.pos++
	}
}

// lexBlob tokenizes a backtick-delimited base64 BLOB literal.
func (lx *SQLLexer) lexBlob(start int) (Token, error) {
	lx.pos++ // consume opening backtick
	contentStart := lx.pos
	for lx.pos < len(lx.input) && lx.input[lx.pos] != '`' {
		lx.pos++
	}
	if lx.pos >= len(lx.input) {
		return Token{}, ErrUnterminatedBlob
	}
	content := lx.input[contentStart:lx.pos]
	lx.pos++ // consume closing backtick
	return Token{Type: TokenBlob, Text: content, Pos: start}, nil
}

// lexQuotedIdentifier tokenizes a double-quoted identifier ("name"), preserving case
// and supporting doubled-quote ("") and backslash (\") escapes.
func (lx *SQLLexer) lexQuotedIdentifier(start int) (Token, error) {
	lx.pos++ // consume opening quote
	var out []byte
	for {
		if lx.pos >= len(lx.input) {
			return Token{}, ErrUnterminatedIdentifier
		}
		c := lx.input[lx.pos]
		if c == '"' {
			if lx.pos+1 < len(lx.input) && lx.input[lx.pos+1] == '"' {
				// Escaped double quote ("")
				out = append(out, '"')
				lx.pos += 2
				continue
			}
			lx.pos++ // consume closing quote
			return Token{Type: TokenIdentifier, Text: out, Pos: start}, nil
		}
		if c == '\\' && lx.pos+1 < len(lx.input) {
			// Backslash escape: take the next character literally
			out = append(out, lx.input[lx.pos+1])
			lx.pos += 2
			continue
		}
		out = append(out, c)
		lx.pos++
	}
}

// isKeyword reports whether the lowercase text is a SQL keyword.
func isKeyword(text []byte) bool {
	switch string(text) {
	case "select", "from", "where", "insert", "into", "values", "update", "set",
		"delete", "create", "table", "type", "index", "on", "drop", "alter",
		"rename", "to", "add", "column", "begin", "commit", "rollback", "flush",
		"indexes", "join", "inner", "left", "group", "by", "having", "order",
		"limit", "offset", "distinct", "union", "all", "case", "when", "then",
		"else", "end", "and", "or", "not", "null", "is", "in", "exists",
		"count", "sum", "avg", "min", "max", "as", "asc", "desc", "coalesce",
		"pragma", "checkpoint", "information_schema", "tables", "columns",
		"schemata", "primary", "key", "unique", "references", "foreign":
		return true
	default:
		return false
	}
}
