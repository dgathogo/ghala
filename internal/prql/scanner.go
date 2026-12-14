package prql

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/prql/lexer"
)

const scannerReadChunk = 8192

var errInvalidUTF8 = errors.New("prql: invalid UTF-8 in statement stream")

// StatementScanner streams PRQL statements from an io.Reader, splitting on
// top-level semicolons and newlines outside strings, comments, quoted
// identifiers, and brackets while bounding memory to O(statement).
type StatementScanner struct {
	r            io.Reader
	maxStmtBytes int
	buf          []byte
	pos          int
	eof          bool
	err          error
	text         string
}

// NewStatementScanner returns a lexer-aware streaming scanner bounded to
// maxStmtBytes per statement (values <= 0 default to MaxQueryBytes).
func NewStatementScanner(r io.Reader, maxStmtBytes int) *StatementScanner {
	if maxStmtBytes <= 0 {
		maxStmtBytes = MaxQueryBytes
	}
	return &StatementScanner{
		r:            r,
		maxStmtBytes: maxStmtBytes,
	}
}

// Text returns the most recently scanned statement.
func (s *StatementScanner) Text() string { return s.text }

// Err returns the first error encountered while scanning, if any.
func (s *StatementScanner) Err() error { return s.err }

// Scan advances to the next statement, returning false at EOF or on error.
func (s *StatementScanner) Scan() bool {
	if s.err != nil {
		return false
	}
	if s.r == nil {
		s.err = errors.New("prql: nil reader")
		return false
	}
	s.text = ""
	s.compact(true)

	if err := s.skipLeadingTrivia(); err != nil {
		s.err = err
		return false
	}
	if s.pos >= len(s.buf) && s.eof {
		return false
	}

	s.compact(false)
	stmt, err := s.scanOneStatement()
	if err != nil {
		s.err = err
		return false
	}
	s.text = stmt
	return true
}

func (s *StatementScanner) compact(shrink bool) {
	rem := len(s.buf) - s.pos
	if shrink && cap(s.buf) > scannerReadChunk*4 && rem <= scannerReadChunk*2 {
		if rem == 0 {
			s.buf = nil
			s.pos = 0
			return
		}
		small := make([]byte, rem, max(rem, scannerReadChunk))
		copy(small, s.buf[s.pos:])
		s.buf = small
		s.pos = 0
		return
	}
	if s.pos > 0 {
		copy(s.buf[:rem], s.buf[s.pos:])
		s.buf = s.buf[:rem]
		s.pos = 0
	}
}

func (s *StatementScanner) fill() error {
	if s.eof {
		return nil
	}
	var chunk [scannerReadChunk]byte
	for {
		n, err := s.r.Read(chunk[:])
		if n > 0 {
			s.buf = append(s.buf, chunk[:n]...)
			if err == io.EOF {
				s.eof = true
			}
			return nil
		}
		if err == io.EOF {
			s.eof = true
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (s *StatementScanner) ensureOffset(off int) (bool, error) {
	for off >= len(s.buf) {
		if s.eof {
			return false, nil
		}
		if err := s.fill(); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *StatementScanner) peekRuneAt(off int) (rune, int, bool, error) {
	ok, err := s.ensureOffset(off)
	if err != nil || !ok {
		return 0, 0, ok, err
	}
	for !utf8.FullRune(s.buf[off:]) && !s.eof {
		if err := s.fill(); err != nil {
			return 0, 0, false, err
		}
	}
	r, size := utf8.DecodeRune(s.buf[off:])
	if r == utf8.RuneError && size == 1 {
		return 0, 0, false, errInvalidUTF8
	}
	return r, size, true, nil
}

func (s *StatementScanner) skipLeadingTrivia() error {
	for {
		r, size, ok, err := s.peekRuneAt(s.pos)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		switch r {
		case ' ', '\t', '\r', '\n', ';':
			s.pos += size
		case '#':
			s.pos += size
			if err := s.skipCommentBytes(); err != nil {
				return err
			}
		default:
			return nil
		}
		if s.pos > scannerReadChunk*2 {
			s.compact(false)
		}
	}
}

func (s *StatementScanner) skipCommentBytes() error {
	for {
		r, size, ok, err := s.peekRuneAt(s.pos)
		if err != nil || !ok {
			return err
		}
		if r == '\n' {
			return nil
		}
		s.pos += size
	}
}

type stmtScanState struct {
	start         int
	cur           int
	brackets      []byte
	wordCount     int
	firstWord     string
	secondWord    string
	isPipeline    bool
	dmlTerminated bool
}

func (s *StatementScanner) checkLimit(cur int) error {
	if cur-s.pos > s.maxStmtBytes {
		return lexer.ErrInputTooLarge
	}
	return nil
}

func (s *StatementScanner) scanOneStatement() (string, error) {
	st := stmtScanState{start: s.pos, cur: s.pos}
	for {
		if err := s.checkLimit(st.cur); err != nil {
			return "", err
		}
		r, size, ok, err := s.peekRuneAt(st.cur)
		if err != nil {
			return "", err
		}
		if !ok {
			if len(st.brackets) > 0 {
				return "", fmt.Errorf("prql: unclosed '%c' in statement", st.brackets[len(st.brackets)-1])
			}
			s.pos = st.cur
			return strings.TrimRight(string(s.buf[st.start:st.cur]), " \t\r"), nil
		}

		switch r {
		case '#':
			st.cur += size
			if err := s.scanComment(&st); err != nil {
				return "", err
			}
		case '\'', '"':
			next, err := s.scanQuotedString(st.cur, false)
			if err != nil {
				return "", err
			}
			st.cur = next
		case '`':
			next, err := s.scanBacktickIdent(st.cur)
			if err != nil {
				return "", err
			}
			st.cur = next
		case '(', '[', '{':
			st.brackets = append(st.brackets, byte(r))
			st.cur += size
		case ')', ']', '}':
			if err := popBracket(&st, byte(r)); err != nil {
				return "", err
			}
			st.cur += size
		case ';':
			if len(st.brackets) == 0 {
				out := strings.TrimRight(string(s.buf[st.start:st.cur]), " \t\r")
				s.pos = st.cur + size
				return out, nil
			}
			st.cur += size
		case '\n':
			if len(st.brackets) > 0 {
				st.cur += size
				continue
			}
			cont, nextCur, err := s.checkNewlineContinuation(&st, st.cur+size)
			if err != nil {
				return "", err
			}
			if !cont {
				out := strings.TrimRight(string(s.buf[st.start:st.cur]), " \t\r")
				s.pos = st.cur + size
				return out, nil
			}
			st.cur = nextCur
		default:
			if isScannerIdentStart(r) {
				if err := s.scanIdentOrPrefix(&st, r, size); err != nil {
					return "", err
				}
				continue
			}
			st.cur += size
		}
	}
}

func (s *StatementScanner) scanComment(st *stmtScanState) error {
	for {
		if err := s.checkLimit(st.cur); err != nil {
			return err
		}
		r, size, ok, err := s.peekRuneAt(st.cur)
		if err != nil || !ok {
			return err
		}
		if r == '\n' {
			return nil
		}
		st.cur += size
	}
}

func (s *StatementScanner) scanIdentOrPrefix(st *stmtScanState, firstRune rune, firstSize int) error {
	// Check r"...", f"...", x"...", s"..." prefixed string/blob literals.
	if firstRune == 'r' || firstRune == 'f' || firstRune == 'x' || firstRune == 's' {
		nr, _, ok, err := s.peekRuneAt(st.cur + firstSize)
		if err != nil {
			return err
		}
		if ok && (nr == '\'' || nr == '"') {
			if firstRune == 's' {
				return lexer.ErrUnsupportedSyntax
			}
			if firstRune == 'x' {
				next, err := s.scanHexBlob(st.cur + firstSize)
				if err != nil {
					return err
				}
				st.cur = next
				return nil
			}
			var (
				next int
				err  error
			)
			if firstRune == 'f' {
				next, err = s.scanFString(st.cur + firstSize)
			} else {
				next, err = s.scanQuotedString(st.cur+firstSize, firstRune == 'r')
			}
			if err != nil {
				return err
			}
			st.cur = next
			return nil
		}
	}

	wordStart := st.cur
	st.cur += firstSize
	for {
		if err := s.checkLimit(st.cur); err != nil {
			return err
		}
		r, size, ok, err := s.peekRuneAt(st.cur)
		if err != nil {
			return err
		}
		if !ok || !isScannerIdentPart(r) {
			break
		}
		st.cur += size
	}

	if len(st.brackets) == 0 {
		word := strings.ToLower(string(s.buf[wordStart:st.cur]))
		st.wordCount++
		switch st.wordCount {
		case 1:
			st.firstWord = word
			if word == "from" || word == "case" || word == "func" {
				st.isPipeline = true
			}
		case 2:
			st.secondWord = word
			if st.firstWord == "explain" && word == "from" {
				st.isPipeline = true
			}
		case 3:
			if st.firstWord == "explain" && st.secondWord == "analyze" && word == "from" {
				st.isPipeline = true
			}
		}
		if st.isPipeline && (word == "update" || word == "delete" || word == "insert") {
			st.dmlTerminated = true
		}
	}
	return nil
}

func (s *StatementScanner) scanFString(pos int) (int, error) {
	q, qSize, ok, err := s.peekRuneAt(pos)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, lexer.ErrUnterminatedString
	}
	delim := 0
	scan := pos
	for {
		if err := s.checkLimit(scan); err != nil {
			return 0, err
		}
		r, sz, ok, err := s.peekRuneAt(scan)
		if err != nil {
			return 0, err
		}
		if !ok || r != q {
			break
		}
		delim++
		scan += sz
	}
	if delim%2 == 0 {
		delim = 1
		pos += qSize
	} else {
		pos = scan
	}

	depth := 0
	for {
		if err := s.checkLimit(pos); err != nil {
			return 0, err
		}
		r, size, ok, err := s.peekRuneAt(pos)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, lexer.ErrUnterminatedString
		}
		if depth == 0 {
			if r == q {
				run, endPos, err := s.countRunAt(pos, q, delim)
				if err != nil {
					return 0, err
				}
				if run == delim {
					return endPos, nil
				}
			}
			if r == '\\' {
				_, nextPos, err := s.decodeEscapeAt(pos)
				if err != nil {
					return 0, err
				}
				pos = nextPos
				continue
			}
			if r == '{' || r == '}' {
				pos += size
				nr, nsz, ok, err := s.peekRuneAt(pos)
				if err != nil {
					return 0, err
				}
				if ok && nr == r {
					pos += nsz
				} else if r == '{' {
					depth = 1
				}
				continue
			}
			pos += size
			continue
		}

		switch r {
		case '{':
			depth++
			pos += size
		case '}':
			depth--
			pos += size
		case '#':
			pos += size
			for {
				if err := s.checkLimit(pos); err != nil {
					return 0, err
				}
				cr, csz, ok, err := s.peekRuneAt(pos)
				if err != nil {
					return 0, err
				}
				if !ok || cr == '\n' {
					break
				}
				pos += csz
			}
		case '`':
			pos, err = s.scanBacktickIdent(pos)
			if err != nil {
				return 0, err
			}
		case '\'', '"':
			raw := isScannerRawPrefix(s.buf, pos)
			pos, err = s.scanQuotedString(pos, raw)
			if err != nil {
				return 0, err
			}
		case '\\':
			dec, nextPos, err := s.decodeEscapeAt(pos)
			if err != nil {
				return 0, err
			}
			pos = nextPos
			if dec == `"` || dec == `'` {
				pos, err = s.scanOuterEscapedNested(pos, q, rune(dec[0]))
				if err != nil {
					return 0, err
				}
			}
		default:
			pos += size
		}
	}
}

func (s *StatementScanner) countRunAt(pos int, q rune, limit int) (int, int, error) {
	run := 0
	for run < limit {
		r, sz, ok, err := s.peekRuneAt(pos)
		if err != nil {
			return 0, 0, err
		}
		if !ok || r != q {
			break
		}
		run++
		pos += sz
	}
	return run, pos, nil
}

func isScannerRawPrefix(buf []byte, quotePos int) bool {
	if quotePos == 0 || buf[quotePos-1] != 'r' {
		return false
	}
	if quotePos == 1 {
		return true
	}
	prev, _ := utf8.DecodeLastRune(buf[:quotePos-1])
	return !isScannerIdentPart(prev)
}

func (s *StatementScanner) scanOuterEscapedNested(pos int, outerQ, nestedQ rune) (int, error) {
	innerEsc := false
	for {
		if err := s.checkLimit(pos); err != nil {
			return 0, err
		}
		r, size, ok, err := s.peekRuneAt(pos)
		if err != nil {
			return 0, err
		}
		if !ok || r == outerQ {
			return 0, lexer.ErrUnterminatedString
		}
		if r == '\\' {
			dec, nextPos, err := s.decodeEscapeAt(pos)
			if err != nil {
				return 0, err
			}
			pos = nextPos
			if !innerEsc && dec == string(nestedQ) {
				return pos, nil
			}
			innerEsc = !innerEsc && dec == `\`
			continue
		}
		pos += size
		innerEsc = false
	}
}

func (s *StatementScanner) decodeEscapeAt(pos int) (string, int, error) {
	er, esz, ok, err := s.peekRuneAt(pos + 1)
	if err != nil {
		return "", 0, err
	}
	if !ok {
		return "", 0, lexer.ErrUnterminatedString
	}
	end := pos + 1 + esz
	switch er {
	case 'x':
		for range 2 {
			_, dsz, dok, derr := s.peekRuneAt(end)
			if derr != nil {
				return "", 0, derr
			}
			if !dok {
				return "", 0, lexer.ErrInvalidEscape
			}
			end += dsz
		}
	case 'u':
		br, bsz, bok, berr := s.peekRuneAt(end)
		if berr != nil {
			return "", 0, berr
		}
		if !bok || br != '{' {
			return "", 0, lexer.ErrInvalidEscape
		}
		end += bsz
		for {
			if err := s.checkLimit(end); err != nil {
				return "", 0, err
			}
			cr, csz, cok, cerr := s.peekRuneAt(end)
			if cerr != nil {
				return "", 0, cerr
			}
			if !cok {
				return "", 0, lexer.ErrInvalidEscape
			}
			end += csz
			if cr == '}' {
				break
			}
		}
	}
	dec, nextOff, decErr := lexer.DecodeEscape(string(s.buf[pos:end]), 0)
	if decErr != nil {
		return "", 0, decErr
	}
	return dec, pos + nextOff, nil
}

func (s *StatementScanner) scanQuotedString(pos int, raw bool) (int, error) {
	q, qSize, ok, err := s.peekRuneAt(pos)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, lexer.ErrUnterminatedString
	}
	delim := 0
	scan := pos
	for {
		if err := s.checkLimit(scan); err != nil {
			return 0, err
		}
		r, sz, ok, err := s.peekRuneAt(scan)
		if err != nil {
			return 0, err
		}
		if !ok || r != q {
			break
		}
		delim++
		scan += sz
	}
	if delim%2 == 0 {
		delim = 1
		pos += qSize
	} else {
		pos = scan
	}

	for {
		if err := s.checkLimit(pos); err != nil {
			return 0, err
		}
		r, size, ok, err := s.peekRuneAt(pos)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, lexer.ErrUnterminatedString
		}
		if raw && (r == '\n' || r == '\r') {
			return 0, lexer.ErrUnterminatedString
		}
		if r == q {
			run := 0
			runPos := pos
			for run < delim {
				rr, rsz, ok, err := s.peekRuneAt(runPos)
				if err != nil {
					return 0, err
				}
				if !ok || rr != q {
					break
				}
				run++
				runPos += rsz
			}
			if run == delim {
				return runPos, nil
			}
		}
		if r == '\\' && !raw {
			pos += size
			_, esz, ok, err := s.peekRuneAt(pos)
			if err != nil {
				return 0, err
			}
			if !ok {
				return 0, lexer.ErrUnterminatedString
			}
			pos += esz
			continue
		}
		pos += size
	}
}

func (s *StatementScanner) scanHexBlob(pos int) (int, error) {
	q, qSize, ok, err := s.peekRuneAt(pos)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, lexer.ErrUnterminatedString
	}
	pos += qSize
	hexLen := 0
	for {
		if err := s.checkLimit(pos); err != nil {
			return 0, err
		}
		r, size, ok, err := s.peekRuneAt(pos)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, lexer.ErrUnterminatedString
		}
		if r == q {
			if hexLen%2 != 0 {
				return 0, lexer.ErrInvalidBlob
			}
			return pos + size, nil
		}
		if !isScannerHexDigit(r) {
			return 0, lexer.ErrInvalidBlob
		}
		hexLen++
		pos += size
	}
}

func (s *StatementScanner) scanBacktickIdent(pos int) (int, error) {
	pos++ // skip opening '`'
	start := pos
	for {
		if err := s.checkLimit(pos); err != nil {
			return 0, err
		}
		r, size, ok, err := s.peekRuneAt(pos)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, lexer.ErrUnterminatedQuotedIdent
		}
		if r == '`' {
			if pos == start {
				return 0, lexer.ErrEmptyIdent
			}
			return pos + size, nil
		}
		pos += size
	}
}

func (s *StatementScanner) checkNewlineContinuation(st *stmtScanState, afterNL int) (bool, int, error) {
	look := afterNL
	for {
		if err := s.checkLimit(look); err != nil {
			return false, 0, err
		}
		r, size, ok, err := s.peekRuneAt(look)
		if err != nil {
			return false, 0, err
		}
		if !ok {
			return false, 0, nil
		}
		switch r {
		case ' ', '\t', '\r', '\n':
			look += size
		case '#':
			look += size
			for {
				if err := s.checkLimit(look); err != nil {
					return false, 0, err
				}
				cr, csz, cok, cerr := s.peekRuneAt(look)
				if cerr != nil {
					return false, 0, cerr
				}
				if !cok {
					return false, 0, nil
				}
				if cr == '\n' {
					look += csz
					break
				}
				look += csz
			}
		case '\\':
			return true, look + size, nil
		case '|':
			nr, _, nok, nerr := s.peekRuneAt(look + size)
			if nerr != nil {
				return false, 0, nerr
			}
			if nok && nr == '|' {
				return false, 0, nil
			}
			return true, look, nil
		default:
			if !st.isPipeline || st.dmlTerminated || !isScannerIdentStart(r) {
				return false, 0, nil
			}
			wordEnd := look + size
			for {
				if err := s.checkLimit(wordEnd); err != nil {
					return false, 0, err
				}
				wr, wsz, wok, werr := s.peekRuneAt(wordEnd)
				if werr != nil {
					return false, 0, werr
				}
				if !wok || !isScannerIdentPart(wr) {
					break
				}
				wordEnd += wsz
			}
			word := strings.ToLower(string(s.buf[look:wordEnd]))
			if isStatementStartWord(word) {
				return false, 0, nil
			}
			return true, look, nil
		}
	}
}

func popBracket(st *stmtScanState, closeCh byte) error {
	if len(st.brackets) == 0 {
		return fmt.Errorf("prql: unexpected closing '%c'", closeCh)
	}
	want := byte('(')
	switch closeCh {
	case ']':
		want = '['
	case '}':
		want = '{'
	}
	top := st.brackets[len(st.brackets)-1]
	if top != want {
		return fmt.Errorf("prql: mismatched '%c' closing '%c'", closeCh, top)
	}
	st.brackets = st.brackets[:len(st.brackets)-1]
	return nil
}

func isStatementStartWord(word string) bool {
	switch word {
	case "let", "create", "alter", "drop", "explain", "insert",
		"checkpoint", "backup", "vacuum",
		"begin", "commit", "rollback", "savepoint", "release",
		"from", "prql", "module", "import", "internal", "flush", "into":
		return true
	default:
		return false
	}
}

func isScannerIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isScannerIdentPart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isScannerHexDigit(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}
