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
	expr, err := parser.ParseExpr(text)
	if err != nil {
		return "", err
	}
	toks, err := lexer.TokenizeAll(text)
	if err != nil {
		return "", err
	}
	tokIndex := make(map[int]int, len(toks))
	for i, tok := range toks {
		tokIndex[int(tok.Pos.Offset)] = i
	}
	r := &exprRenamer{
		text:     text,
		toks:     toks,
		tokIndex: tokIndex,
		oldName:  oldName,
		newName:  newName,
	}
	if err := r.walk(expr, false, nil); err != nil {
		return "", err
	}
	out := applyEdits(text, r.edits)
	if _, err := parser.ParseExpr(out); err != nil {
		return "", fmt.Errorf("prql: renamed expression is invalid: %w", err)
	}
	return out, nil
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
	end, ok := findFStringLiteralEnd(r.text, start)
	if !ok {
		return fmt.Errorf("prql: cannot locate f-string end at offset %d", fs.Position.Offset)
	}
	raw := r.text[start:end]
	newInterp := format.FormatIdent(r.newName)
	if isPlainFStringRenameIdent(r.newName) {
		newInterp = r.newName
	}
	repl, changed, err := r.rewriteFStringBody(raw, newInterp, shadowed)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	r.edits = append(r.edits, textEdit{start: start, end: end, repl: repl})
	return nil
}

func (r *exprRenamer) rewriteFStringBody(raw, newInterp string, shadowed map[string]bool) (string, bool, error) {
	var b strings.Builder
	b.Grow(len(raw))
	changed := false
	for i := 0; i < len(raw); {
		if raw[i] == '{' {
			if i+1 < len(raw) && raw[i+1] == '{' {
				b.WriteString("{{")
				i += 2
				continue
			}
			closeIdx := findRawInterpolationClose(raw, i+1)
			if closeIdx >= 0 {
				inner := raw[i+1 : closeIdx]
				trimmed := strings.TrimSpace(inner)
				if isPlainFStringIdentRaw(trimmed) {
					if !shadowed[strings.ToLower(trimmed)] && strings.EqualFold(trimmed, r.oldName) {
						b.WriteByte('{')
						b.WriteString(newInterp)
						b.WriteByte('}')
						changed = true
						i = closeIdx + 1
						continue
					}
				} else if trimmed != "" && !shadowed[strings.ToLower(r.oldName)] {
					rewritten, err := RenameColumnInExpr(inner, r.oldName, r.newName)
					if err != nil {
						return "", false, err
					}
					if rewritten != inner {
						b.WriteByte('{')
						b.WriteString(rewritten)
						b.WriteByte('}')
						changed = true
						i = closeIdx + 1
						continue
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

func findRawInterpolationClose(raw string, start int) int {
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
		case '`':
			i++
			for i < len(raw) && raw[i] != '`' {
				i++
			}
			if i >= len(raw) {
				return -1
			}
			i++
		case '\'', '"':
			q := raw[i]
			i++
			for i < len(raw) && raw[i] != q {
				if raw[i] == '\\' {
					i++
					if i >= len(raw) {
						return -1
					}
				}
				i++
			}
			if i >= len(raw) {
				return -1
			}
			i++
		default:
			i++
		}
	}
	return -1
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

func isPlainFStringRenameIdent(s string) bool {
	return isPlainFStringIdentRaw(s) && !strings.EqualFold(s, "this") && !strings.EqualFold(s, "that")
}

func findFStringLiteralEnd(text string, start int) (int, bool) {
	if start < 0 || start+2 > len(text) || text[start] != 'f' {
		return 0, false
	}
	quote := text[start+1]
	if quote != '\'' && quote != '"' {
		return 0, false
	}
	pos := start + 1
	delim := 0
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
			pos++
			if pos >= len(text) {
				return 0, false
			}
			_, w := utf8.DecodeRuneInString(text[pos:])
			pos += w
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
				return p, true
			}
		}
		_, w := utf8.DecodeRuneInString(text[pos:])
		pos += w
	}
	return 0, false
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
