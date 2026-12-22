package prql

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/prql/syntax"
)

const (
	scannerReadChunk      = 8192
	maxConsecutiveNoProgr = 100
)

// ErrInvalidUTF8 is returned when StatementScanner encounters invalid UTF-8.
var ErrInvalidUTF8 = errors.New("prql: invalid UTF-8 in statement stream")

// StatementScanner streams PRQL statements from an io.Reader, splitting on
// top-level semicolons and newlines outside strings, comments, quoted
// identifiers, and brackets while bounding memory to O(statement).
type StatementScanner struct {
	r            io.Reader
	maxStmtBytes int
	buf          []byte
	pos          int
	eof          bool
	pendingErr   error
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
	if s.pendingErr != nil {
		err := s.pendingErr
		s.pendingErr = nil
		s.eof = true
		return err
	}
	var chunk [scannerReadChunk]byte
	emptyReads := 0
	for {
		n, err := s.r.Read(chunk[:])
		if n > 0 {
			s.buf = append(s.buf, chunk[:n]...)
			if err == io.EOF {
				s.eof = true
			} else if err != nil {
				s.pendingErr = err
			}
			return nil
		}
		if err == io.EOF {
			s.eof = true
			return nil
		}
		if err != nil {
			s.eof = true
			return err
		}
		emptyReads++
		if emptyReads >= maxConsecutiveNoProgr {
			s.eof = true
			return io.ErrNoProgress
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
		return 0, 0, false, ErrInvalidUTF8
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
			s.pos, err = s.skipLineComment(s.pos+size, false)
			if err != nil {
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

func (s *StatementScanner) skipLineComment(pos int, enforceLimit bool) (int, error) {
	for {
		if enforceLimit {
			if err := s.checkLimit(pos); err != nil {
				return 0, err
			}
		} else if pos > scannerReadChunk*2 {
			// Discard consumed bytes from unbounded leading comments so memory stays O(chunk).
			s.pos = pos
			s.compact(false)
			pos = 0
		}
		r, size, ok, err := s.peekRuneAt(pos)
		if err != nil || !ok {
			return pos, err
		}
		if r == '\n' {
			return pos, nil
		}
		pos += size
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
		return syntax.ErrInputTooLarge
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
		case '"':
			next, err := s.scanQuotedString(st.cur, false)
			if err != nil {
				return "", err
			}
			st.cur = next
		case '\'':
			return "", syntax.ErrSingleQuotedString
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
	next, err := s.skipLineComment(st.cur, true)
	if err != nil {
		return err
	}
	st.cur = next
	return nil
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
				return syntax.ErrSStringUnsupported
			}
			if nr == '\'' {
				return syntax.ErrSingleQuotedString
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
				next, err = s.scanFString(st.cur+firstSize, 0)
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

func (s *StatementScanner) scanOpeningQuoteDelim(pos int) (q rune, delim, bodyPos int, err error) {
	q, qSize, ok, err := s.peekRuneAt(pos)
	if err != nil {
		return 0, 0, 0, err
	}
	if !ok {
		return 0, 0, 0, syntax.ErrUnterminatedString
	}
	scan := pos
	for {
		if err := s.checkLimit(scan); err != nil {
			return 0, 0, 0, err
		}
		r, sz, ok, err := s.peekRuneAt(scan)
		if err != nil {
			return 0, 0, 0, err
		}
		if !ok || r != q {
			break
		}
		delim++
		scan += sz
	}
	if delim%2 == 0 {
		return q, 1, pos + qSize, nil
	}
	return q, delim, scan, nil
}

const maxScannerFStringDepth = 16

func (s *StatementScanner) scanFString(pos, nestDepth int) (int, error) {
	if nestDepth > maxScannerFStringDepth {
		return 0, errors.New("maximum f-string nesting depth exceeded")
	}
	q, delim, pos, err := s.scanOpeningQuoteDelim(pos)
	if err != nil {
		return 0, err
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
			return 0, syntax.ErrUnterminatedString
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
				pos = endPos
				continue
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
			pos, err = s.skipLineComment(pos+size, true)
			if err != nil {
				return 0, err
			}
		case '`':
			pos, err = s.scanBacktickIdent(pos)
			if err != nil {
				return 0, err
			}
		case '\'':
			return 0, syntax.ErrSingleQuotedString
		case '"':
			if syntax.IsFStringPrefix(s.buf, pos) {
				pos, err = s.scanFString(pos, nestDepth+1)
			} else {
				raw := syntax.IsRawStringPrefix(s.buf, pos)
				pos, err = s.scanQuotedString(pos, raw)
			}
			if err != nil {
				return 0, err
			}
		case '\\':
			escStart := pos
			dec, nextPos, err := s.decodeEscapeAt(pos)
			if err != nil {
				return 0, err
			}
			pos = nextPos
			switch dec {
			case "{":
				depth++
			case "}":
				depth--
			case "#":
				pos, err = s.skipLineComment(pos, true)
				if err != nil {
					return 0, err
				}
			case "`":
				pos, err = s.scanBacktickIdentBody(pos)
				if err != nil {
					return 0, err
				}
			case "'":
				return 0, syntax.ErrSingleQuotedString
			case `"`:
				isFStr := syntax.IsFStringPrefix(s.buf, escStart)
				isRaw := syntax.IsRawStringPrefix(s.buf, escStart)
				pos, err = s.scanOuterEscapedNested(
					pos, q, delim, rune(dec[0]), isFStr, isRaw, false, nestDepth+1,
				)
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

func (s *StatementScanner) scanOuterEscapedBacktick(pos int, outerQ rune, outerDelim int) (int, error) {
	decodedLen := 0
	for {
		if err := s.checkLimit(pos); err != nil {
			return 0, err
		}
		r, size, ok, err := s.peekRuneAt(pos)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, syntax.ErrUnterminatedQuotedIdent
		}
		if r == '`' {
			if decodedLen == 0 {
				return 0, syntax.ErrEmptyIdent
			}
			if decodedLen > syntax.MaxIdentBytes {
				return 0, syntax.ErrIdentTooLong
			}
			return pos + size, nil
		}
		if r == '\\' {
			dec, nextPos, err := s.decodeEscapeAt(pos)
			if err != nil {
				return 0, err
			}
			decodedLen += len(dec)
			pos = nextPos
			continue
		}
		if r == outerQ {
			run, runPos, rerr := s.countRunAt(pos, outerQ, outerDelim)
			if rerr != nil {
				return 0, rerr
			}
			if run >= outerDelim {
				return 0, syntax.ErrUnterminatedQuotedIdent
			}
			decodedLen += run
			pos = runPos
			continue
		}
		decodedLen += size
		pos += size
	}
}

func (s *StatementScanner) consumeIfSecondBrace(pos int, br rune) (int, bool) {
	nr, nsz, ok, err := s.peekRuneAt(pos)
	if err != nil || !ok {
		return pos, false
	}
	if nr == br {
		return pos + nsz, true
	}
	if nr == '\\' {
		dec, nextPos, derr := s.decodeEscapeAt(pos)
		if derr == nil && dec == string(br) {
			return nextPos, true
		}
	}
	return pos, false
}

func (s *StatementScanner) scanOuterEscapedNested(
	pos int,
	outerQ rune,
	outerDelim int,
	nestedQ rune,
	isFString, isRaw, requireInnerEsc bool,
	nestDepth int,
) (int, error) {
	if nestDepth > maxScannerFStringDepth {
		return 0, errors.New("maximum f-string nesting depth exceeded")
	}
	innerEsc := false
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
			return 0, syntax.ErrUnterminatedString
		}
		if !isFString || depth == 0 {
			if r == outerQ {
				run, runPos, rerr := s.countRunAt(pos, outerQ, outerDelim)
				if rerr != nil {
					return 0, rerr
				}
				if run >= outerDelim {
					return 0, syntax.ErrUnterminatedString
				}
				if run == 1 && !requireInnerEsc && !innerEsc && nestedQ == outerQ {
					return runPos, nil
				}
				pos = runPos
				innerEsc = false
				continue
			}
			if r == '\\' {
				dec, nextPos, err := s.decodeEscapeAt(pos)
				if err != nil {
					return 0, err
				}
				pos = nextPos
				if dec == string(nestedQ) && (isRaw || innerEsc == requireInnerEsc) {
					return pos, nil
				}
				if isFString && !innerEsc && (dec == "{" || dec == "}") {
					var doubled bool
					pos, doubled = s.consumeIfSecondBrace(pos, rune(dec[0]))
					if !doubled && dec == "{" {
						depth = 1
					}
					innerEsc = false
					continue
				}
				innerEsc = !isRaw && !innerEsc && dec == `\`
				continue
			}
			if !requireInnerEsc && !innerEsc && r == nestedQ {
				return pos + size, nil
			}
			if isFString && !innerEsc && (r == '{' || r == '}') {
				var doubled bool
				pos, doubled = s.consumeIfSecondBrace(pos+size, r)
				if !doubled && r == '{' {
					depth = 1
				}
				continue
			}
			pos += size
			innerEsc = false
			continue
		}

		// Inside `{...}` interpolation of an outer-escaped nested f-string.
		// Remain under the outer escape layer so innerEsc tracks `\\` across braces.
		switch r {
		case '{':
			depth++
			pos += size
			innerEsc = false
		case '}':
			depth--
			pos += size
			innerEsc = false
		case '#':
			pos, err = s.skipLineComment(pos+size, true)
			if err != nil {
				return 0, err
			}
			innerEsc = false
		case '`':
			pos, err = s.scanOuterEscapedBacktick(pos+size, outerQ, outerDelim)
			if err != nil {
				return 0, err
			}
			innerEsc = false
		case '\'':
			return 0, syntax.ErrSingleQuotedString
		case '"':
			if r == outerQ {
				run, runPos, rerr := s.countRunAt(pos, outerQ, outerDelim)
				if rerr != nil {
					return 0, rerr
				}
				if run >= outerDelim {
					return 0, syntax.ErrUnterminatedString
				}
				if run > 1 || innerEsc {
					pos = runPos
					innerEsc = false
					continue
				}
			}
			if !innerEsc {
				nestedF := syntax.IsFStringPrefix(s.buf, pos)
				nestedRaw := syntax.IsRawStringPrefix(s.buf, pos)
				pos, err = s.scanOuterEscapedNested(
					pos+size, outerQ, outerDelim, r, nestedF, nestedRaw, false, nestDepth+1,
				)
				if err != nil {
					return 0, err
				}
				innerEsc = false
				continue
			}
			pos += size
			innerEsc = false
		case '\\':
			escStart := pos
			dec, nextPos, err := s.decodeEscapeAt(pos)
			if err != nil {
				return 0, err
			}
			pos = nextPos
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
					pos, err = s.skipLineComment(pos, true)
					if err != nil {
						return 0, err
					}
					innerEsc = false
					continue
				case "`":
					pos, err = s.scanOuterEscapedBacktick(pos, outerQ, outerDelim)
					if err != nil {
						return 0, err
					}
					innerEsc = false
					continue
				case "'":
					return 0, syntax.ErrSingleQuotedString
				case `"`:
					nestedF := syntax.IsFStringPrefix(s.buf, escStart)
					nestedRaw := syntax.IsRawStringPrefix(s.buf, escStart)
					pos, err = s.scanOuterEscapedNested(
						pos, outerQ, outerDelim, rune(dec[0]), nestedF, nestedRaw, false, nestDepth+1,
					)
					if err != nil {
						return 0, err
					}
					innerEsc = false
					continue
				}
			} else if dec == `"` {
				pos, err = s.scanOuterEscapedNested(
					pos, outerQ, outerDelim, rune(dec[0]), false, false, true, nestDepth+1,
				)
				if err != nil {
					return 0, err
				}
				innerEsc = false
				continue
			} else if dec == "'" {
				return 0, syntax.ErrSingleQuotedString
			}
			innerEsc = !innerEsc && dec == `\`
		default:
			pos += size
			innerEsc = false
		}
	}
}

func (s *StatementScanner) decodeEscapeAt(pos int) (string, int, error) {
	er, esz, ok, err := s.peekRuneAt(pos + 1)
	if err != nil {
		return "", 0, err
	}
	if !ok {
		return "", 0, syntax.ErrUnterminatedString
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
				return "", 0, syntax.ErrInvalidEscape
			}
			end += dsz
		}
	case 'u':
		br, bsz, bok, berr := s.peekRuneAt(end)
		if berr != nil {
			return "", 0, berr
		}
		if !bok || br != '{' {
			return "", 0, syntax.ErrInvalidEscape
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
				return "", 0, syntax.ErrInvalidEscape
			}
			end += csz
			if cr == '}' {
				break
			}
		}
	}
	dec, nextOff, decErr := syntax.DecodeEscape(string(s.buf[pos:end]), 0)
	if decErr != nil {
		return "", 0, decErr
	}
	return dec, pos + nextOff, nil
}

func (s *StatementScanner) scanQuotedString(pos int, raw bool) (int, error) {
	q, delim, pos, err := s.scanOpeningQuoteDelim(pos)
	if err != nil {
		return 0, err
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
			return 0, syntax.ErrUnterminatedString
		}
		if raw && (r == '\n' || r == '\r') {
			return 0, syntax.ErrUnterminatedString
		}
		if r == q {
			run, runPos, err := s.countRunAt(pos, q, delim)
			if err != nil {
				return 0, err
			}
			if run == delim {
				return runPos, nil
			}
			pos = runPos
			continue
		}
		if r == '\\' && !raw {
			pos += size
			_, esz, ok, err := s.peekRuneAt(pos)
			if err != nil {
				return 0, err
			}
			if !ok {
				return 0, syntax.ErrUnterminatedString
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
		return 0, syntax.ErrUnterminatedString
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
			return 0, syntax.ErrUnterminatedString
		}
		if r == q {
			if hexLen%2 != 0 {
				return 0, syntax.ErrInvalidBlob
			}
			return pos + size, nil
		}
		if !isScannerHexDigit(r) {
			return 0, syntax.ErrInvalidBlob
		}
		hexLen++
		pos += size
	}
}

func (s *StatementScanner) scanBacktickIdent(pos int) (int, error) {
	return s.scanBacktickIdentBody(pos + 1) // skip opening '`'
}

func (s *StatementScanner) scanBacktickIdentBody(pos int) (int, error) {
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
			return 0, syntax.ErrUnterminatedQuotedIdent
		}
		if r == '`' {
			if pos == start {
				return 0, syntax.ErrEmptyIdent
			}
			if pos-start > syntax.MaxIdentBytes {
				return 0, syntax.ErrIdentTooLong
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
	return syntax.IsStatementStartWord(word)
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
