package lexer

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dgathogo/zenithdb/internal/prql/token"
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

// peekRune2 inspects the rune after the next one without advancing the lexer.
func (l *Lexer) peekRune2() rune {
	if l.readPos >= len(l.input) {
		return 0
	}
	_, w := utf8.DecodeRuneInString(l.input[l.readPos:])
	if l.readPos+w >= len(l.input) {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(l.input[l.readPos+w:])
	return r
}

// currentPos returns the Pos of the current rune.
func (l *Lexer) currentPos() token.Pos {
	return token.Pos{
		Offset: l.pos,
		Line:   l.line,
		Column: l.col,
	}
}

// NextToken scans and returns the next token.Token from the input stream.
func (l *Lexer) NextToken() (token.Token, error) {
	for {
		l.skipWhitespace()

		if l.ch == '#' {
			l.skipComment()
			continue
		}

		// Line-wrap marker: a `\` at the start of a line joins it to the
		// previous logical line. It produces no token.
		if l.ch == '\\' {
			l.readRune()
			continue
		}

		// If newline occurs outside bracket/brace nesting, emit token.TokenNewline
		if l.ch == '\n' {
			if l.nestingDepth > 0 {
				l.readRune()
				continue
			}
			// A newline followed (after whitespace/comments) by a line-wrap
			// marker is not a logical separator.
			if l.lineContinues() {
				l.readRune()
				continue
			}
			tok := token.Token{
				Type:    token.TokenNewline,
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
		return token.Token{Type: token.TokenEOF, Literal: "", Pos: startPos}, nil
	}

	switch l.ch {
	case '|':
		if l.peekRune() == '|' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenOr, Literal: "||", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenPipe, Literal: "|", Pos: startPos}, nil

	case '[':
		l.nestingDepth++
		l.readRune()
		return token.Token{Type: token.TokenLBrack, Literal: "[", Pos: startPos}, nil

	case ']':
		if l.nestingDepth > 0 {
			l.nestingDepth--
		}
		l.readRune()
		return token.Token{Type: token.TokenRBrack, Literal: "]", Pos: startPos}, nil

	case '{':
		l.nestingDepth++
		l.readRune()
		return token.Token{Type: token.TokenLBrace, Literal: "{", Pos: startPos}, nil

	case '}':
		if l.nestingDepth > 0 {
			l.nestingDepth--
		}
		l.readRune()
		return token.Token{Type: token.TokenRBrace, Literal: "}", Pos: startPos}, nil

	case '(':
		l.nestingDepth++
		l.readRune()
		return token.Token{Type: token.TokenLParen, Literal: "(", Pos: startPos}, nil

	case ')':
		if l.nestingDepth > 0 {
			l.nestingDepth--
		}
		l.readRune()
		return token.Token{Type: token.TokenRParen, Literal: ")", Pos: startPos}, nil

	case ':':
		l.readRune()
		return token.Token{Type: token.TokenColon, Literal: ":", Pos: startPos}, nil

	case ',':
		l.readRune()
		return token.Token{Type: token.TokenComma, Literal: ",", Pos: startPos}, nil

	case '.':
		if l.peekRune() == '.' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenRange, Literal: "..", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenDot, Literal: ".", Pos: startPos}, nil

	case '=':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenEq, Literal: "==", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenAssign, Literal: "=", Pos: startPos}, nil

	case '!':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenNeq, Literal: "!=", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenNot, Literal: "!", Pos: startPos}, nil

	case '<':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenLte, Literal: "<=", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenLt, Literal: "<", Pos: startPos}, nil

	case '>':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenGte, Literal: ">=", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenGt, Literal: ">", Pos: startPos}, nil

	case '&':
		if l.peekRune() == '&' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenAnd, Literal: "&&", Pos: startPos}, nil
		}
		ch := l.ch
		l.readRune()
		return token.Token{Type: token.TokenIllegal, Literal: string(ch), Pos: startPos}, nil

	case '+':
		l.readRune()
		return token.Token{Type: token.TokenPlus, Literal: "+", Pos: startPos}, nil

	case '-':
		l.readRune()
		return token.Token{Type: token.TokenMinus, Literal: "-", Pos: startPos}, nil

	case '*':
		if l.peekRune() == '*' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenPow, Literal: "**", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenStar, Literal: "*", Pos: startPos}, nil

	case '/':
		if l.peekRune() == '/' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenIntDiv, Literal: "//", Pos: startPos}, nil
		}
		l.readRune()
		return token.Token{Type: token.TokenSlash, Literal: "/", Pos: startPos}, nil

	case '?':
		if l.peekRune() == '?' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenCoalesce, Literal: "??", Pos: startPos}, nil
		}
		ch := l.ch
		l.readRune()
		return token.Token{Type: token.TokenIllegal, Literal: string(ch), Pos: startPos}, nil

	case '~':
		if l.peekRune() == '=' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenRegex, Literal: "~=", Pos: startPos}, nil
		}
		ch := l.ch
		l.readRune()
		return token.Token{Type: token.TokenIllegal, Literal: string(ch), Pos: startPos}, nil

	case '%':
		l.readRune()
		return token.Token{Type: token.TokenPercent, Literal: "%", Pos: startPos}, nil

	case '$':
		// Positional parameter: $1, $2, etc.
		l.readRune()
		numStart := l.pos
		for unicode.IsDigit(l.ch) {
			l.readRune()
		}
		if l.pos == numStart {
			return token.Token{Type: token.TokenIllegal, Literal: "$", Pos: startPos}, nil
		}
		paramLit := l.input[startPos.Offset:l.pos]
		return token.Token{Type: token.TokenParam, Literal: paramLit, Pos: startPos}, nil

	case '@':
		// Date / timestamp literal: @2026-09-15 or @2026-09-15T12:00:00Z
		l.readRune()
		dateStart := l.pos
		for isDateChar(l.ch) {
			l.readRune()
		}
		if l.pos == dateStart {
			return token.Token{Type: token.TokenIllegal, Literal: "@", Pos: startPos}, ErrInvalidDate
		}
		dateLit := l.input[dateStart:l.pos]
		return token.Token{Type: token.TokenDate, Literal: dateLit, Pos: startPos}, nil

	case '`':
		// BLOB literal in backticks
		l.readRune()
		blobStart := l.pos
		for l.ch != '`' && l.ch != 0 {
			l.readRune()
		}
		if l.ch == 0 {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, ErrUnterminatedBlob
		}
		blobLit := l.input[blobStart:l.pos]
		l.readRune() // consume closing `
		return token.Token{Type: token.TokenBlob, Literal: blobLit, Pos: startPos}, nil

	case '\'', '"':
		strLit, err := l.readString(l.ch)
		if err != nil {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
		}
		return token.Token{Type: token.TokenString, Literal: strLit, Pos: startPos}, nil
	}

	if isDigit(l.ch) {
		numLit := l.readNumber()
		return token.Token{Type: token.TokenNumber, Literal: numLit, Pos: startPos}, nil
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
		tokType := token.LookupKeyword(lower)
		return token.Token{Type: tokType, Literal: lower, Pos: startPos}, nil
	}

	ch := l.ch
	l.readRune()
	return token.Token{Type: token.TokenIllegal, Literal: string(ch), Pos: startPos}, nil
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

// lineContinues reports whether the next physical line begins with a `\` line
// wrap, meaning the current newline is not a logical separator. It skips
// whitespace, blank lines, and comments while looking ahead.
func (l *Lexer) lineContinues() bool {
	i := l.readPos // position just after the current '\n'
	for i < len(l.input) {
		r, w := utf8.DecodeRuneInString(l.input[i:])
		switch r {
		case ' ', '\t', '\r', '\n':
			i += w
		case '#':
			for i < len(l.input) {
				c, cw := utf8.DecodeRuneInString(l.input[i:])
				if c == '\n' {
					break
				}
				i += cw
			}
		case '\\':
			return true
		default:
			return false
		}
	}
	return false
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

// readNumber scans a numeric literal: decimal digits with optional `.` fraction
// and `e` exponent, `_` separators, or a `0x`/`0o`/`0b` radix prefix.
func (l *Lexer) readNumber() string {
	start := l.pos

	// Radix prefixes: 0x, 0o, 0b.
	if l.ch == '0' {
		switch l.peekRune() {
		case 'x', 'X', 'o', 'O', 'b', 'B':
			l.readRune() // consume '0'
			l.readRune() // consume the radix marker
			for isHexDigit(l.ch) || l.ch == '_' {
				l.readRune()
			}
			return l.input[start:l.pos]
		}
	}

	hasDot := false
	hasExp := false
	for {
		switch {
		case isDigit(l.ch) || l.ch == '_':
			l.readRune()
		case !hasDot && l.ch == '.' && isDigit(l.peekRune()):
			hasDot = true
			l.readRune()
		case !hasExp && (l.ch == 'e' || l.ch == 'E') && l.exponentFollows():
			hasExp = true
			l.readRune() // consume 'e'
			if l.ch == '+' || l.ch == '-' {
				l.readRune()
			}
		default:
			return l.input[start:l.pos]
		}
	}
}

// exponentFollows reports whether the rune after an 'e' begins a valid exponent:
// an optional sign followed by a digit.
func (l *Lexer) exponentFollows() bool {
	next := l.peekRune()
	if isDigit(next) {
		return true
	}
	if next == '+' || next == '-' {
		return isDigit(l.peekRune2())
	}
	return false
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

func isHexDigit(ch rune) bool {
	return isDigit(ch) || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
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
func TokenizeAll(input string) ([]token.Token, error) {
	l := NewLexer(input)
	// Capacity hint: real-world queries average one token per ~3 input bytes.
	// Preallocating avoids repeated slice-growth copies during scanning.
	tokens := make([]token.Token, 0, 16+len(input)/3)
	for {
		tok, err := l.NextToken()
		if err != nil {
			return nil, err
		}
		if tok.Type == token.TokenEOF {
			break
		}
		tokens = append(tokens, tok)
	}
	return tokens, nil
}
