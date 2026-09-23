package prql

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// ErrUnterminatedString is returned when a string literal is not closed.
	ErrUnterminatedString = errors.New("unterminated string literal")
	// ErrUnterminatedBlob is returned when a backtick blob literal is not closed.
	ErrUnterminatedBlob = errors.New("unterminated blob literal")
	// ErrInvalidDate is returned when an @ date literal is empty or invalid.
	ErrInvalidDate = errors.New("invalid date literal")
)

// Lexer converts PRQL source text into a stream of tokens.
type Lexer struct {
	input        string
	pos          int  // current byte offset in input
	readPos      int  // reading position in input (after current rune)
	ch           rune // current rune under inspection
	line         int  // current 1-based line
	col          int  // current 1-based column
	nestingDepth int  // nesting depth of [], {}, ()
}

// NewLexer initializes a Lexer for the given input string.
func NewLexer(input string) *Lexer {
	l := &Lexer{
		input: input,
		line:  1,
		col:   0,
	}
	l.readRune()
	return l
}

// readRune advances the reading position by one rune.
func (l *Lexer) readRune() {
	if l.readPos >= len(l.input) {
		l.pos = l.readPos
		l.ch = 0
		return
	}
	r, width := utf8.DecodeRuneInString(l.input[l.readPos:])
	l.pos = l.readPos
	l.readPos += width
	l.ch = r
	if r == '\n' {
		l.line++
		l.col = 0
	} else {
		l.col++
	}
}

// peekRune inspects the next rune without advancing the lexer.
func (l *Lexer) peekRune() rune {
	if l.readPos >= len(l.input) {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(l.input[l.readPos:])
	return r
}

// currentPos returns the Pos of the current rune.
func (l *Lexer) currentPos() Pos {
	return Pos{
		Offset: l.pos,
		Line:   l.line,
		Column: l.col,
	}
}

// NextToken scans and returns the next Token from the input stream.
func (l *Lexer) NextToken() (Token, error) {
	for {
		l.skipWhitespace()

		if l.ch == '#' {
			l.skipComment()
			continue
		}

		// If newline occurs outside bracket/brace nesting, emit TokenNewline
		if l.ch == '\n' {
			if l.nestingDepth > 0 {
				l.readRune()
				continue
			}
			tok := Token{
				Type:    TokenNewline,
				Literal: "\n",
				Pos:     l.currentPos(),
			}
			l.readRune()
			// Collapse consecutive newlines and whitespace
			for l.ch == '\n' || l.ch == '\r' || l.ch == ' ' || l.ch == '\t' {
				l.readRune()
			}
			return tok, nil
		}

		break
	}

	startPos := l.currentPos()

	if l.ch == 0 {
		return Token{Type: TokenEOF, Literal: "", Pos: startPos}, nil
	}

	switch l.ch {
	case '|':
		if l.peekRune() == '|' {
			l.readRune()
			l.readRune()
			return Token{Type: TokenOr, Literal: "||", Pos: startPos}, nil
		}
		l.readRune()
		return Token{Type: TokenPipe, Literal: "|", Pos: startPos}, nil

	case '[':
		l.nestingDepth++
		l.readRune()
		return Token{Type: TokenLBrack, Literal: "[", Pos: startPos}, nil

	case ']':
		if l.nestingDepth > 0 {
			l.nestingDepth--
		}
		l.readRune()
		return Token{Type: TokenRBrack, Literal: "]", Pos: startPos}, nil

	case '{':
		l.nestingDepth++
		l.readRune()
		return Token{Type: TokenLBrace, Literal: "{", Pos: startPos}, nil

	case '}':
		if l.nestingDepth > 0 {
			l.nestingDepth--
		}
		l.readRune()
		return Token{Type: TokenRBrace, Literal: "}", Pos: startPos}, nil

	case '(':
		l.nestingDepth++
		l.readRune()
		return Token{Type: TokenLParen, Literal: "(", Pos: startPos}, nil

	case ')':
		if l.nestingDepth > 0 {
			l.nestingDepth--
		}
		l.readRune()
		return Token{Type: TokenRParen, Literal: ")", Pos: startPos}, nil

	case ':':
		l.readRune()
		return Token{Type: TokenColon, Literal: ":", Pos: startPos}, nil

	case ',':
		l.readRune()
		return Token{Type: TokenComma, Literal: ",", Pos: startPos}, nil

	case '.':
		l.readRune()
		return Token{Type: TokenDot, Literal: ".", Pos: startPos}, nil

	case '=':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return Token{Type: TokenEq, Literal: "==", Pos: startPos}, nil
		}
		l.readRune()
		return Token{Type: TokenAssign, Literal: "=", Pos: startPos}, nil

	case '!':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return Token{Type: TokenNeq, Literal: "!=", Pos: startPos}, nil
		}
		l.readRune()
		return Token{Type: TokenNot, Literal: "!", Pos: startPos}, nil

	case '<':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return Token{Type: TokenLte, Literal: "<=", Pos: startPos}, nil
		}
		l.readRune()
		return Token{Type: TokenLt, Literal: "<", Pos: startPos}, nil

	case '>':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return Token{Type: TokenGte, Literal: ">=", Pos: startPos}, nil
		}
		l.readRune()
		return Token{Type: TokenGt, Literal: ">", Pos: startPos}, nil

	case '&':
		if l.peekRune() == '&' {
			l.readRune()
			l.readRune()
			return Token{Type: TokenAnd, Literal: "&&", Pos: startPos}, nil
		}
		ch := l.ch
		l.readRune()
		return Token{Type: TokenIllegal, Literal: string(ch), Pos: startPos}, nil

	case '+':
		l.readRune()
		return Token{Type: TokenPlus, Literal: "+", Pos: startPos}, nil

	case '-':
		l.readRune()
		return Token{Type: TokenMinus, Literal: "-", Pos: startPos}, nil

	case '*':
		l.readRune()
		return Token{Type: TokenStar, Literal: "*", Pos: startPos}, nil

	case '/':
		l.readRune()
		return Token{Type: TokenSlash, Literal: "/", Pos: startPos}, nil

	case '%':
		l.readRune()
		return Token{Type: TokenPercent, Literal: "%", Pos: startPos}, nil

	case '$':
		// Positional parameter: $1, $2, etc.
		l.readRune()
		numStart := l.pos
		for unicode.IsDigit(l.ch) {
			l.readRune()
		}
		if l.pos == numStart {
			return Token{Type: TokenIllegal, Literal: "$", Pos: startPos}, nil
		}
		paramLit := l.input[startPos.Offset:l.pos]
		return Token{Type: TokenParam, Literal: paramLit, Pos: startPos}, nil

	case '@':
		// Date / timestamp literal: @2026-09-15 or @2026-09-15T12:00:00Z
		l.readRune()
		dateStart := l.pos
		for isDateChar(l.ch) {
			l.readRune()
		}
		if l.pos == dateStart {
			return Token{Type: TokenIllegal, Literal: "@", Pos: startPos}, ErrInvalidDate
		}
		dateLit := l.input[dateStart:l.pos]
		return Token{Type: TokenDate, Literal: dateLit, Pos: startPos}, nil

	case '`':
		// BLOB literal in backticks
		l.readRune()
		blobStart := l.pos
		for l.ch != '`' && l.ch != 0 {
			l.readRune()
		}
		if l.ch == 0 {
			return Token{Type: TokenIllegal, Literal: "", Pos: startPos}, ErrUnterminatedBlob
		}
		blobLit := l.input[blobStart:l.pos]
		l.readRune() // consume closing `
		return Token{Type: TokenBlob, Literal: blobLit, Pos: startPos}, nil

	case '\'', '"':
		strLit, err := l.readString(l.ch)
		if err != nil {
			return Token{Type: TokenIllegal, Literal: "", Pos: startPos}, err
		}
		return Token{Type: TokenString, Literal: strLit, Pos: startPos}, nil
	}

	if isDigit(l.ch) {
		numLit := l.readNumber()
		return Token{Type: TokenNumber, Literal: numLit, Pos: startPos}, nil
	}

	if isIdentStart(l.ch) {
		identLit := l.readIdentifier()
		// Fast path: identifiers are conventionally already lowercase; only
		// pay for strings.ToLower when an uppercase rune is present.
		lower := identLit
		for _, r := range identLit {
			if unicode.ToLower(r) != r {
				lower = strings.ToLower(identLit)
				break
			}
		}
		tokType := LookupKeyword(lower)
		return Token{Type: tokType, Literal: lower, Pos: startPos}, nil
	}

	ch := l.ch
	l.readRune()
	return Token{Type: TokenIllegal, Literal: string(ch), Pos: startPos}, nil
}

func (l *Lexer) skipWhitespace() {
	for l.ch == ' ' || l.ch == '\t' || l.ch == '\r' {
		l.readRune()
	}
}

func (l *Lexer) skipComment() {
	// Skip until end of line or EOF
	for l.ch != '\n' && l.ch != 0 {
		l.readRune()
	}
}

func (l *Lexer) readString(quote rune) (string, error) {
	l.readRune() // consume opening quote
	start := l.pos

	// Scan for the closing quote, tracking whether escapes appear.
	for l.ch != quote {
		if l.ch == 0 {
			return "", ErrUnterminatedString
		}
		if l.ch == '\\' {
			// Slow path: escapes require rewriting, so decode the remainder
			// through a builder, prefixed with the raw run scanned so far.
			var b strings.Builder
			b.WriteString(l.input[start:l.pos])
			for l.ch != quote {
				if l.ch == 0 {
					return "", ErrUnterminatedString
				}
				if l.ch == '\\' {
					l.readRune()
					switch l.ch {
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 't':
						b.WriteByte('\t')
					case '\\':
						b.WriteByte('\\')
					case '\'':
						b.WriteByte('\'')
					case '"':
						b.WriteByte('"')
					case 0:
						return "", ErrUnterminatedString
					default:
						b.WriteRune(l.ch)
					}
					l.readRune()
					continue
				}
				b.WriteRune(l.ch)
				l.readRune()
			}
			l.readRune() // consume closing quote
			return b.String(), nil
		}
		l.readRune()
	}

	// Fast path: no escapes — return a zero-copy slice of the input.
	lit := l.input[start:l.pos]
	l.readRune() // consume closing quote
	return lit, nil
}

func (l *Lexer) readNumber() string {
	start := l.pos
	hasDot := false
	for isDigit(l.ch) || (!hasDot && l.ch == '.' && isDigit(l.peekRune())) {
		if l.ch == '.' {
			hasDot = true
		}
		l.readRune()
	}
	return l.input[start:l.pos]
}

func (l *Lexer) readIdentifier() string {
	start := l.pos
	for isIdentPart(l.ch) {
		l.readRune()
	}
	return l.input[start:l.pos]
}

func isDigit(ch rune) bool {
	return ch >= '0' && ch <= '9'
}

func isIdentStart(ch rune) bool {
	return ch == '_' || unicode.IsLetter(ch)
}

func isIdentPart(ch rune) bool {
	return ch == '_' || unicode.IsLetter(ch) || unicode.IsDigit(ch)
}

func isDateChar(ch rune) bool {
	return isDigit(ch) || ch == '-' || ch == ':' || ch == 'T' || ch == 'Z' || ch == '.' || ch == '+'
}

// TokenizeAll is a helper that returns all non-EOF tokens or the first encountered error.
func TokenizeAll(input string) ([]Token, error) {
	l := NewLexer(input)
	// Capacity hint: real-world queries average one token per ~3 input bytes.
	// Preallocating avoids repeated slice-growth copies during scanning.
	tokens := make([]Token, 0, 16+len(input)/3)
	for {
		tok, err := l.NextToken()
		if err != nil {
			return nil, err
		}
		if tok.Type == TokenEOF {
			break
		}
		tokens = append(tokens, tok)
	}
	return tokens, nil
}
