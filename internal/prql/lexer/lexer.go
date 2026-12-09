package lexer

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/prql/token"
)

const (
	// MaxQueryBytes is the default maximum input size (1 MiB) accepted by the
	// lexer and parser for interactive queries and scripts.
	MaxQueryBytes = 1 << 20
	// MaxIdentBytes is the maximum decoded UTF-8 byte length of an identifier.
	MaxIdentBytes = 128
)

var (
	// ErrUnterminatedString is returned when a string literal is not closed.
	ErrUnterminatedString = errors.New("unterminated string literal")
	// ErrUnterminatedQuotedIdent is returned when a backtick-quoted identifier
	// is not closed.
	ErrUnterminatedQuotedIdent = errors.New("unterminated quoted identifier")
	// ErrInvalidDate is returned when an @ date literal is empty or invalid.
	ErrInvalidDate = errors.New("invalid date literal")
	// ErrInvalidEscape is returned when a string escape sequence is malformed.
	ErrInvalidEscape = errors.New("invalid escape sequence")
	// ErrInputTooLarge is returned when the source exceeds the configured byte
	// limit (default MaxQueryBytes, capped at math.MaxInt32 for int32 Pos offsets).
	ErrInputTooLarge = errors.New("input exceeds maximum source size")
	// ErrIdentTooLong is returned when a decoded identifier exceeds MaxIdentBytes.
	ErrIdentTooLong = errors.New("identifier exceeds maximum length of 128 bytes")
	// ErrEmptyIdent is returned when a backtick-quoted identifier is empty (``).
	ErrEmptyIdent = errors.New("empty quoted identifier")
	// ErrInvalidBlob is returned when a hex blob literal x"..." / x'...' contains
	// non-hex characters or an odd number of hex digits.
	ErrInvalidBlob = errors.New("invalid hex blob literal")
	// ErrRemovedSyntax is returned when removed v0.3 lexical syntax (such as s"...")
	// is encountered.
	ErrRemovedSyntax = errors.New("removed v0.3 syntax is not supported in v1.0")
)

// maxSourceSize is the default source cap enforced by NewLexer and TokenizeAll.
// It is a variable so tests can lower it without allocating large strings.
var maxSourceSize = MaxQueryBytes

// Lexer converts PRQL source text into a stream of tokens.
type Lexer struct {
	input        string
	pos          int  // current byte offset in input
	readPos      int  // reading position in input (after current rune)
	ch           rune // current rune under inspection
	line         int  // current 1-based line
	col          int  // current 1-based column
	bracketDepth int  // nesting depth of [] and {} (suppresses newlines)
	spaceBefore  bool // inline whitespace was skipped before the current token
	tooLarge     bool // input exceeds limit; every NextToken errors
}

// NewLexer initializes a Lexer enforcing the default MaxQueryBytes limit.
func NewLexer(input string) *Lexer {
	return NewLexerWithLimit(input, maxSourceSize)
}

// NewLexerWithLimit initializes a Lexer enforcing maxBytes (clamped to
// math.MaxInt32 so token.Pos offsets never overflow; maxBytes <= 0 uses the
// default MaxQueryBytes).
func NewLexerWithLimit(input string, maxBytes int) *Lexer {
	limit := effectiveByteLimit(maxBytes)
	l := &Lexer{
		input:    input,
		line:     1,
		col:      0,
		tooLarge: len(input) > limit,
	}
	l.readRune()
	return l
}

func effectiveByteLimit(maxBytes int) int {
	if maxBytes <= 0 {
		return maxSourceSize
	}
	if maxBytes > math.MaxInt32 {
		return math.MaxInt32
	}
	return maxBytes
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
		Offset: int32(l.pos),
		Line:   int32(l.line),
		Column: int32(l.col),
	}
}

// NextToken scans and returns the next token.Token from the input stream,
// recording whether inline whitespace preceded it.
func (l *Lexer) NextToken() (token.Token, error) {
	if l.tooLarge {
		return token.Token{}, ErrInputTooLarge
	}
	tok, err := l.nextToken()
	tok.SpaceBefore = l.spaceBefore
	l.spaceBefore = false
	return tok, err
}

func (l *Lexer) nextToken() (token.Token, error) {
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

		// If newline occurs outside []/{} nesting, emit token.TokenNewline.
		// Newlines inside (...) are preserved so multi-line pipelines inside
		// parenthesized groups (e.g. create view v = (...)) can separate steps.
		if l.ch == '\n' {
			if l.bracketDepth > 0 {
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

	case ';':
		l.readRune()
		return token.Token{Type: token.TokenSemicolon, Literal: ";", Pos: startPos}, nil

	case '[':
		l.bracketDepth++
		l.readRune()
		return token.Token{Type: token.TokenLBrack, Literal: "[", Pos: startPos}, nil

	case ']':
		if l.bracketDepth > 0 {
			l.bracketDepth--
		}
		l.readRune()
		return token.Token{Type: token.TokenRBrack, Literal: "]", Pos: startPos}, nil

	case '{':
		l.bracketDepth++
		l.readRune()
		return token.Token{Type: token.TokenLBrace, Literal: "{", Pos: startPos}, nil

	case '}':
		if l.bracketDepth > 0 {
			l.bracketDepth--
		}
		l.readRune()
		return token.Token{Type: token.TokenRBrace, Literal: "}", Pos: startPos}, nil

	case '(':
		l.readRune()
		return token.Token{Type: token.TokenLParen, Literal: "(", Pos: startPos}, nil

	case ')':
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
		if l.peekRune() == '>' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenFatArrow, Literal: "=>", Pos: startPos}, nil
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
		if l.peekRune() == '>' {
			l.readRune()
			l.readRune()
			return token.Token{Type: token.TokenArrow, Literal: "->", Pos: startPos}, nil
		}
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
		l.readRune()
		return token.Token{Type: token.TokenTilde, Literal: "~", Pos: startPos}, nil

	case '%':
		l.readRune()
		return token.Token{Type: token.TokenPercent, Literal: "%", Pos: startPos}, nil

	case '$':
		// Parameter: $1, $id, etc. The id is an alphanumeric string.
		l.readRune()
		idStart := l.pos
		for isIdentPart(l.ch) {
			l.readRune()
		}
		if l.pos == idStart {
			return token.Token{Type: token.TokenIllegal, Literal: "$", Pos: startPos}, nil
		}
		paramName := l.input[idStart:l.pos]
		if len(paramName) > MaxIdentBytes {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, ErrIdentTooLong
		}
		return token.Token{
			Type:    token.TokenParam,
			Literal: paramName,
			Pos:     startPos,
		}, nil

	case '@':
		// Date / timestamp literal: @2026-09-15 or @2026-09-15T12:00:00Z
		l.readRune()
		dateStart := l.pos
		for isDateChar(l.ch) {
			l.readRune()
		}
		if l.pos == dateStart {
			return token.Token{
				Type:    token.TokenIllegal,
				Literal: "@",
				Pos:     startPos,
			}, ErrInvalidDate
		}
		dateLit := l.input[dateStart:l.pos]
		return token.Token{Type: token.TokenDate, Literal: dateLit, Pos: startPos}, nil

	case '`':
		// Quoted identifier: `first name`. The body is taken verbatim (no
		// lowercasing, no escapes), matching PRQL.
		l.readRune() // consume opening backtick
		identStart := l.pos
		for l.ch != '`' && l.ch != 0 {
			l.readRune()
		}
		if l.ch == 0 {
			return token.Token{
				Type:    token.TokenIllegal,
				Literal: "",
				Pos:     startPos,
			}, ErrUnterminatedQuotedIdent
		}
		ident := l.input[identStart:l.pos]
		l.readRune() // consume closing backtick
		if len(ident) == 0 {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, ErrEmptyIdent
		}
		if len(ident) > MaxIdentBytes {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, ErrIdentTooLong
		}
		return token.Token{Type: token.TokenQuotedIdent, Literal: ident, Pos: startPos}, nil

	case '\'', '"':
		strLit, err := l.readString(l.ch, false)
		if err != nil {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
		}
		return token.Token{Type: token.TokenString, Literal: strLit, Pos: startPos}, nil
	}

	// Prefixed literals: r"…" (raw), f"…" (interpolated), x"…" (hex blob).
	// s"…" is rejected cleanly as removed v0.3 syntax. The prefix must be
	// immediately followed by a quote, so `f "x"` is still a call to `f`.
	if (l.ch == 'r' || l.ch == 'f' || l.ch == 'x' || l.ch == 's') &&
		(l.peekRune() == '\'' || l.peekRune() == '"') {
		prefix := l.ch
		l.readRune() // consume the prefix
		if prefix == 's' {
			return token.Token{
				Type:    token.TokenIllegal,
				Literal: "s",
				Pos:     startPos,
			}, fmt.Errorf("%w: s-string SQL escape literals", ErrRemovedSyntax)
		}
		if prefix == 'x' {
			body, err := l.readBlob(l.ch)
			if err != nil {
				return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
			}
			return token.Token{Type: token.TokenBlob, Literal: body, Pos: startPos}, nil
		}
		body, err := l.readString(l.ch, prefix == 'r')
		if err != nil {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
		}
		if prefix == 'f' {
			return token.Token{Type: token.TokenFString, Literal: body, Pos: startPos}, nil
		}
		return token.Token{Type: token.TokenString, Literal: body, Pos: startPos}, nil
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
		if len(identLit) > MaxIdentBytes || len(lower) > MaxIdentBytes {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, ErrIdentTooLong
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
		l.spaceBefore = true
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

// readString scans a string literal delimited by an odd run of quote
// characters (PRQL allows `'…'`, `"…"`, `”'…”'`, `"""…"""`, and longer odd
// runs). When raw is true, escape sequences are left untouched (r-strings).
//
// An even run of quotes is treated as a sequence of single-quote strings, so
// `""` is the empty string rather than an invalid delimiter.
func (l *Lexer) readString(quote rune, raw bool) (string, error) {
	delim := l.countQuoteRun(quote)
	if delim%2 == 0 {
		delim = 1
	}
	for range delim {
		l.readRune() // consume the opening delimiter
	}
	start := l.pos

	hasEscape := false
	for {
		if l.ch == 0 {
			return "", ErrUnterminatedString
		}
		// PRQL raw strings are single-line: a newline before the closing quote
		// leaves the literal unterminated. Regular strings may span lines.
		if raw && (l.ch == '\n' || l.ch == '\r') {
			return "", ErrUnterminatedString
		}
		if l.ch == quote && l.countQuoteRun(quote) >= delim {
			body := l.input[start:l.pos]
			for range delim {
				l.readRune() // consume the closing delimiter
			}
			if raw || !hasEscape {
				return body, nil
			}
			return decodeEscapes(body)
		}
		if l.ch == '\\' && !raw {
			hasEscape = true
			l.readRune() // consume the backslash
			if l.ch == 0 {
				return "", ErrUnterminatedString
			}
			l.readRune() // consume the escaped character
			continue
		}
		l.readRune()
	}
}

// readBlob scans a hex byte-string literal x"..." or x'...' containing zero or
// more pairs of hexadecimal digits [0-9A-Fa-f].
func (l *Lexer) readBlob(quote rune) (string, error) {
	l.readRune() // consume opening quote
	start := l.pos
	for {
		if l.ch == 0 {
			return "", ErrUnterminatedString
		}
		if l.ch == quote {
			body := l.input[start:l.pos]
			l.readRune() // consume closing quote
			if len(body)%2 != 0 {
				return "", fmt.Errorf("%w: odd number of hex digits", ErrInvalidBlob)
			}
			return body, nil
		}
		if !isHexDigit(l.ch) {
			return "", fmt.Errorf("%w: invalid hex character %q", ErrInvalidBlob, l.ch)
		}
		l.readRune()
	}
}

// countQuoteRun returns the number of consecutive quote runes starting at the
// current position, without advancing the lexer.
func (l *Lexer) countQuoteRun(quote rune) int {
	i := l.pos
	n := 0
	for i < len(l.input) {
		r, w := utf8.DecodeRuneInString(l.input[i:])
		if r != quote {
			break
		}
		n++
		i += w
	}
	return n
}

// decodeEscapes interprets the C-style escape sequences PRQL recognizes in a
// string body: \\ \' \" \b \f \n \r \t \xhh and \u{xxxx}. \xhh is a byte
// escape limited to ASCII (Rust semantics); \u{xxxx} is a Unicode code point.
func decodeEscapes(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			i++
			continue
		}
		i++
		if i >= len(s) {
			return "", ErrUnterminatedString
		}
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case 't':
			b.WriteByte('\t')
			i++
		case 'b':
			b.WriteByte('\b')
			i++
		case 'f':
			b.WriteByte('\f')
			i++
		case '\\':
			b.WriteByte('\\')
			i++
		case '\'':
			b.WriteByte('\'')
			i++
		case '"':
			b.WriteByte('"')
			i++
		case 'x':
			i++
			if i+2 > len(s) {
				return "", ErrInvalidEscape
			}
			// PRQL decodes \xhh as a code point (char::from_u32), but a byte
			// escape that yields a non-ASCII byte has no representation in a
			// UTF-8 string. Follow Rust instead: \xhh is a byte, and only ASCII
			// (0x00-0x7F) is valid. Use \u{...} for higher code points.
			v, err := strconv.ParseUint(s[i:i+2], 16, 8)
			if err != nil || v > 0x7F {
				return "", ErrInvalidEscape
			}
			b.WriteByte(byte(v))
			i += 2
		case 'u':
			i++
			if i >= len(s) || s[i] != '{' {
				return "", ErrInvalidEscape
			}
			i++
			end := strings.IndexByte(s[i:], '}')
			if end < 0 {
				return "", ErrInvalidEscape
			}
			v, err := strconv.ParseUint(s[i:i+end], 16, 32)
			// Reject anything that is not a valid UTF-8 code point: values above
			// U+10FFFF and the surrogate range U+D800-U+DFFF.
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", ErrInvalidEscape
			}
			b.WriteRune(rune(v))
			i += end + 1
		default:
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String(), nil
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
	return TokenizeInto(nil, input)
}

// TokenizeAllWithLimit tokenizes input using a custom maximum byte limit.
func TokenizeAllWithLimit(input string, maxBytes int) ([]token.Token, error) {
	return TokenizeIntoWithLimit(nil, input, maxBytes)
}

// TokenizeInto appends the non-EOF tokens of input to dst and returns the
// result, or the first encountered error. It reuses dst's backing array when it
// has capacity, so a caller that parses repeatedly (for example a parser
// holding a pooled buffer) avoids re-allocating the token slice on every call.
// The returned slice aliases dst and is only valid until the next call that
// reuses the same buffer.
func TokenizeInto(dst []token.Token, input string) ([]token.Token, error) {
	return TokenizeIntoWithLimit(dst, input, maxSourceSize)
}

// TokenizeIntoWithLimit appends the non-EOF tokens of input to dst, enforcing
// maxBytes instead of the default MaxQueryBytes limit.
func TokenizeIntoWithLimit(dst []token.Token, input string, maxBytes int) ([]token.Token, error) {
	l := NewLexerWithLimit(input, maxBytes)
	if l.tooLarge {
		return nil, ErrInputTooLarge
	}
	// Capacity hint: tokens average ~4 input bytes (identifiers 3-5, operators
	// 1-2, plus separating whitespace), so len/4 covers realistic queries with
	// no slice growth; the +14 covers short, delimiter-dense inputs such as
	// tuple/array literals. Cap the preallocation at the default query hint so
	// large custom-limit blobs (for example TOASTed dump literals) do not reserve
	// gigabytes for a handful of tokens.
	hint := min(len(input)/4+14, maxSourceSize/4+14)
	dst = dst[:0]
	if cap(dst) < hint {
		dst = make([]token.Token, 0, hint)
	}
	for {
		tok, err := l.NextToken()
		if err != nil {
			return nil, err
		}
		if tok.Type == token.TokenEOF {
			break
		}
		dst = append(dst, tok)
	}
	return dst, nil
}
