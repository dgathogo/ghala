package prql

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

type textEdit struct {
	start int
	end   int
	repl  string
}

type exprRenamer struct {
	text     string
	toks     []token.Token
	tokIndex map[int]int
	oldName  string
	newName  string
	edits    []textEdit
}

// RenameColumnInExpr rewrites top-level column references to oldName in a PRQL
// expression's source text to newName using AST-guided rewriting. Composite
// root paths (`oldName.field`), qualified `this.oldName`/`that.oldName`/
// `excluded.oldName`, and f-string interpolations are updated while composite
// subfields (`other.oldName`), enum members (`e.oldName`), tuple keys, named
// argument labels, nullary stdlib constants (`math.pi`), and string literals
// are preserved untouched.
func RenameColumnInExpr(text, oldName, newName string) (string, error) {
	if oldName == "" || newName == "" {
		return "", errors.New("prql: old and new column names must not be empty")
	}
	if strings.ContainsRune(newName, '`') {
		return "", fmt.Errorf("prql: new column name %q contains unsupported backtick", newName)
	}
	edits, err := computeRenameEdits(text, oldName, newName, false)
	if err != nil {
		return "", err
	}
	out := applyEdits(text, edits)
	if _, err := syntax.ParseExpr(out); err != nil {
		return "", fmt.Errorf("prql: renamed expression is invalid: %w", err)
	}
	return out, nil
}

func computeRenameEdits(text, oldName, newName string, wrapped bool) ([]textEdit, error) {
	parseSrc := text
	offset := 0
	if wrapped {
		parseSrc = "(" + text + ")"
		offset = 1
	}
	expr, err := syntax.ParseExpr(parseSrc)
	if err != nil {
		return nil, err
	}
	toks, err := syntax.TokenizeAll(parseSrc)
	if err != nil {
		return nil, err
	}
	tokIndex := make(map[int]int, len(toks))
	for i, tok := range toks {
		tokIndex[int(tok.Pos.Offset)] = i
	}
	r := &exprRenamer{
		text:     parseSrc,
		toks:     toks,
		tokIndex: tokIndex,
		oldName:  oldName,
		newName:  newName,
	}
	if err := r.walk(expr, false, nil); err != nil {
		return nil, err
	}
	if offset == 0 {
		return r.edits, nil
	}
	shifted := make([]textEdit, 0, len(r.edits))
	for _, ed := range r.edits {
		if ed.start >= offset && ed.end <= offset+len(text) {
			shifted = append(shifted, textEdit{
				start: ed.start - offset,
				end:   ed.end - offset,
				repl:  ed.repl,
			})
		}
	}
	return shifted, nil
}

func (r *exprRenamer) replacement(isFieldRoot bool) string {
	if isFieldRoot && ir.IsBuiltinPrefix(r.newName) {
		return "`" + r.newName + "`"
	}
	return ir.FormatIdent(r.newName)
}

func isNullaryBuiltinPath(fa *syntax.FieldAccessExpr) bool {
	var parts []string
	var cur syntax.Expr = fa
	for cur != nil {
		switch x := cur.(type) {
		case *syntax.FieldAccessExpr:
			if x.Quoted {
				return false
			}
			parts = append(parts, x.Field)
			cur = x.Parent
		case *syntax.IdentExpr:
			if x.Quoted {
				return false
			}
			parts = append(parts, x.Name)
			cur = nil
		default:
			return false
		}
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	switch strings.ToLower(strings.Join(parts, ".")) {
	case "date.now", "std.date.now", "math.pi", "std.math.pi", "prql.version", "std.prql.version":
		return true
	default:
		return false
	}
}

func isRowQualifier(e syntax.Expr) bool {
	id, ok := e.(*syntax.IdentExpr)
	if !ok || id.Quoted {
		return false
	}
	switch strings.ToLower(id.Name) {
	case "this", "that", "excluded":
		return true
	default:
		return false
	}
}

func (r *exprRenamer) recordTokenEdit(tokIdx int, repl string) error {
	tok := r.toks[tokIdx]
	off := int(tok.Pos.Offset)
	var span int
	switch tok.Type {
	case token.TokenIdentifier, token.TokenKeyword:
		span = rawIdentSpan(r.text, off)
	case token.TokenQuotedIdent:
		span = len(tok.Literal) + 2
	default:
		return fmt.Errorf("prql: unexpected token %s at offset %d", tok.Type, tok.Pos.Offset)
	}
	if off < 0 || span <= 0 || off+span > len(r.text) {
		return fmt.Errorf("prql: cannot rewrite column reference at offset %d", off)
	}
	r.edits = append(r.edits, textEdit{start: off, end: off + span, repl: repl})
	return nil
}

func rawIdentSpan(text string, off int) int {
	if off < 0 || off >= len(text) {
		return 0
	}
	pos := off
	for pos < len(text) {
		rn, w := utf8.DecodeRuneInString(text[pos:])
		if w == 0 || (rn != '_' && !unicode.IsLetter(rn) && !unicode.IsDigit(rn)) {
			break
		}
		pos += w
	}
	return pos - off
}

func (r *exprRenamer) walk(node syntax.Expr, isFieldRoot bool, shadowed map[string]bool) error {
	if node == nil {
		return nil
	}
	switch e := node.(type) {
	case *syntax.IdentExpr:
		if !e.Quoted && (strings.EqualFold(e.Name, "this") || strings.EqualFold(e.Name, "that")) {
			return nil
		}
		if shadowed[strings.ToLower(e.Name)] {
			return nil
		}
		if !strings.EqualFold(e.Name, r.oldName) {
			return nil
		}
		idx, ok := r.tokIndex[int(e.Position.Offset)]
		if !ok {
			return fmt.Errorf("prql: missing token at offset %d", e.Position.Offset)
		}
		return r.recordTokenEdit(idx, r.replacement(isFieldRoot))

	case *syntax.FieldAccessExpr:
		if isNullaryBuiltinPath(e) {
			return nil
		}
		if isRowQualifier(e.Parent) {
			if !strings.EqualFold(e.Field, r.oldName) {
				return nil
			}
			dotIdx, ok := r.tokIndex[int(e.Position.Offset)]
			if !ok || dotIdx+1 >= len(r.toks) {
				return fmt.Errorf("prql: missing field token after '.' at offset %d", e.Position.Offset)
			}
			return r.recordTokenEdit(dotIdx+1, r.replacement(isFieldRoot))
		}
		return r.walk(e.Parent, true, shadowed)

	case *syntax.UnaryExpr:
		return r.walk(e.Expr, false, shadowed)

	case *syntax.BinaryExpr:
		if err := r.walk(e.Left, false, shadowed); err != nil {
			return err
		}
		return r.walk(e.Right, false, shadowed)

	case *syntax.CallExpr:
		for _, a := range e.Args {
			if err := r.walk(a.Value, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *syntax.ArrayExpr:
		for _, item := range e.Items {
			if err := r.walk(item, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *syntax.TupleExpr:
		for _, f := range e.Fields {
			if err := r.walk(f.Value, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *syntax.RangeExpr:
		if err := r.walk(e.Start, false, shadowed); err != nil {
			return err
		}
		return r.walk(e.End, false, shadowed)

	case *syntax.CaseExpr:
		for _, br := range e.Branches {
			if err := r.walk(br.Condition, false, shadowed); err != nil {
				return err
			}
			if err := r.walk(br.Value, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *syntax.FuncExpr:
		childShadow := make(map[string]bool, len(shadowed)+len(e.Params))
		maps.Copy(childShadow, shadowed)
		for _, p := range e.Params {
			childShadow[strings.ToLower(p.Name)] = true
		}
		return r.walk(e.Body, false, childShadow)

	case *syntax.FStringExpr:
		return r.rewriteFString(e, shadowed)

	default:
		return nil
	}
}

func (r *exprRenamer) rewriteFString(fs *syntax.FStringExpr, shadowed map[string]bool) error {
	if len(fs.Parts) == 0 {
		return nil
	}
	start := int(fs.Position.Offset)
	end, outerQuote, delim, ok := findFStringLiteralEnd(r.text, start)
	if !ok {
		return fmt.Errorf("prql: cannot locate f-string end at offset %d", fs.Position.Offset)
	}
	raw := r.text[start:end]
	bodyStart := 1 + delim
	bodyEnd := len(raw) - delim
	if bodyStart > bodyEnd {
		return fmt.Errorf("prql: malformed f-string at offset %d", fs.Position.Offset)
	}
	newInterp := ir.FormatIdent(r.newName)
	if syntax.IsPlainInterpIdent(r.newName) {
		newInterp = r.newName
	}
	rewrittenBody, changed, err := r.rewriteFStringBody(raw[bodyStart:bodyEnd], outerQuote, delim, newInterp, shadowed)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	repl := raw[:bodyStart] + rewrittenBody + raw[bodyEnd:]
	r.edits = append(r.edits, textEdit{start: start, end: end, repl: repl})
	return nil
}

func (r *exprRenamer) rewriteFStringBody(
	raw string,
	outerQuote byte,
	outerDelim int,
	newInterp string,
	shadowed map[string]bool,
) (string, bool, error) {
	var b strings.Builder
	b.Grow(len(raw))
	changed := false
	for i := 0; i < len(raw); {
		if raw[i] == '\\' {
			_, nextI, err := syntax.DecodeEscape(raw, i)
			if err == nil {
				b.WriteString(raw[i:nextI])
				i = nextI
				continue
			}
			b.WriteByte(raw[i])
			i++
			continue
		}
		if raw[i] == '{' {
			if i+1 < len(raw) && raw[i+1] == '{' {
				b.WriteString("{{")
				i += 2
				continue
			}
			innerEnd, closeEnd, ok := findRawInterpolationClose(raw, i+1, outerQuote, outerDelim)
			if ok {
				inner := raw[i+1 : innerEnd]
				closeTok := raw[innerEnd:closeEnd]
				trimmed := strings.TrimSpace(inner)
				if syntax.IsPlainInterpIdent(trimmed) {
					if !shadowed[strings.ToLower(trimmed)] && strings.EqualFold(trimmed, r.oldName) {
						b.WriteByte('{')
						b.WriteString(newInterp)
						b.WriteString(closeTok)
						changed = true
						i = closeEnd
						continue
					}
				} else if trimmed != "" && !shadowed[strings.ToLower(r.oldName)] {
					decodedInner, origOffsets := decodeFStringOuterInterpWithMap(inner, outerQuote, outerDelim)
					wrapped := strings.ContainsAny(decodedInner, "\n\r")
					decEdits, err := computeRenameEdits(decodedInner, r.oldName, r.newName, wrapped)
					if err != nil {
						return "", false, err
					}
					if len(decEdits) > 0 {
						innerEdits := make([]textEdit, 0, len(decEdits))
						for _, ed := range decEdits {
							if ed.start < 0 || ed.end >= len(origOffsets) || ed.end < ed.start {
								continue
							}
							innerEdits = append(innerEdits, textEdit{
								start: origOffsets[ed.start],
								end:   origOffsets[ed.end],
								repl:  ed.repl,
							})
						}
						if len(innerEdits) > 0 {
							outExpr := applyEdits(inner, innerEdits)
							if strings.HasPrefix(outExpr, "{") {
								outExpr = " " + outExpr
							}
							if strings.HasSuffix(outExpr, "}") {
								outExpr += " "
							}
							b.WriteByte('{')
							b.WriteString(outExpr)
							b.WriteString(closeTok)
							changed = true
							i = closeEnd
							continue
						}
					}
				}
				// Unchanged interpolation: emit verbatim and advance past '}'
				// so nested strings/comments are never rescanned as outer text.
				b.WriteString(raw[i:closeEnd])
				i = closeEnd
				continue
			}
		} else if raw[i] == '}' && i+1 < len(raw) && raw[i+1] == '}' {
			b.WriteString("}}")
			i += 2
			continue
		}
		b.WriteByte(raw[i])
		i++
	}
	return b.String(), changed, nil
}

func skipOuterEscapedBacktick(s string, start int, outerQ byte, outerDelim int) (int, bool) {
	i := start
	for i < len(s) {
		if s[i] == '`' {
			return i + 1, true
		}
		if s[i] == '\\' {
			_, nextI, err := syntax.DecodeEscape(s, i)
			if err != nil {
				return 0, false
			}
			i = nextI
			continue
		}
		if s[i] == outerQ {
			run := 0
			p := i
			for p < len(s) && s[p] == outerQ && run < outerDelim {
				run++
				p++
			}
			if run >= outerDelim {
				return 0, false
			}
			i = p
			continue
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return 0, false
}

func consumeIfSecondBraceRename(s string, pos int, br byte) (int, bool) {
	if pos >= len(s) {
		return pos, false
	}
	if s[pos] == br {
		return pos + 1, true
	}
	if s[pos] == '\\' {
		dec, nextI, err := syntax.DecodeEscape(s, pos)
		if err == nil && len(dec) == 1 && dec[0] == br {
			return nextI, true
		}
	}
	return pos, false
}

func skipOuterEscapedQuoteString(
	s string,
	start int,
	outerQ byte,
	outerDelim int,
	nestedQ byte,
	isFString, isRaw, requireInnerEsc bool,
	nestDepth int,
) (int, bool) {
	if nestDepth > maxScannerFStringDepth {
		return 0, false
	}
	i := start
	innerEsc := false
	depth := 0
	for i < len(s) {
		if !isFString || depth == 0 {
			if s[i] == '\\' {
				dec, nextI, err := syntax.DecodeEscape(s, i)
				if err != nil {
					return 0, false
				}
				i = nextI
				if len(dec) == 1 && dec[0] == nestedQ && (isRaw || innerEsc == requireInnerEsc) {
					return i, true
				}
				if isFString && !innerEsc && (dec == "{" || dec == "}") {
					var doubled bool
					i, doubled = consumeIfSecondBraceRename(s, i, dec[0])
					if !doubled && dec == "{" {
						depth = 1
					}
					innerEsc = false
					continue
				}
				innerEsc = !isRaw && !innerEsc && dec == `\`
				continue
			}
			if s[i] == outerQ {
				run := 0
				p := i
				for p < len(s) && s[p] == outerQ && run < outerDelim {
					run++
					p++
				}
				if run >= outerDelim {
					return 0, false
				}
				if run == 1 && !requireInnerEsc && !innerEsc && nestedQ == outerQ {
					return p, true
				}
				i = p
				innerEsc = false
				continue
			}
			if !requireInnerEsc && !innerEsc && s[i] == nestedQ {
				return i + 1, true
			}
			if isFString && !innerEsc && (s[i] == '{' || s[i] == '}') {
				br := s[i]
				var doubled bool
				i, doubled = consumeIfSecondBraceRename(s, i+1, br)
				if !doubled && br == '{' {
					depth = 1
				}
				continue
			}
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
			innerEsc = false
			continue
		}

		// Inside `{...}` interpolation of an outer-escaped nested f-string.
		// Remain under the outer escape layer so innerEsc tracks `\\` across braces.
		switch s[i] {
		case '{':
			depth++
			i++
			innerEsc = false
		case '}':
			depth--
			i++
			innerEsc = false
		case '#':
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				return 0, false
			}
			i += nl + 1
			innerEsc = false
		case '`':
			next, ok := skipOuterEscapedBacktick(s, i+1, outerQ, outerDelim)
			if !ok {
				return 0, false
			}
			i = next
			innerEsc = false
		case '\'', '"':
			if s[i] == outerQ {
				run := 0
				p := i
				for p < len(s) && s[p] == outerQ && run < outerDelim {
					run++
					p++
				}
				if run >= outerDelim {
					return 0, false
				}
				if run > 1 || innerEsc {
					i = p
					innerEsc = false
					continue
				}
			}
			if !innerEsc {
				nestedF := syntax.IsFStringPrefix(s, i)
				nestedRaw := syntax.IsRawStringPrefix(s, i)
				next, ok := skipOuterEscapedQuoteString(
					s, i+1, outerQ, outerDelim, s[i], nestedF, nestedRaw, false, nestDepth+1,
				)
				if !ok {
					return 0, false
				}
				i = next
				innerEsc = false
				continue
			}
			i++
			innerEsc = false
		case '\\':
			escStart := i
			dec, nextI, err := syntax.DecodeEscape(s, i)
			if err != nil {
				return 0, false
			}
			i = nextI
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
					nl := strings.IndexByte(s[i:], '\n')
					if nl < 0 {
						return 0, false
					}
					i += nl + 1
					innerEsc = false
					continue
				case "`":
					next, ok := skipOuterEscapedBacktick(s, i, outerQ, outerDelim)
					if !ok {
						return 0, false
					}
					i = next
					innerEsc = false
					continue
				case `"`, `'`:
					nestedF := syntax.IsFStringPrefix(s, escStart)
					nestedRaw := syntax.IsRawStringPrefix(s, escStart)
					next, ok := skipOuterEscapedQuoteString(
						s, i, outerQ, outerDelim, dec[0], nestedF, nestedRaw, false, nestDepth+1,
					)
					if !ok {
						return 0, false
					}
					i = next
					innerEsc = false
					continue
				}
			} else if dec == `"` || dec == "'" {
				next, ok := skipOuterEscapedQuoteString(
					s, i, outerQ, outerDelim, dec[0], false, false, true, nestDepth+1,
				)
				if !ok {
					return 0, false
				}
				i = next
				innerEsc = false
				continue
			}
			innerEsc = !innerEsc && dec == `\`
		default:
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
			innerEsc = false
		}
	}
	return 0, false
}

func findRawInterpolationClose(raw string, start int, outerQuote byte, outerDelim int) (int, int, bool) {
	depth := 1
	for i := start; i < len(raw); {
		switch raw[i] {
		case '{':
			depth++
			i++
		case '}':
			depth--
			if depth == 0 {
				return i, i + 1, true
			}
			i++
		case '#':
			nl := strings.IndexByte(raw[i:], '\n')
			if nl < 0 {
				return 0, 0, false
			}
			i += nl + 1
		case '`':
			end := strings.IndexByte(raw[i+1:], '`')
			if end < 0 {
				return 0, 0, false
			}
			i += end + 2
		case '\'', '"':
			next, ok := syntax.SkipQuotedString(raw, i, raw[i], syntax.IsRawStringPrefix(raw, i))
			if !ok {
				return 0, 0, false
			}
			i = next
		case '\\':
			escStart := i
			dec, nextI, err := syntax.DecodeEscape(raw, i)
			if err != nil {
				return 0, 0, false
			}
			i = nextI
			switch dec {
			case "{":
				depth++
			case "}":
				depth--
				if depth == 0 {
					return escStart, nextI, true
				}
			case "#":
				nl := strings.IndexByte(raw[i:], '\n')
				if nl < 0 {
					return 0, 0, false
				}
				i += nl + 1
			case "`":
				end := strings.IndexByte(raw[i:], '`')
				if end < 0 {
					return 0, 0, false
				}
				i += end + 1
			case `"`, `'`:
				nestedF := syntax.IsFStringPrefix(raw, escStart)
				nestedRaw := syntax.IsRawStringPrefix(raw, escStart)
				next, ok := skipOuterEscapedQuoteString(
					raw, i, outerQuote, outerDelim, dec[0], nestedF, nestedRaw, false, 1,
				)
				if !ok {
					return 0, 0, false
				}
				i = next
			}
		default:
			_, w := utf8.DecodeRuneInString(raw[i:])
			i += w
		}
	}
	return 0, 0, false
}

// decodeFStringOuterInterpWithMap decodes outer f-string escapes in inner while
// preserving raw/unescaped nested strings and comments verbatim, and returns a
// byte-offset table mapping each byte index in decoded (plus len(decoded)) back
// to its corresponding source byte offset in inner.
func decodeFStringOuterInterpWithMap(inner string, outerQuote byte, outerDelim int) (string, []int) {
	var b strings.Builder
	b.Grow(len(inner))
	origOffsets := make([]int, 0, len(inner)+1)
	appendSpan := func(srcStart, srcEnd int) {
		for k := srcStart; k < srcEnd; k++ {
			b.WriteByte(inner[k])
			origOffsets = append(origOffsets, k)
		}
	}
	appendDecoded := func(dec string, srcIdx int) {
		for range len(dec) {
			origOffsets = append(origOffsets, srcIdx)
		}
		b.WriteString(dec)
	}
	for i := 0; i < len(inner); {
		c := inner[i]
		if c == '`' {
			end := strings.IndexByte(inner[i+1:], '`')
			if end < 0 {
				appendSpan(i, len(inner))
				break
			}
			appendSpan(i, i+end+2)
			i += end + 2
			continue
		}
		if c == '\'' || c == '"' {
			next, ok := syntax.SkipQuotedString(inner, i, c, syntax.IsRawStringPrefix(inner, i))
			if !ok {
				appendSpan(i, len(inner))
				break
			}
			appendSpan(i, next)
			i = next
			continue
		}
		if c == '#' {
			nl := strings.IndexByte(inner[i:], '\n')
			if nl < 0 {
				appendSpan(i, len(inner))
				break
			}
			appendSpan(i, i+nl+1)
			i += nl + 1
			continue
		}
		if c == '\\' {
			escStart := i
			dec, nextI, err := syntax.DecodeEscape(inner, i)
			if err != nil {
				appendSpan(i, i+1)
				i++
				continue
			}
			appendDecoded(dec, i)
			i = nextI
			switch dec {
			case "#":
				nl := strings.IndexByte(inner[i:], '\n')
				if nl < 0 {
					appendSpan(i, len(inner))
					i = len(inner)
				} else {
					appendSpan(i, i+nl+1)
					i += nl + 1
				}
			case "`":
				end := strings.IndexByte(inner[i:], '`')
				if end < 0 {
					appendSpan(i, len(inner))
					i = len(inner)
				} else {
					appendSpan(i, i+end+1)
					i += end + 1
				}
			case `"`, `'`:
				nestedF := syntax.IsFStringPrefix(inner, escStart)
				nestedRaw := syntax.IsRawStringPrefix(inner, escStart)
				var decodeBacktick func(pos int) int
				decodeBacktick = func(pos int) int {
					for pos < len(inner) {
						if inner[pos] == '`' {
							appendSpan(pos, pos+1)
							return pos + 1
						}
						if inner[pos] == outerQuote {
							run := 0
							p := pos
							for p < len(inner) && inner[p] == outerQuote && run < outerDelim {
								run++
								p++
							}
							if run >= outerDelim {
								return pos
							}
							appendSpan(pos, p)
							pos = p
							continue
						}
						if inner[pos] == '\\' {
							bDec, bNext, bErr := syntax.DecodeEscape(inner, pos)
							if bErr != nil {
								appendSpan(pos, pos+1)
								pos++
								continue
							}
							appendDecoded(bDec, pos)
							pos = bNext
							continue
						}
						_, w := utf8.DecodeRuneInString(inner[pos:])
						appendSpan(pos, pos+w)
						pos += w
					}
					return pos
				}
				var decodeNested func(pos int, nestedQ string, isF, isRaw, reqInnerEsc bool, nd int) int
				decodeNested = func(pos int, nestedQ string, isF, isRaw, reqInnerEsc bool, nd int) int {
					if nd > maxScannerFStringDepth {
						appendSpan(pos, len(inner))
						return len(inner)
					}
					innerEsc := false
					depth := 0
					for pos < len(inner) {
						if !isF || depth == 0 {
							if inner[pos] == '\\' {
								subDec, subNext, subErr := syntax.DecodeEscape(inner, pos)
								if subErr != nil {
									appendSpan(pos, pos+1)
									pos++
									innerEsc = false
									continue
								}
								appendDecoded(subDec, pos)
								pos = subNext
								if subDec == nestedQ && (isRaw || innerEsc == reqInnerEsc) {
									return pos
								}
								if isF && !innerEsc && (subDec == "{" || subDec == "}") {
									if pos < len(inner) {
										if inner[pos] == subDec[0] {
											appendSpan(pos, pos+1)
											pos++
											innerEsc = false
											continue
										}
										if inner[pos] == '\\' {
											bDec, bNext, bErr := syntax.DecodeEscape(inner, pos)
											if bErr == nil && bDec == subDec {
												appendDecoded(bDec, pos)
												pos = bNext
												innerEsc = false
												continue
											}
										}
									}
									if subDec == "{" {
										depth = 1
									}
									innerEsc = false
									continue
								}
								innerEsc = !isRaw && !innerEsc && subDec == `\`
								continue
							}
							if inner[pos] == outerQuote {
								run := 0
								p := pos
								for p < len(inner) && inner[p] == outerQuote && run < outerDelim {
									run++
									p++
								}
								if run >= outerDelim {
									return pos
								}
								if run == 1 && !reqInnerEsc && !innerEsc &&
									len(nestedQ) == 1 && nestedQ[0] == outerQuote {
									appendSpan(pos, p)
									return p
								}
								appendSpan(pos, p)
								pos = p
								innerEsc = false
								continue
							}
							if !reqInnerEsc && !innerEsc && len(nestedQ) == 1 && inner[pos] == nestedQ[0] {
								appendSpan(pos, pos+1)
								return pos + 1
							}
							if isF && !innerEsc && (inner[pos] == '{' || inner[pos] == '}') {
								br := inner[pos]
								appendSpan(pos, pos+1)
								pos++
								if pos < len(inner) {
									if inner[pos] == br {
										appendSpan(pos, pos+1)
										pos++
										continue
									}
									if inner[pos] == '\\' {
										bDec, bNext, bErr := syntax.DecodeEscape(inner, pos)
										if bErr == nil && len(bDec) == 1 && bDec[0] == br {
											appendDecoded(bDec, pos)
											pos = bNext
											continue
										}
									}
								}
								if br == '{' {
									depth = 1
								}
								continue
							}
							_, w := utf8.DecodeRuneInString(inner[pos:])
							appendSpan(pos, pos+w)
							pos += w
							innerEsc = false
							continue
						}
						switch inner[pos] {
						case '{':
							depth++
							appendSpan(pos, pos+1)
							pos++
							innerEsc = false
						case '}':
							depth--
							appendSpan(pos, pos+1)
							pos++
							innerEsc = false
						case '#':
							nl := strings.IndexByte(inner[pos:], '\n')
							if nl < 0 {
								appendSpan(pos, len(inner))
								return len(inner)
							}
							appendSpan(pos, pos+nl+1)
							pos += nl + 1
							innerEsc = false
						case '`':
							appendSpan(pos, pos+1)
							pos = decodeBacktick(pos + 1)
							innerEsc = false
						case '\'', '"':
							if inner[pos] == outerQuote {
								run := 0
								p := pos
								for p < len(inner) && inner[p] == outerQuote && run < outerDelim {
									run++
									p++
								}
								if run >= outerDelim {
									return pos
								}
								if run > 1 || innerEsc {
									appendSpan(pos, p)
									pos = p
									innerEsc = false
									continue
								}
							}
							if !innerEsc {
								nf := syntax.IsFStringPrefix(inner, pos)
								nr := syntax.IsRawStringPrefix(inner, pos)
								qStr := inner[pos : pos+1]
								appendSpan(pos, pos+1)
								pos = decodeNested(pos+1, qStr, nf, nr, false, nd+1)
								innerEsc = false
								continue
							}
							appendSpan(pos, pos+1)
							pos++
							innerEsc = false
						case '\\':
							subStart := pos
							subDec, subNext, subErr := syntax.DecodeEscape(inner, pos)
							if subErr != nil {
								appendSpan(pos, pos+1)
								pos++
								innerEsc = false
								continue
							}
							appendDecoded(subDec, pos)
							pos = subNext
							if !innerEsc {
								switch subDec {
								case "{":
									depth++
									innerEsc = false
									continue
								case "}":
									depth--
									innerEsc = false
									continue
								case "#":
									nl := strings.IndexByte(inner[pos:], '\n')
									if nl < 0 {
										appendSpan(pos, len(inner))
										return len(inner)
									}
									appendSpan(pos, pos+nl+1)
									pos += nl + 1
									innerEsc = false
									continue
								case "`":
									pos = decodeBacktick(pos)
									innerEsc = false
									continue
								case `"`, `'`:
									nf := syntax.IsFStringPrefix(inner, subStart)
									nr := syntax.IsRawStringPrefix(inner, subStart)
									pos = decodeNested(pos, subDec, nf, nr, false, nd+1)
									innerEsc = false
									continue
								}
							} else if subDec == `"` || subDec == "'" {
								pos = decodeNested(pos, subDec, false, false, true, nd+1)
								innerEsc = false
								continue
							}
							innerEsc = !innerEsc && subDec == `\`
						default:
							_, w := utf8.DecodeRuneInString(inner[pos:])
							appendSpan(pos, pos+w)
							pos += w
							innerEsc = false
						}
					}
					return pos
				}
				i = decodeNested(i, dec, nestedF, nestedRaw, false, 1)
			}
			continue
		}
		_, w := utf8.DecodeRuneInString(inner[i:])
		appendSpan(i, i+w)
		i += w
	}
	origOffsets = append(origOffsets, len(inner))
	return b.String(), origOffsets
}

func findFStringLiteralEnd(text string, start int) (end int, quote byte, delim int, ok bool) {
	if start < 0 || start+2 > len(text) || text[start] != 'f' {
		return 0, 0, 0, false
	}
	quote = text[start+1]
	if quote != '\'' && quote != '"' {
		return 0, 0, 0, false
	}
	pos := start + 1
	for pos < len(text) && text[pos] == quote {
		delim++
		pos++
	}
	if delim%2 == 0 {
		delim = 1
		pos = start + 2
	}
	for pos < len(text) {
		if text[pos] == '\\' {
			_, nextPos, err := syntax.DecodeEscape(text, pos)
			if err != nil {
				return 0, 0, 0, false
			}
			pos = nextPos
			continue
		}
		if text[pos] == quote {
			run := 0
			p := pos
			for p < len(text) && text[p] == quote && run < delim {
				run++
				p++
			}
			if run == delim {
				return p, quote, delim, true
			}
			pos = p
			continue
		}
		if text[pos] == '{' || text[pos] == '}' {
			ch := text[pos]
			pos++
			if pos < len(text) && text[pos] == ch {
				pos++
			} else if ch == '{' {
				_, closeEnd, found := findRawInterpolationClose(text, pos, quote, delim)
				if !found {
					return 0, 0, 0, false
				}
				pos = closeEnd
			}
			continue
		}
		_, w := utf8.DecodeRuneInString(text[pos:])
		pos += w
	}
	return 0, 0, 0, false
}

func applyEdits(text string, edits []textEdit) string {
	if len(edits) == 0 {
		return text
	}
	sort.Slice(edits, func(i, j int) bool {
		return edits[i].start < edits[j].start
	})
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, ed := range edits {
		if ed.start < last || ed.end > len(text) {
			continue
		}
		b.WriteString(text[last:ed.start])
		b.WriteString(ed.repl)
		last = ed.end
	}
	b.WriteString(text[last:])
	return b.String()
}
