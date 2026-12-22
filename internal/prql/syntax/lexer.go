package syntax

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
	// MaxParamIndex is the maximum 1-based parameter index permitted for
	// positional ($N) or named ($name) parameters.
	MaxParamIndex = 65535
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
	// ErrInvalidBlob is returned when a hex blob literal x"..." contains
	// non-hex characters or an odd number of hex digits.
	ErrInvalidBlob = errors.New("invalid hex blob literal")
	// ErrUnsupportedSyntax is returned when unsupported lexical syntax
	// (such as s"..." SQL literals or single-quoted strings) is encountered.
	ErrUnsupportedSyntax = errors.New("unsupported syntax")
	// ErrSStringUnsupported is returned when an s-string SQL literal (s"...") is encountered.
	ErrSStringUnsupported = fmt.Errorf("%w: s-string SQL literals are not supported", ErrUnsupportedSyntax)
	// ErrSingleQuotedString is returned when a single-quoted string or blob literal is encountered.
	ErrSingleQuotedString = fmt.Errorf(
		"%w: single-quoted strings are not supported; use double quotes \"...\"",
		ErrUnsupportedSyntax,
	)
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
	eof          bool // true only when readPos has passed end of input
	line         int  // current 1-based line
	col          int  // current 1-based column
	bracketDepth int  // nesting depth of [] and {} (suppresses newlines)
	spaceBefore  bool // inline whitespace was skipped before the current token
	tooLarge     bool // input exceeds limit; every NextToken errors
	contEnd      int  // memoized end offset of last lineContinues scan
	contResult   bool // memoized result of last lineContinues scan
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
		l.eof = true
		return
	}
	r, width := utf8.DecodeRuneInString(l.input[l.readPos:])
	l.pos = l.readPos
	l.readPos += width
	l.ch = r
	l.eof = false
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

	if l.eof {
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
		for l.ch != '`' && !l.eof {
			l.readRune()
		}
		if l.eof {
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

	case '\'':
		l.readRune()
		return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, ErrSingleQuotedString

	case '"':
		strLit, err := l.readString(l.ch, false)
		if err != nil {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
		}
		return token.Token{Type: token.TokenString, Literal: strLit, Pos: startPos}, nil
	}

	// Prefixed literals: r"…" (raw), f"…" (interpolated), x"…" (hex blob).
	// s"…" and single-quoted forms are rejected as unsupported syntax. The prefix
	// must be immediately followed by a quote, so `f "x"` is still a call to `f`.
	if (l.ch == 'r' || l.ch == 'f' || l.ch == 'x' || l.ch == 's') &&
		(l.peekRune() == '\'' || l.peekRune() == '"') {
		prefix := l.ch
		l.readRune() // consume the prefix
		if prefix == 's' {
			return token.Token{
				Type:    token.TokenIllegal,
				Literal: "s",
				Pos:     startPos,
			}, ErrSStringUnsupported
		}
		if l.ch == '\'' {
			l.readRune() // consume the opening single quote
			return token.Token{
				Type:    token.TokenIllegal,
				Literal: "",
				Pos:     startPos,
			}, ErrSingleQuotedString
		}
		if prefix == 'x' {
			body, err := l.readBlob(l.ch)
			if err != nil {
				return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
			}
			return token.Token{Type: token.TokenBlob, Literal: body, Pos: startPos}, nil
		}
		if prefix == 'f' {
			body, err := l.readFString(l.ch)
			if err != nil {
				return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
			}
			return token.Token{Type: token.TokenFString, Literal: body, Pos: startPos}, nil
		}
		body, err := l.readString(l.ch, prefix == 'r')
		if err != nil {
			return token.Token{Type: token.TokenIllegal, Literal: "", Pos: startPos}, err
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
	for l.ch != '\n' && !l.eof {
		l.readRune()
	}
}

// lineContinues reports whether the next physical line begins with a `\` line
// wrap, meaning the current newline is not a logical separator. It skips
// whitespace, blank lines, and comments while looking ahead.
func (l *Lexer) lineContinues() bool {
	if l.readPos < l.contEnd {
		return l.contResult
	}
	i := l.readPos // position just after the current '\n'
	res := false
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
			res = true
			l.contEnd = i
			l.contResult = res
			return res
		default:
			l.contEnd = i
			l.contResult = res
			return res
		}
	}
	l.contEnd = len(l.input)
	l.contResult = false
	return false
}

// readString scans a string literal delimited by an odd run of double-quote
// characters (`"…"`, `"""…"""`, and longer odd runs). When raw is true, escape
// sequences are left untouched (r-strings).
//
// An even run of quotes is treated as a sequence of single-character
// double-quote delimiters, so `""` is the empty string rather than an invalid delimiter.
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
		if l.eof {
			return "", ErrUnterminatedString
		}
		// PRQL raw strings are single-line: a newline before the closing quote
		// leaves the literal unterminated. Regular strings may span lines.
		if raw && (l.ch == '\n' || l.ch == '\r') {
			return "", ErrUnterminatedString
		}
		if l.ch == quote {
			run := l.countQuoteRun(quote)
			if run >= delim {
				body := l.input[start:l.pos]
				for range delim {
					l.readRune() // consume the closing delimiter
				}
				if raw || !hasEscape {
					return body, nil
				}
				return decodeEscapes(body)
			}
			for range run {
				l.readRune()
			}
			continue
		}
		if l.ch == '\\' && !raw {
			hasEscape = true
			l.readRune() // consume the backslash
			if l.eof {
				return "", ErrUnterminatedString
			}
			l.readRune() // consume the escaped character
			continue
		}
		l.readRune()
	}
}

// readBlob scans a hex byte-string literal x"..." containing zero or
// more pairs of hexadecimal digits [0-9A-Fa-f].
func (l *Lexer) readBlob(quote rune) (string, error) {
	l.readRune() // consume opening quote
	start := l.pos
	for {
		if l.eof {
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
		dec, nextIdx, err := DecodeEscape(s, i)
		if err != nil {
			return "", err
		}
		b.WriteString(dec)
		i = nextIdx
	}
	return b.String(), nil
}

// DecodeEscape decodes a single PRQL escape sequence starting at backslashIdx in s,
// returning the decoded UTF-8 string and the byte index immediately following the escape.
func DecodeEscape(s string, backslashIdx int) (string, int, error) {
	i := backslashIdx + 1
	if i >= len(s) {
		return "", 0, ErrUnterminatedString
	}
	switch s[i] {
	case 'n':
		return "\n", i + 1, nil
	case 'r':
		return "\r", i + 1, nil
	case 't':
		return "\t", i + 1, nil
	case 'b':
		return "\b", i + 1, nil
	case 'f':
		return "\f", i + 1, nil
	case '\\':
		return `\`, i + 1, nil
	case '\'':
		return `'`, i + 1, nil
	case '"':
		return `"`, i + 1, nil
	case 'x':
		i++
		if i+2 > len(s) {
			return "", 0, ErrInvalidEscape
		}
		v, err := strconv.ParseUint(s[i:i+2], 16, 8)
		if err != nil || v > 0x7F {
			return "", 0, ErrInvalidEscape
		}
		return string(byte(v)), i + 2, nil
	case 'u':
		i++
		if i >= len(s) || s[i] != '{' {
			return "", 0, ErrInvalidEscape
		}
		i++
		end := strings.IndexByte(s[i:], '}')
		if end < 0 {
			return "", 0, ErrInvalidEscape
		}
		v, err := strconv.ParseUint(s[i:i+end], 16, 32)
		if err != nil || !utf8.ValidRune(rune(v)) {
			return "", 0, ErrInvalidEscape
		}
		return string(rune(v)), i + end + 1, nil
	default:
		r, w := utf8.DecodeRuneInString(s[i:])
		return string(r), i + w, nil
	}
}

func (l *Lexer) readFString(quote rune) (string, error) {
	delim := l.countQuoteRun(quote)
	if delim%2 == 0 {
		delim = 1
	}
	for range delim {
		l.readRune()
	}

	var out strings.Builder
	depth := 0
	interpStartLen := 0
	for {
		if l.eof {
			return "", ErrUnterminatedString
		}
		if depth == 0 {
			if l.ch == quote {
				run := l.countQuoteRun(quote)
				if run >= delim {
					for range delim {
						l.readRune()
					}
					return out.String(), nil
				}
				for range run {
					out.WriteRune(quote)
					l.readRune()
				}
				continue
			}
			if l.ch == '\\' {
				dec, err := l.writeDecodedOuterEscape(&out)
				if err != nil {
					return "", err
				}
				if dec == "{" || dec == "}" {
					// Escaped literal braces must survive parseFStringParts without starting/ending interpolations.
					out.WriteString(dec)
				}
				continue
			}
			if l.ch == '{' {
				out.WriteByte('{')
				l.readRune()
				if l.ch == '{' {
					out.WriteByte('{')
					l.readRune()
				} else {
					interpStartLen = out.Len()
					depth = 1
				}
				continue
			}
			if l.ch == '}' {
				out.WriteByte('}')
				l.readRune()
				if l.ch == '}' {
					out.WriteByte('}')
					l.readRune()
				}
				continue
			}
			out.WriteRune(l.ch)
			l.readRune()
			continue
		}

		// Inside `{...}` interpolation expression: track nested braces, nested strings, backticks, comments.
		switch l.ch {
		case '{':
			depth++
			out.WriteByte('{')
			l.readRune()
		case '}':
			depth--
			out.WriteByte('}')
			l.readRune()
		case '#':
			for !l.eof && l.ch != '\n' {
				out.WriteRune(l.ch)
				l.readRune()
			}
		case '`':
			out.WriteByte('`')
			l.readRune()
			identStart := l.pos
			for !l.eof && l.ch != '`' {
				out.WriteRune(l.ch)
				l.readRune()
			}
			if l.eof {
				return "", ErrUnterminatedQuotedIdent
			}
			if l.pos == identStart {
				return "", ErrEmptyIdent
			}
			if l.pos-identStart > MaxIdentBytes {
				return "", ErrIdentTooLong
			}
			out.WriteByte('`')
			l.readRune()
		case '\'':
			return "", ErrSingleQuotedString
		case '"':
			raw := IsRawStringPrefix(l.input, l.pos)
			isFStr := IsFStringPrefix(l.input, l.pos)
			if err := l.copyNestedStringVerbatim(&out, l.ch, raw, isFStr, 1); err != nil {
				return "", err
			}
		case '\\':
			escStart := l.pos
			dec, nextIdx, err := DecodeEscape(l.input, l.pos)
			if err != nil {
				return "", err
			}
			for l.pos < nextIdx && !l.eof {
				l.readRune()
			}
			if depth == 1 && out.Len() == interpStartLen && dec == "{" {
				// Prevent "{{" from being misread as an escaped literal '{' by parseFStringParts.
				out.WriteByte(' ')
			}
			out.WriteString(dec)
			switch dec {
			case "{":
				depth++
			case "}":
				depth--
			case "#":
				for !l.eof && l.ch != '\n' {
					out.WriteRune(l.ch)
					l.readRune()
				}
			case "`":
				identStart := l.pos
				for !l.eof && l.ch != '`' {
					out.WriteRune(l.ch)
					l.readRune()
				}
				if l.eof {
					return "", ErrUnterminatedQuotedIdent
				}
				if l.pos == identStart {
					return "", ErrEmptyIdent
				}
				if l.pos-identStart > MaxIdentBytes {
					return "", ErrIdentTooLong
				}
				out.WriteByte('`')
				l.readRune()
			case "'":
				return "", ErrSingleQuotedString
			case `"`:
				isFStr := IsFStringPrefix(l.input, escStart)
				isRaw := IsRawStringPrefix(l.input, escStart)
				if err := l.scanOuterEscapedNested(
					&out, quote, delim, rune(dec[0]), isFStr, isRaw, false, 1,
				); err != nil {
					return "", err
				}
			}
		default:
			out.WriteRune(l.ch)
			l.readRune()
		}
	}
}

func (l *Lexer) writeDecodedOuterEscape(out *strings.Builder) (string, error) {
	dec, nextIdx, err := DecodeEscape(l.input, l.pos)
	if err != nil {
		return "", err
	}
	for l.pos < nextIdx && !l.eof {
		l.readRune()
	}
	out.WriteString(dec)
	return dec, nil
}

func (l *Lexer) copyNestedBacktickVerbatim(out *strings.Builder) error {
	out.WriteByte('`')
	l.readRune()
	identStart := l.pos
	for !l.eof && l.ch != '`' {
		out.WriteRune(l.ch)
		l.readRune()
	}
	if l.eof {
		return ErrUnterminatedQuotedIdent
	}
	if l.pos == identStart {
		return ErrEmptyIdent
	}
	if l.pos-identStart > MaxIdentBytes {
		return ErrIdentTooLong
	}
	out.WriteByte('`')
	l.readRune()
	return nil
}

func (l *Lexer) copyOuterEscapedBacktick(out *strings.Builder, outerQ rune, outerDelim int) error {
	startLen := out.Len()
	for !l.eof {
		if l.ch == '`' {
			identLen := out.Len() - startLen
			if identLen == 0 {
				return ErrEmptyIdent
			}
			if identLen > MaxIdentBytes {
				return ErrIdentTooLong
			}
			out.WriteByte('`')
			l.readRune()
			return nil
		}
		if l.ch == '\\' {
			if _, err := l.writeDecodedOuterEscape(out); err != nil {
				return err
			}
			continue
		}
		if l.ch == outerQ {
			run := l.countQuoteRun(outerQ)
			if run >= outerDelim {
				return ErrUnterminatedQuotedIdent
			}
			for range run {
				out.WriteRune(outerQ)
				l.readRune()
			}
			continue
		}
		out.WriteRune(l.ch)
		l.readRune()
	}
	return ErrUnterminatedQuotedIdent
}

func (l *Lexer) copyRawBytesUntil(out *strings.Builder, endPos int) {
	start := l.pos
	for l.pos < endPos && !l.eof {
		l.readRune()
	}
	out.WriteString(l.input[start:l.pos])
}

func (l *Lexer) copyLineCommentGuarded(out *strings.Builder, outerQ rune, outerDelim int) error {
	for !l.eof && l.ch != '\n' {
		if outerDelim > 0 && l.ch == '\\' {
			dec, err := l.writeDecodedOuterEscape(out)
			if err != nil {
				return err
			}
			if dec == "\n" {
				return nil
			}
			continue
		}
		if outerDelim > 0 && l.ch == outerQ {
			run := l.countQuoteRun(outerQ)
			if run >= outerDelim {
				return ErrUnterminatedString
			}
			for range run {
				out.WriteRune(outerQ)
				l.readRune()
			}
			continue
		}
		out.WriteRune(l.ch)
		l.readRune()
	}
	return nil
}

func (l *Lexer) consumeIfSecondBrace(out *strings.Builder, br byte, decodeOuter bool) (bool, error) {
	if l.eof {
		return false, nil
	}
	if l.ch == rune(br) {
		out.WriteByte(br)
		l.readRune()
		return true, nil
	}
	if l.ch == '\\' {
		dec, nextIdx, err := DecodeEscape(l.input, l.pos)
		if err == nil && len(dec) == 1 && dec[0] == br {
			if decodeOuter {
				if _, werr := l.writeDecodedOuterEscape(out); werr != nil {
					return false, werr
				}
			} else {
				l.copyRawBytesUntil(out, nextIdx)
			}
			return true, nil
		}
	}
	return false, nil
}

func (l *Lexer) copyOuterEscapedBacktickVerbatim(out *strings.Builder) error {
	decodedLen := 0
	for !l.eof {
		if l.ch == '`' {
			if decodedLen == 0 {
				return ErrEmptyIdent
			}
			if decodedLen > MaxIdentBytes {
				return ErrIdentTooLong
			}
			out.WriteByte('`')
			l.readRune()
			return nil
		}
		if l.ch == '\\' {
			dec, nextIdx, err := DecodeEscape(l.input, l.pos)
			if err != nil {
				return err
			}
			decodedLen += len(dec)
			l.copyRawBytesUntil(out, nextIdx)
			continue
		}
		if rlen := utf8.RuneLen(l.ch); rlen > 0 {
			decodedLen += rlen
		} else {
			decodedLen++
		}
		out.WriteRune(l.ch)
		l.readRune()
	}
	return ErrUnterminatedQuotedIdent
}

func (l *Lexer) copyOuterEscapedNestedVerbatim(
	out *strings.Builder,
	nestedQ rune,
	isFString, isRaw, requireInnerEsc bool,
	nestDepth int,
) error {
	if nestDepth > maxFStringDepth {
		return errors.New("maximum f-string nesting depth exceeded")
	}
	innerEsc := false
	depth := 0
	for !l.eof {
		if !isFString || depth == 0 {
			if l.ch == '\\' {
				dec, nextIdx, err := DecodeEscape(l.input, l.pos)
				if err != nil {
					return err
				}
				l.copyRawBytesUntil(out, nextIdx)
				if dec == string(nestedQ) && (isRaw || innerEsc == requireInnerEsc) {
					return nil
				}
				if isFString && !innerEsc && (dec == "{" || dec == "}") {
					doubled, berr := l.consumeIfSecondBrace(out, dec[0], false)
					if berr != nil {
						return berr
					}
					if !doubled && dec == "{" {
						depth = 1
					}
					innerEsc = false
					continue
				}
				innerEsc = !isRaw && !innerEsc && dec == `\`
				continue
			}
			if !requireInnerEsc && !innerEsc && l.ch == nestedQ {
				out.WriteRune(nestedQ)
				l.readRune()
				return nil
			}
			if isFString && !innerEsc && (l.ch == '{' || l.ch == '}') {
				br := l.ch
				out.WriteRune(br)
				l.readRune()
				doubled, berr := l.consumeIfSecondBrace(out, byte(br), false)
				if berr != nil {
					return berr
				}
				if !doubled && br == '{' {
					depth = 1
				}
				continue
			}
			out.WriteRune(l.ch)
			l.readRune()
			innerEsc = false
			continue
		}

		// Inside `{...}` interpolation of a verbatim outer-escaped nested f-string.
		switch l.ch {
		case '{':
			depth++
			out.WriteByte('{')
			l.readRune()
			innerEsc = false
		case '}':
			depth--
			out.WriteByte('}')
			l.readRune()
			innerEsc = false
		case '#':
			if err := l.copyLineCommentGuarded(out, 0, 0); err != nil {
				return err
			}
			innerEsc = false
		case '`':
			out.WriteByte('`')
			l.readRune()
			if err := l.copyOuterEscapedBacktickVerbatim(out); err != nil {
				return err
			}
			innerEsc = false
		case '\'':
			return ErrSingleQuotedString
		case '"':
			if !innerEsc {
				nestedF := IsFStringPrefix(l.input, l.pos)
				nestedRaw := IsRawStringPrefix(l.input, l.pos)
				q := l.ch
				out.WriteRune(q)
				l.readRune()
				if err := l.copyOuterEscapedNestedVerbatim(
					out, q, nestedF, nestedRaw, false, nestDepth+1,
				); err != nil {
					return err
				}
				innerEsc = false
				continue
			}
			out.WriteRune(l.ch)
			l.readRune()
			innerEsc = false
		case '\\':
			escStart := l.pos
			dec, nextIdx, err := DecodeEscape(l.input, l.pos)
			if err != nil {
				return err
			}
			l.copyRawBytesUntil(out, nextIdx)
			if !innerEsc {
				switch dec {
				case "{":
					depth++
					innerEsc = false
					continue
				case "}":
					depth--
					innerEsc = false
					continue
				case "#":
					if err := l.copyLineCommentGuarded(out, 0, 0); err != nil {
						return err
					}
					innerEsc = false
					continue
				case "`":
					if err := l.copyOuterEscapedBacktickVerbatim(out); err != nil {
						return err
					}
					innerEsc = false
					continue
				case "'":
					return ErrSingleQuotedString
				case `"`:
					nestedF := IsFStringPrefix(l.input, escStart)
					nestedRaw := IsRawStringPrefix(l.input, escStart)
					if err := l.copyOuterEscapedNestedVerbatim(
						out, rune(dec[0]), nestedF, nestedRaw, false, nestDepth+1,
					); err != nil {
						return err
					}
					innerEsc = false
					continue
				}
			} else if dec == `"` {
				if err := l.copyOuterEscapedNestedVerbatim(
					out, rune(dec[0]), false, false, true, nestDepth+1,
				); err != nil {
					return err
				}
				innerEsc = false
				continue
			} else if dec == "'" {
				return ErrSingleQuotedString
			}
			innerEsc = !innerEsc && dec == `\`
		default:
			out.WriteRune(l.ch)
			l.readRune()
			innerEsc = false
		}
	}
	return ErrUnterminatedString
}

func (l *Lexer) copyNestedStringVerbatim(
	out *strings.Builder,
	q rune,
	raw, isFString bool,
	nestDepth int,
) error {
	if nestDepth > maxFStringDepth {
		return errors.New("maximum f-string nesting depth exceeded")
	}
	nDelim := l.countQuoteRun(q)
	if nDelim%2 == 0 {
		nDelim = 1
	}
	for range nDelim {
		out.WriteRune(q)
		l.readRune()
	}
	depth := 0
	for {
		if l.eof {
			return ErrUnterminatedString
		}
		if !isFString || depth == 0 {
			if raw && (l.ch == '\n' || l.ch == '\r') {
				return ErrUnterminatedString
			}
			if l.ch == q {
				run := l.countQuoteRun(q)
				if run >= nDelim {
					for range nDelim {
						out.WriteRune(q)
						l.readRune()
					}
					return nil
				}
				for range run {
					out.WriteRune(q)
					l.readRune()
				}
				continue
			}
			if !raw && l.ch == '\\' {
				out.WriteByte('\\')
				l.readRune()
				if l.eof {
					return ErrUnterminatedString
				}
				out.WriteRune(l.ch)
				l.readRune()
				continue
			}
			if isFString && (l.ch == '{' || l.ch == '}') {
				br := l.ch
				out.WriteRune(br)
				l.readRune()
				if l.ch == br {
					out.WriteRune(br)
					l.readRune()
				} else if br == '{' {
					depth = 1
				}
				continue
			}
			out.WriteRune(l.ch)
			l.readRune()
			continue
		}

		// Inside `{...}` interpolation of a nested f-string.
		switch l.ch {
		case '{':
			depth++
			out.WriteByte('{')
			l.readRune()
		case '}':
			depth--
			out.WriteByte('}')
			l.readRune()
		case '#':
			for !l.eof && l.ch != '\n' {
				out.WriteRune(l.ch)
				l.readRune()
			}
		case '`':
			if err := l.copyNestedBacktickVerbatim(out); err != nil {
				return err
			}
		case '\'':
			return ErrSingleQuotedString
		case '"':
			nestedRaw := IsRawStringPrefix(l.input, l.pos)
			nestedF := IsFStringPrefix(l.input, l.pos)
			if err := l.copyNestedStringVerbatim(out, l.ch, nestedRaw, nestedF, nestDepth+1); err != nil {
				return err
			}
		case '\\':
			escStart := l.pos
			dec, nextIdx, err := DecodeEscape(l.input, l.pos)
			if err != nil {
				return err
			}
			l.copyRawBytesUntil(out, nextIdx)
			switch dec {
			case "{":
				depth++
			case "}":
				depth--
			case "#":
				for !l.eof && l.ch != '\n' {
					out.WriteRune(l.ch)
					l.readRune()
				}
			case "`":
				if err := l.copyOuterEscapedBacktickVerbatim(out); err != nil {
					return err
				}
			case "'":
				return ErrSingleQuotedString
			case `"`:
				nestedF := IsFStringPrefix(l.input, escStart)
				nestedRaw := IsRawStringPrefix(l.input, escStart)
				if err := l.copyOuterEscapedNestedVerbatim(
					out, rune(dec[0]), nestedF, nestedRaw, false, nestDepth+1,
				); err != nil {
					return err
				}
			}
		default:
			out.WriteRune(l.ch)
			l.readRune()
		}
	}
}

func (l *Lexer) scanOuterEscapedNested(
	out *strings.Builder,
	outerQ rune,
	outerDelim int,
	nestedQ rune,
	isFString, isRaw, requireInnerEsc bool,
	nestDepth int,
) error {
	if nestDepth > maxFStringDepth {
		return errors.New("maximum f-string nesting depth exceeded")
	}
	innerEsc := false
	depth := 0
	for !l.eof {
		if !isFString || depth == 0 {
			if l.ch == '\\' {
				dec, err := l.writeDecodedOuterEscape(out)
				if err != nil {
					return err
				}
				if dec == string(nestedQ) && (isRaw || innerEsc == requireInnerEsc) {
					return nil
				}
				if isFString && !innerEsc && (dec == "{" || dec == "}") {
					doubled, berr := l.consumeIfSecondBrace(out, dec[0], true)
					if berr != nil {
						return berr
					}
					if !doubled && dec == "{" {
						depth = 1
					}
					innerEsc = false
					continue
				}
				innerEsc = !isRaw && !innerEsc && dec == `\`
				continue
			}
			if l.ch == outerQ {
				run := l.countQuoteRun(outerQ)
				if run >= outerDelim {
					return ErrUnterminatedString
				}
				if run == 1 && !requireInnerEsc && !innerEsc && nestedQ == outerQ {
					out.WriteRune(outerQ)
					l.readRune()
					return nil
				}
				for range run {
					out.WriteRune(outerQ)
					l.readRune()
				}
				innerEsc = false
				continue
			}
			if !requireInnerEsc && !innerEsc && l.ch == nestedQ {
				out.WriteRune(nestedQ)
				l.readRune()
				return nil
			}
			if isFString && !innerEsc && (l.ch == '{' || l.ch == '}') {
				br := l.ch
				out.WriteRune(br)
				l.readRune()
				doubled, berr := l.consumeIfSecondBrace(out, byte(br), true)
				if berr != nil {
					return berr
				}
				if !doubled && br == '{' {
					depth = 1
				}
				continue
			}
			out.WriteRune(l.ch)
			l.readRune()
			innerEsc = false
			continue
		}

		// Inside `{...}` interpolation of an outer-escaped nested f-string.
		// Remain under the outer escape layer so innerEsc tracks `\\` across braces.
		switch l.ch {
		case '{':
			depth++
			out.WriteByte('{')
			l.readRune()
			innerEsc = false
		case '}':
			depth--
			out.WriteByte('}')
			l.readRune()
			innerEsc = false
		case '#':
			if err := l.copyLineCommentGuarded(out, outerQ, outerDelim); err != nil {
				return err
			}
			innerEsc = false
		case '`':
			out.WriteByte('`')
			l.readRune()
			if err := l.copyOuterEscapedBacktick(out, outerQ, outerDelim); err != nil {
				return err
			}
			innerEsc = false
		case '\'':
			return ErrSingleQuotedString
		case '"':
			if l.ch == outerQ {
				run := l.countQuoteRun(outerQ)
				if run >= outerDelim {
					return ErrUnterminatedString
				}
				if run > 1 || innerEsc {
					for range run {
						out.WriteRune(outerQ)
						l.readRune()
					}
					innerEsc = false
					continue
				}
			}
			if !innerEsc {
				nestedF := IsFStringPrefix(l.input, l.pos)
				nestedRaw := IsRawStringPrefix(l.input, l.pos)
				q := l.ch
				out.WriteRune(q)
				l.readRune()
				if err := l.scanOuterEscapedNested(
					out, outerQ, outerDelim, q, nestedF, nestedRaw, false, nestDepth+1,
				); err != nil {
					return err
				}
				innerEsc = false
				continue
			}
			out.WriteRune(l.ch)
			l.readRune()
			innerEsc = false
		case '\\':
			escStart := l.pos
			dec, err := l.writeDecodedOuterEscape(out)
			if err != nil {
				return err
			}
			if !innerEsc {
				switch dec {
				case "{":
					depth++
					innerEsc = false
					continue
				case "}":
					depth--
					innerEsc = false
					continue
				case "#":
					if err := l.copyLineCommentGuarded(out, outerQ, outerDelim); err != nil {
						return err
					}
					innerEsc = false
					continue
				case "`":
					if err := l.copyOuterEscapedBacktick(out, outerQ, outerDelim); err != nil {
						return err
					}
					innerEsc = false
					continue
				case "'":
					return ErrSingleQuotedString
				case `"`:
					nestedF := IsFStringPrefix(l.input, escStart)
					nestedRaw := IsRawStringPrefix(l.input, escStart)
					if err := l.scanOuterEscapedNested(
						out, outerQ, outerDelim, rune(dec[0]), nestedF, nestedRaw, false, nestDepth+1,
					); err != nil {
						return err
					}
					innerEsc = false
					continue
				}
			} else if dec == `"` {
				if err := l.scanOuterEscapedNested(
					out, outerQ, outerDelim, rune(dec[0]), false, false, true, nestDepth+1,
				); err != nil {
					return err
				}
				innerEsc = false
				continue
			} else if dec == "'" {
				return ErrSingleQuotedString
			}
			innerEsc = !innerEsc && dec == `\`
		default:
			out.WriteRune(l.ch)
			l.readRune()
			innerEsc = false
		}
	}
	return ErrUnterminatedString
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
			clear(dst)
			return nil, err
		}
		if tok.Type == token.TokenEOF {
			break
		}
		dst = append(dst, tok)
	}
	return dst, nil
}
