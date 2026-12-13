package prql

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/format"
	"ghala.dev/internal/prql/lexer"
	"ghala.dev/internal/prql/parser"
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
	if _, err := parser.ParseExpr(out); err != nil {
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
	expr, err := parser.ParseExpr(parseSrc)
	if err != nil {
		return nil, err
	}
	toks, err := lexer.TokenizeAll(parseSrc)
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
	if isFieldRoot && isBuiltinPrefixName(r.newName) {
		return "`" + r.newName + "`"
	}
	return format.FormatIdent(r.newName)
}

func isBuiltinPrefixName(name string) bool {
	switch strings.ToLower(name) {
	case "date", "math", "prql", "std":
		return true
	default:
		return false
	}
}

func isNullaryBuiltinPath(fa *ast.FieldAccessExpr) bool {
	var parts []string
	var cur ast.Expr = fa
	for cur != nil {
		switch x := cur.(type) {
		case *ast.FieldAccessExpr:
			if x.Quoted {
				return false
			}
			parts = append(parts, x.Field)
			cur = x.Parent
		case *ast.IdentExpr:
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

func isRowQualifier(e ast.Expr) bool {
	id, ok := e.(*ast.IdentExpr)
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

func (r *exprRenamer) walk(node ast.Expr, isFieldRoot bool, shadowed map[string]bool) error {
	if node == nil {
		return nil
	}
	switch e := node.(type) {
	case *ast.IdentExpr:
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

	case *ast.FieldAccessExpr:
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

	case *ast.UnaryExpr:
		return r.walk(e.Expr, false, shadowed)

	case *ast.BinaryExpr:
		if err := r.walk(e.Left, false, shadowed); err != nil {
			return err
		}
		return r.walk(e.Right, false, shadowed)

	case *ast.CallExpr:
		isDateDiff := strings.EqualFold(e.Func, "date.diff") || strings.EqualFold(e.Func, "std.date.diff")
		for i, a := range e.Args {
			if isDateDiff && i == 0 && a.Name == "" {
				continue
			}
			if err := r.walk(a.Value, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *ast.ArrayExpr:
		for _, item := range e.Items {
			if err := r.walk(item, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *ast.TupleExpr:
		for _, f := range e.Fields {
			if err := r.walk(f.Value, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *ast.RangeExpr:
		if err := r.walk(e.Start, false, shadowed); err != nil {
			return err
		}
		return r.walk(e.End, false, shadowed)

	case *ast.CaseExpr:
		for _, br := range e.Branches {
			if err := r.walk(br.Condition, false, shadowed); err != nil {
				return err
			}
			if err := r.walk(br.Value, false, shadowed); err != nil {
				return err
			}
		}
		return nil

	case *ast.FuncExpr:
		childShadow := make(map[string]bool, len(shadowed)+len(e.Params))
		maps.Copy(childShadow, shadowed)
		for _, p := range e.Params {
			childShadow[strings.ToLower(p.Name)] = true
		}
		return r.walk(e.Body, false, childShadow)

	case *ast.FStringExpr:
		return r.rewriteFString(e, shadowed)

	default:
		return nil
	}
}

func (r *exprRenamer) rewriteFString(fs *ast.FStringExpr, shadowed map[string]bool) error {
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
	newInterp := format.FormatIdent(r.newName)
	if isPlainFStringRenameIdent(r.newName) {
		newInterp = r.newName
	}
	rewrittenBody, changed, err := r.rewriteFStringBody(raw[bodyStart:bodyEnd], outerQuote, newInterp, shadowed)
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
	newInterp string,
	shadowed map[string]bool,
) (string, bool, error) {
	var b strings.Builder
	b.Grow(len(raw))
	changed := false
	for i := 0; i < len(raw); {
		if raw[i] == '\\' {
			_, nextI, err := lexer.DecodeEscape(raw, i)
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
			closeIdx := findRawInterpolationClose(raw, i+1, outerQuote)
			if closeIdx >= 0 {
				inner := raw[i+1 : closeIdx]
				trimmed := strings.TrimSpace(inner)
				if isPlainFStringColumnIdent(trimmed) {
					if !shadowed[strings.ToLower(trimmed)] && strings.EqualFold(trimmed, r.oldName) {
						b.WriteByte('{')
						b.WriteString(newInterp)
						b.WriteByte('}')
						changed = true
						i = closeIdx + 1
						continue
					}
				} else if trimmed != "" && !shadowed[strings.ToLower(r.oldName)] {
					decodedInner, origOffsets := decodeFStringOuterInterpWithMap(inner, outerQuote)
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
							b.WriteByte('}')
							changed = true
							i = closeIdx + 1
							continue
						}
					}
				}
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

func isRawInterpPrefix(s string, quoteIdx int) bool {
	if quoteIdx == 0 || s[quoteIdx-1] != 'r' {
		return false
	}
	if quoteIdx == 1 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:quoteIdx-1])
	return prev != '_' && !unicode.IsLetter(prev) && !unicode.IsDigit(prev)
}

func skipNestedRawQuote(s string, start int, q byte, raw bool) (int, bool) {
	delim := 0
	for start+delim < len(s) && s[start+delim] == q {
		delim++
	}
	if delim%2 == 0 {
		delim = 1
	}
	i := start + delim
	for i < len(s) {
		c := s[i]
		if raw && (c == '\n' || c == '\r') {
			return 0, false
		}
		if c == q {
			run := 0
			for i+run < len(s) && s[i+run] == q && run < delim {
				run++
			}
			if run == delim {
				return i + delim, true
			}
		}
		if !raw && c == '\\' {
			i++
			if i >= len(s) {
				return 0, false
			}
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
			continue
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return 0, false
}

func skipOuterEscapedQuoteString(s string, start int, outerQ, nestedQ byte) (int, bool) {
	i := start
	innerEsc := false
	for i < len(s) {
		if s[i] == '\\' {
			dec, nextI, err := lexer.DecodeEscape(s, i)
			if err != nil {
				return 0, false
			}
			i = nextI
			if !innerEsc && len(dec) == 1 && dec[0] == nestedQ {
				return i, true
			}
			innerEsc = !innerEsc && dec == `\`
			continue
		}
		if s[i] == outerQ {
			return 0, false
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
		innerEsc = false
	}
	return 0, false
}

func findRawInterpolationClose(raw string, start int, outerQuote byte) int {
	depth := 1
	for i := start; i < len(raw); {
		switch raw[i] {
		case '{':
			depth++
			i++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
			i++
		case '#':
			nl := strings.IndexByte(raw[i:], '\n')
			if nl < 0 {
				return -1
			}
			i += nl + 1
		case '`':
			end := strings.IndexByte(raw[i+1:], '`')
			if end < 0 {
				return -1
			}
			i += end + 2
		case '\'', '"':
			next, ok := skipNestedRawQuote(raw, i, raw[i], isRawInterpPrefix(raw, i))
			if !ok {
				return -1
			}
			i = next
		case '\\':
			dec, nextI, err := lexer.DecodeEscape(raw, i)
			if err != nil {
				return -1
			}
			i = nextI
			if dec == `"` || dec == `'` {
				next, ok := skipOuterEscapedQuoteString(raw, i, outerQuote, dec[0])
				if !ok {
					return -1
				}
				i = next
			}
		default:
			_, w := utf8.DecodeRuneInString(raw[i:])
			i += w
		}
	}
	return -1
}

// decodeFStringOuterInterpWithMap decodes outer f-string escapes in inner while
// preserving raw/unescaped nested strings and comments verbatim, and returns a
// byte-offset table mapping each byte index in decoded (plus len(decoded)) back
// to its corresponding source byte offset in inner.
func decodeFStringOuterInterpWithMap(inner string, outerQuote byte) (string, []int) {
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
			next, ok := skipNestedRawQuote(inner, i, c, isRawInterpPrefix(inner, i))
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
			dec, nextI, err := lexer.DecodeEscape(inner, i)
			if err != nil {
				appendSpan(i, i+1)
				i++
				continue
			}
			appendDecoded(dec, i)
			i = nextI
			if dec == `"` || dec == `'` {
				innerEsc := false
				for i < len(inner) {
					if inner[i] == '\\' {
						subDec, subNext, subErr := lexer.DecodeEscape(inner, i)
						if subErr != nil {
							appendSpan(i, i+1)
							i++
							innerEsc = false
							continue
						}
						appendDecoded(subDec, i)
						i = subNext
						if !innerEsc && subDec == dec {
							break
						}
						innerEsc = !innerEsc && subDec == `\`
						continue
					}
					if inner[i] == outerQuote {
						break
					}
					_, w := utf8.DecodeRuneInString(inner[i:])
					appendSpan(i, i+w)
					i += w
					innerEsc = false
				}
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

func isPlainFStringIdentRaw(s string) bool {
	if s == "" {
		return false
	}
	for i, rn := range s {
		if i == 0 {
			if rn != '_' && !unicode.IsLetter(rn) {
				return false
			}
			continue
		}
		if rn != '_' && !unicode.IsLetter(rn) && !unicode.IsDigit(rn) {
			return false
		}
	}
	return true
}

func isFStringValueKeyword(s string) bool {
	switch strings.ToLower(s) {
	case "true", "false", "null", "this", "that":
		return true
	default:
		return false
	}
}

func isPlainFStringColumnIdent(s string) bool {
	return isPlainFStringIdentRaw(s) && !isFStringValueKeyword(s)
}

func isPlainFStringRenameIdent(s string) bool {
	return isPlainFStringIdentRaw(s) && !isFStringValueKeyword(s)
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
	depth := 0
	for pos < len(text) {
		if depth == 0 {
			if text[pos] == '\\' {
				_, nextPos, err := lexer.DecodeEscape(text, pos)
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
			}
			if text[pos] == '{' || text[pos] == '}' {
				ch := text[pos]
				pos++
				if pos < len(text) && text[pos] == ch {
					pos++
				} else if ch == '{' {
					depth = 1
				}
				continue
			}
			_, w := utf8.DecodeRuneInString(text[pos:])
			pos += w
			continue
		}

		switch text[pos] {
		case '{':
			depth++
			pos++
		case '}':
			depth--
			pos++
		case '#':
			nl := strings.IndexByte(text[pos:], '\n')
			if nl < 0 {
				return 0, 0, 0, false
			}
			pos += nl + 1
		case '`':
			endBT := strings.IndexByte(text[pos+1:], '`')
			if endBT < 0 {
				return 0, 0, 0, false
			}
			pos += endBT + 2
		case '\'', '"':
			next, sok := skipNestedRawQuote(text, pos, text[pos], isRawInterpPrefix(text, pos))
			if !sok {
				return 0, 0, 0, false
			}
			pos = next
		case '\\':
			dec, nextPos, err := lexer.DecodeEscape(text, pos)
			if err != nil {
				return 0, 0, 0, false
			}
			pos = nextPos
			if dec == `"` || dec == `'` {
				next, sok := skipOuterEscapedQuoteString(text, pos, quote, dec[0])
				if !sok {
					return 0, 0, 0, false
				}
				pos = next
			}
		default:
			_, w := utf8.DecodeRuneInString(text[pos:])
			pos += w
		}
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
