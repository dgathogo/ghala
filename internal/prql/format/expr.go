package format

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
)

const (
	precLowest int = iota
	precArrow
	precPipe
	precFuncApply
	precOr
	precAnd
	precCoalesce
	precCompare
	precAdditive
	precMultiplicative
	precPow
	precRange
	precUnary
	precMember
)

// FormatExpr formats a resolved IR expression into deterministic PRQL source text.
//
//nolint:revive // matches prql facade and canonical API naming
func FormatExpr(expr ir.Expr) (string, error) {
	if expr == nil {
		return "", errors.New("format: nil expression")
	}
	var b strings.Builder
	if err := formatExpr(&b, expr, precLowest, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

func formatExpr(b *strings.Builder, expr ir.Expr, minPrec, depth int) error {
	if depth > maxFormatDepth {
		return errors.New("format: maximum expression depth exceeded")
	}
	if expr == nil {
		return errors.New("format: nil expression")
	}
	switch ex := expr.(type) {
	case *ir.Literal:
		return formatLiteral(b, ex, minPrec)
	case *ir.BlobLit:
		return formatBlob(b, ex)
	case *ir.ColumnRef:
		return formatColumnRef(b, ex.Segments, ex.Name, ex.RootQuoted)
	case *ir.ExcludedRef:
		b.WriteString("excluded.")
		return formatColumnRef(b, ex.Segments, ex.Name, ex.RootQuoted)
	case *ir.EnumRef:
		if ex.TypeName == "" || ex.Member == "" {
			return errors.New("format: incomplete EnumRef")
		}
		tName, err := formatIdentChecked(ex.TypeName)
		if err != nil {
			return err
		}
		mName, err := formatIdentChecked(ex.Member)
		if err != nil {
			return err
		}
		b.WriteString(tName)
		b.WriteByte('.')
		b.WriteString(mName)
		return nil
	case *ir.Param:
		if ex.Index > 0 {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(ex.Index))
			return nil
		}
		if ex.Name != "" {
			b.WriteByte('$')
			b.WriteString(ex.Name)
			return nil
		}
		return errors.New("format: invalid Param")
	case *ir.RowRef:
		if ex.Which == "" {
			return errors.New("format: empty RowRef qualifier")
		}
		b.WriteString(ex.Which)
		return nil
	case *ir.Unary:
		return formatUnary(b, ex, minPrec, depth)
	case *ir.Binary:
		return formatBinary(b, ex, minPrec, depth)
	case *ir.IsNull:
		return formatIsNull(b, ex, minPrec, depth)
	case *ir.Call:
		return formatCall(b, ex, minPrec, depth)
	case *ir.Array:
		return formatArray(b, ex, depth)
	case *ir.Tuple:
		return formatTuple(b, ex, depth)
	case *ir.Range:
		return formatRange(b, ex, minPrec, depth)
	case *ir.FString:
		return formatFString(b, ex, depth)
	case *ir.Case:
		return formatCase(b, ex, depth)
	default:
		return fmt.Errorf("format: unsupported expression type %T", expr)
	}
}

func formatColumnRef(b *strings.Builder, segs []string, fallback string, rootQuoted bool) error {
	if len(segs) == 0 {
		if fallback == "" {
			return errors.New("format: empty column reference")
		}
		segs = []string{fallback}
	}
	if len(segs) >= 2 && (segs[0] == "this" || segs[0] == "that") && !rootQuoted {
		rest, err := formatSegmentsChecked(segs[1:], false)
		if err != nil {
			return err
		}
		b.WriteString(segs[0])
		b.WriteByte('.')
		b.WriteString(rest)
		return nil
	}
	if len(segs) >= 2 && isBuiltinPrefix(segs[0]) {
		rootQuoted = true
	}
	formatted, err := formatSegmentsChecked(segs, rootQuoted)
	if err != nil {
		return err
	}
	b.WriteString(formatted)
	return nil
}

func formatLiteral(b *strings.Builder, lit *ir.Literal, minPrec int) error {
	if lit.Type == ir.TypeNull || lit.Value == nil {
		b.WriteString("null")
		return nil
	}
	switch lit.Type {
	case ir.TypeBool:
		v, ok := lit.Value.(bool)
		if !ok {
			return fmt.Errorf("format: bool literal has %T", lit.Value)
		}
		b.WriteString(strconv.FormatBool(v))
		return nil
	case ir.TypeInt:
		var v int64
		switch n := lit.Value.(type) {
		case int64:
			v = n
		case int:
			v = int64(n)
		default:
			return fmt.Errorf("format: int literal has %T", lit.Value)
		}
		s := strconv.FormatInt(v, 10)
		return writeSignedNumber(b, s, v < 0, minPrec)
	case ir.TypeFloat:
		f, ok := lit.Value.(float64)
		if !ok {
			return fmt.Errorf("format: float literal has %T", lit.Value)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("format: non-finite float literal %v", f)
		}
		s := strconv.FormatFloat(f, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return writeSignedNumber(b, s, strings.HasPrefix(s, "-"), minPrec)
	case ir.TypeDate, ir.TypeTime, ir.TypeTimestamp:
		s, ok := lit.Value.(string)
		if !ok {
			return fmt.Errorf("format: temporal literal has %T", lit.Value)
		}
		if isValidAtDateLiteral(s) {
			b.WriteByte('@')
			b.WriteString(s)
			return nil
		}
		writeQuotedString(b, s)
		return nil
	case ir.TypeText, ir.TypeUUID, ir.TypeJSON, ir.TypeEnum, ir.TypeUnknown:
		s, ok := lit.Value.(string)
		if !ok {
			return fmt.Errorf("format: text literal has %T", lit.Value)
		}
		writeQuotedString(b, s)
		return nil
	default:
		return fmt.Errorf("format: unsupported literal type %s", lit.Type)
	}
}

func writeSignedNumber(b *strings.Builder, s string, neg bool, minPrec int) error {
	// Negative literals need parens in unary/range/call-arg positions so `-`
	// cannot bind as binary subtraction or collide with `--` / `..`.
	needParen := neg && minPrec >= precRange
	if needParen {
		b.WriteByte('(')
	}
	b.WriteString(s)
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func isValidAtDateLiteral(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isValid := (c >= '0' && c <= '9') || c == '-' || c == ':' || c == 'T' || c == 'Z' || c == '.' || c == '+'
		if !isValid {
			return false
		}
	}
	if _, err := time.Parse("2006-01-02", s); err == nil {
		return true
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		_, off := t.Zone()
		return off >= -86340 && off <= 86340
	}
	for _, layout := range []string{"15:04:05.999999999", "15:04:05", "15:04"} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func writeQuotedString(b *strings.Builder, s string) {
	b.WriteByte('"')
	writeEscapedStringBody(b, s, false, false)
	b.WriteByte('"')
}

func writeEscapedByte(b *strings.Builder, c byte, escapeBraces bool) {
	switch c {
	case '\\':
		b.WriteString(`\\`)
	case '"':
		b.WriteString(`\"`)
	case '\n':
		b.WriteString(`\n`)
	case '\r':
		b.WriteString(`\r`)
	case '\t':
		b.WriteString(`\t`)
	case '\b':
		b.WriteString(`\b`)
	case '\f':
		b.WriteString(`\f`)
	case '{':
		if escapeBraces {
			b.WriteString("{{")
		} else {
			b.WriteByte('{')
		}
	case '}':
		if escapeBraces {
			b.WriteString("}}")
		} else {
			b.WriteByte('}')
		}
	default:
		if c < 0x20 || c == 0x7f {
			fmt.Fprintf(b, `\x%02x`, c)
		} else {
			b.WriteByte(c)
		}
	}
}

func writeEscapedStringBody(b *strings.Builder, s string, escapeBraces, skipBackticks bool) {
	for i := 0; i < len(s); {
		c := s[i]
		if skipBackticks && c == '"' {
			// Escape formatted `"..."` literals verbatim without triggering backtick spans on `` ` `` inside strings.
			writeEscapedByte(b, c, escapeBraces)
			i++
			for i < len(s) {
				sc := s[i]
				if sc == '\\' && i+1 < len(s) {
					writeEscapedByte(b, '\\', escapeBraces)
					writeEscapedByte(b, s[i+1], escapeBraces)
					i += 2
					continue
				}
				writeEscapedByte(b, sc, escapeBraces)
				i++
				if sc == '"' {
					break
				}
			}
			continue
		}
		if skipBackticks && c == '`' {
			end := strings.IndexByte(s[i+1:], '`')
			if end >= 0 {
				b.WriteString(s[i : i+end+2])
				i += end + 2
				continue
			}
		}
		writeEscapedByte(b, c, escapeBraces)
		i++
	}
}

func formatBlob(b *strings.Builder, bl *ir.BlobLit) error {
	hexStr := ""
	if len(bl.Data) > 0 {
		hexStr = hex.EncodeToString(bl.Data)
	} else if bl.Hex != "" {
		if len(bl.Hex)%2 != 0 {
			return errors.New("format: odd hex blob length")
		}
		hexStr = strings.ToLower(bl.Hex)
	}
	b.WriteString(`x"`)
	b.WriteString(hexStr)
	b.WriteByte('"')
	return nil
}

func formatUnary(b *strings.Builder, u *ir.Unary, minPrec, depth int) error {
	var op string
	switch u.Op {
	case token.TokenMinus:
		op = "-"
	case token.TokenNot:
		op = "!"
	default:
		return fmt.Errorf("format: unsupported unary op %s", u.Op)
	}
	needParen := minPrec > precUnary || (u.Op == token.TokenMinus && minPrec >= precRange)
	if needParen {
		b.WriteByte('(')
	}
	b.WriteString(op)
	childMin := precUnary
	if u.Op == token.TokenMinus {
		// Prevent `--x` or `-(-5)` ambiguity by forcing parens on nested unary minus/negative literal.
		childMin = precUnary + 1
	}
	if err := formatExpr(b, u.Expr, childMin, depth+1); err != nil {
		return err
	}
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func binaryOpInfo(op token.Type) (sym string, prec int, rightAssoc, ok bool) {
	switch op {
	case token.TokenOr:
		return "||", precOr, false, true
	case token.TokenAnd:
		return "&&", precAnd, false, true
	case token.TokenCoalesce:
		return "??", precCoalesce, false, true
	case token.TokenEq:
		return "==", precCompare, false, true
	case token.TokenNeq:
		return "!=", precCompare, false, true
	case token.TokenLt:
		return "<", precCompare, false, true
	case token.TokenLte:
		return "<=", precCompare, false, true
	case token.TokenGt:
		return ">", precCompare, false, true
	case token.TokenGte:
		return ">=", precCompare, false, true
	case token.TokenRegex:
		return "~=", precCompare, false, true
	case token.TokenTilde:
		return "~", precCompare, false, true
	case token.TokenPlus:
		return "+", precAdditive, false, true
	case token.TokenMinus:
		return "-", precAdditive, false, true
	case token.TokenStar:
		return "*", precMultiplicative, false, true
	case token.TokenSlash:
		return "/", precMultiplicative, false, true
	case token.TokenIntDiv:
		return "//", precMultiplicative, false, true
	case token.TokenPercent:
		return "%", precMultiplicative, false, true
	case token.TokenPow:
		return "**", precPow, true, true
	default:
		return "", 0, false, false
	}
}

func formatBinary(b *strings.Builder, bin *ir.Binary, minPrec, depth int) error {
	sym, prec, rightAssoc, ok := binaryOpInfo(bin.Op)
	if !ok {
		return fmt.Errorf("format: unsupported binary op %s", bin.Op)
	}
	needParen := prec < minPrec
	if needParen {
		b.WriteByte('(')
	}
	leftMin := prec
	rightMin := prec + 1
	if rightAssoc {
		leftMin = prec + 1
		rightMin = prec
	}
	if err := formatExpr(b, bin.Left, leftMin, depth+1); err != nil {
		return err
	}
	b.WriteByte(' ')
	b.WriteString(sym)
	b.WriteByte(' ')
	if err := formatExpr(b, bin.Right, rightMin, depth+1); err != nil {
		return err
	}
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func formatIsNull(b *strings.Builder, n *ir.IsNull, minPrec, depth int) error {
	needParen := precCompare < minPrec
	if needParen {
		b.WriteByte('(')
	}
	if err := formatExpr(b, n.Expr, precCompare+1, depth+1); err != nil {
		return err
	}
	if n.Not {
		b.WriteString(" != null")
	} else {
		b.WriteString(" == null")
	}
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func formatCall(b *strings.Builder, c *ir.Call, minPrec, depth int) error {
	name := strings.TrimPrefix(c.Func, "std.")
	if name == "" {
		return errors.New("format: empty function name")
	}
	segs := strings.Split(name, ".")
	formattedName, err := formatSegmentsChecked(segs, false)
	if err != nil {
		return err
	}
	if len(c.Args) == 0 {
		b.WriteString(formattedName)
		return nil
	}
	needParen := precFuncApply < minPrec
	if needParen {
		b.WriteByte('(')
	}
	b.WriteString(formattedName)
	for _, arg := range c.Args {
		b.WriteByte(' ')
		if arg.Name != "" {
			argName, err := formatIdentChecked(arg.Name)
			if err != nil {
				return err
			}
			b.WriteString(argName)
			b.WriteByte(':')
		}
		// Call arguments parse at precFuncApply, and negative literals/ranges
		// need parens so `-5` or `..10` doesn't attach to surrounding syntax.
		if err := formatCallArgValue(b, arg.Value, depth+1); err != nil {
			return err
		}
	}
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func formatCallArgValue(b *strings.Builder, v ir.Expr, depth int) error {
	if _, isRange := v.(*ir.Range); isRange {
		b.WriteByte('(')
		if err := formatExpr(b, v, precLowest, depth+1); err != nil {
			return err
		}
		b.WriteByte(')')
		return nil
	}
	return formatExpr(b, v, precRange, depth+1)
}

func formatArray(b *strings.Builder, arr *ir.Array, depth int) error {
	b.WriteByte('[')
	for i, item := range arr.Items {
		if i > 0 {
			b.WriteString(", ")
		}
		if err := formatExpr(b, item, precPipe, depth+1); err != nil {
			return err
		}
	}
	b.WriteByte(']')
	return nil
}

func formatTuple(b *strings.Builder, tup *ir.Tuple, depth int) error {
	b.WriteString("{ ")
	for i, f := range tup.Fields {
		if i > 0 {
			b.WriteString(", ")
		}
		if len(f.Segments) > 0 {
			s, err := formatSegmentsChecked(f.Segments, false)
			if err != nil {
				return err
			}
			b.WriteString(s)
			b.WriteString(" = ")
		} else if f.Name != "" {
			s, err := formatIdentChecked(f.Name)
			if err != nil {
				return err
			}
			b.WriteString(s)
			b.WriteString(" = ")
		}
		if err := formatExpr(b, f.Value, precPipe, depth+1); err != nil {
			return err
		}
	}
	b.WriteString(" }")
	return nil
}

func formatRange(b *strings.Builder, r *ir.Range, minPrec, depth int) error {
	needParen := precRange < minPrec
	if needParen {
		b.WriteByte('(')
	}
	if r.Start != nil {
		if err := formatExpr(b, r.Start, precRange+1, depth+1); err != nil {
			return err
		}
	}
	b.WriteString("..")
	if r.End != nil {
		if err := formatExpr(b, r.End, precRange+1, depth+1); err != nil {
			return err
		}
	}
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func formatFString(b *strings.Builder, fs *ir.FString, depth int) error {
	b.WriteString(`f"`)
	for _, p := range fs.Parts {
		if p.Expr == nil {
			writeEscapedStringBody(b, p.Text, true, false)
			continue
		}
		b.WriteByte('{')
		if seg, ok := plainFStringIdent(p.Expr); ok {
			b.WriteString(seg)
		} else {
			var sub strings.Builder
			if err := formatExpr(&sub, p.Expr, precLowest, depth+1); err != nil {
				return err
			}
			var esc strings.Builder
			writeEscapedStringBody(&esc, sub.String(), false, true)
			escStr := esc.String()
			if strings.HasPrefix(escStr, "{") {
				b.WriteByte(' ')
			}
			b.WriteString(escStr)
			if strings.HasSuffix(escStr, "}") {
				b.WriteByte(' ')
			}
		}
		b.WriteByte('}')
	}
	b.WriteByte('"')
	return nil
}

func plainFStringIdent(e ir.Expr) (string, bool) {
	cr, ok := e.(*ir.ColumnRef)
	if !ok || cr.RootQuoted || len(cr.Segments) != 1 {
		return "", false
	}
	seg := cr.Segments[0]
	if seg == "" {
		return "", false
	}
	switch strings.ToLower(seg) {
	case "true", "false", "null", "this", "that":
		return "", false
	}
	for i, rn := range seg {
		if i == 0 {
			if rn != '_' && !unicode.IsLetter(rn) {
				return "", false
			}
			continue
		}
		if rn != '_' && !unicode.IsLetter(rn) && !unicode.IsDigit(rn) {
			return "", false
		}
	}
	return seg, true
}

func formatCase(b *strings.Builder, c *ir.Case, depth int) error {
	if len(c.Branches) == 0 {
		return errors.New("format: case requires at least one branch")
	}
	b.WriteString("case [ ")
	for i, br := range c.Branches {
		if i > 0 {
			b.WriteString(", ")
		}
		if err := formatExpr(b, br.Condition, precLowest, depth+1); err != nil {
			return err
		}
		b.WriteString(" => ")
		if err := formatExpr(b, br.Value, precLowest, depth+1); err != nil {
			return err
		}
	}
	b.WriteString(" ]")
	return nil
}
