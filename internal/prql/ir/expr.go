package ir

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/prql/token"
)

// FormatExpr formats a resolved IR expression into deterministic PRQL source text.
func FormatExpr(expr Expr) (string, error) {
	if expr == nil {
		return "", errors.New("format: nil expression")
	}
	var b strings.Builder
	if err := formatExpr(&b, expr, token.PrecLowest, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

func formatExpr(b *strings.Builder, expr Expr, minPrec, depth int) error {
	if depth > maxFormatDepth {
		return errors.New("format: maximum expression depth exceeded")
	}
	if expr == nil {
		return errors.New("format: nil expression")
	}
	switch ex := expr.(type) {
	case *Literal:
		return formatLiteral(b, ex, minPrec)
	case *BlobLit:
		return formatBlob(b, ex)
	case *ColumnRef:
		return formatColumnRef(b, ex.Segments, ex.Name, ex.RootQuoted)
	case *ExcludedRef:
		b.WriteString("excluded.")
		return formatColumnRef(b, ex.Segments, ex.Name, ex.RootQuoted)
	case *EnumRef:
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
	case *Param:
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
	case *RowRef:
		if ex.Which == "" {
			return errors.New("format: empty RowRef qualifier")
		}
		b.WriteString(ex.Which)
		return nil
	case *Unary:
		return formatUnary(b, ex, minPrec, depth)
	case *Binary:
		return formatBinary(b, ex, minPrec, depth)
	case *IsNull:
		return formatIsNull(b, ex, minPrec, depth)
	case *Call:
		return formatCall(b, ex, minPrec, depth)
	case *Array:
		return formatArray(b, ex, depth)
	case *Tuple:
		return formatTuple(b, ex, depth)
	case *Range:
		return formatRange(b, ex, minPrec, depth)
	case *FString:
		return formatFString(b, ex, depth)
	case *Case:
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
	if len(segs) >= 2 && IsBuiltinPrefix(segs[0]) {
		rootQuoted = true
	}
	formatted, err := formatSegmentsChecked(segs, rootQuoted)
	if err != nil {
		return err
	}
	b.WriteString(formatted)
	return nil
}

func formatLiteral(b *strings.Builder, lit *Literal, minPrec int) error {
	if lit.Type == TypeNull || lit.Value == nil {
		b.WriteString("null")
		return nil
	}
	switch lit.Type {
	case TypeBool:
		v, ok := lit.Value.(bool)
		if !ok {
			return fmt.Errorf("format: bool literal has %T", lit.Value)
		}
		b.WriteString(strconv.FormatBool(v))
		return nil
	case TypeInt:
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
	case TypeFloat:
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
	case TypeDate, TypeTime, TypeTimestamp:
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
	case TypeText, TypeUUID, TypeJSON, TypeEnum, TypeUnknown:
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
	needParen := neg && minPrec >= token.PrecRange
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
		b.WriteByte('\\')
		b.WriteByte(c)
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
			// Add an outer backslash escape layer for nested "..." literals inside f-strings.
			i = writeNestedQuotedString(
				b, s, i, escapeBraces, c,
				isIrLiteralPrefix(s, i, 'r'),
				isIrLiteralPrefix(s, i, 'f'),
			)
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

func isIrLiteralPrefix(s string, quoteIdx int, prefix byte) bool {
	if quoteIdx == 0 || s[quoteIdx-1] != prefix {
		return false
	}
	if quoteIdx == 1 {
		return true
	}
	prevPos := quoteIdx - 1
	bs := 0
	for p := prevPos - 1; p >= 0 && s[p] == '\\'; p-- {
		bs++
	}
	if bs%2 == 1 {
		return false
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:prevPos])
	return prev != '_' && !unicode.IsLetter(prev) && !unicode.IsDigit(prev)
}

func writeNestedQuotedString(
	b *strings.Builder,
	s string,
	start int,
	escapeBraces bool,
	nestedQ byte,
	raw, isFString bool,
) int {
	writeByte := func(c byte) {
		writeEscapedByte(b, c, escapeBraces)
	}
	i := start
	writeByte(nestedQ)
	i++
	depth := 0
	for i < len(s) {
		sc := s[i]
		if !isFString || depth == 0 {
			if !raw && sc == '\\' && i+1 < len(s) {
				writeByte('\\')
				writeByte(s[i+1])
				i += 2
				continue
			}
			if isFString && (sc == '{' || sc == '}') {
				if i+1 < len(s) && s[i+1] == sc {
					writeByte(sc)
					writeByte(sc)
					i += 2
				} else {
					if sc == '{' {
						depth = 1
					}
					writeByte(sc)
					i++
				}
				continue
			}
			writeByte(sc)
			i++
			if sc == nestedQ {
				return i
			}
			continue
		}

		// Inside `{...}` interpolation of a nested f-string.
		switch sc {
		case '{':
			depth++
			writeByte('{')
			i++
		case '}':
			depth--
			writeByte('}')
			i++
		case '`':
			end := strings.IndexByte(s[i+1:], '`')
			if end >= 0 {
				for k := i; k < i+end+2; k++ {
					writeByte(s[k])
				}
				i += end + 2
				continue
			}
			writeByte(sc)
			i++
		case '#':
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				for k := i; k < len(s); k++ {
					writeByte(s[k])
				}
				return len(s)
			}
			for k := i; k < i+nl+1; k++ {
				writeByte(s[k])
			}
			i += nl + 1
		case '"':
			i = writeNestedQuotedString(
				b, s, i, escapeBraces, sc,
				isIrLiteralPrefix(s, i, 'r'),
				isIrLiteralPrefix(s, i, 'f'),
			)
		default:
			writeByte(sc)
			i++
		}
	}
	return i
}

func formatBlob(b *strings.Builder, bl *BlobLit) error {
	const hexDigits = "0123456789abcdef"
	if len(bl.Data) > 0 {
		b.Grow(len(bl.Data)*2 + 3)
		b.WriteString(`x"`)
		for _, v := range bl.Data {
			b.WriteByte(hexDigits[v>>4])
			b.WriteByte(hexDigits[v&0x0f])
		}
		b.WriteByte('"')
		return nil
	}
	if bl.Hex != "" {
		if len(bl.Hex)%2 != 0 {
			return errors.New("format: odd hex blob length")
		}
		b.Grow(len(bl.Hex) + 3)
		b.WriteString(`x"`)
		for i := range len(bl.Hex) {
			c := bl.Hex[i]
			if c >= 'A' && c <= 'F' {
				c += 'a' - 'A'
			}
			b.WriteByte(c)
		}
		b.WriteByte('"')
		return nil
	}
	b.WriteString(`x""`)
	return nil
}

func formatUnary(b *strings.Builder, u *Unary, minPrec, depth int) error {
	var op string
	switch u.Op {
	case token.TokenMinus:
		op = "-"
	case token.TokenNot:
		op = "!"
	default:
		return fmt.Errorf("format: unsupported unary op %s", u.Op)
	}
	needParen := minPrec > token.PrecUnary || (u.Op == token.TokenMinus && minPrec >= token.PrecRange)
	if needParen {
		b.WriteByte('(')
	}
	b.WriteString(op)
	childMin := token.PrecUnary
	if u.Op == token.TokenMinus {
		// Prevent `--x` or `-(-5)` ambiguity by forcing parens on nested unary minus/negative literal.
		childMin = token.PrecUnary + 1
	}
	if err := formatExpr(b, u.Expr, childMin, depth+1); err != nil {
		return err
	}
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func formatBinary(b *strings.Builder, bin *Binary, minPrec, depth int) error {
	sym, prec, rightAssoc, ok := token.BinaryOpInfo(bin.Op)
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

func formatIsNull(b *strings.Builder, n *IsNull, minPrec, depth int) error {
	needParen := token.PrecCompare < minPrec
	if needParen {
		b.WriteByte('(')
	}
	if err := formatExpr(b, n.Expr, token.PrecCompare+1, depth+1); err != nil {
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

func formatCall(b *strings.Builder, c *Call, minPrec, depth int) error {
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
	needParen := token.PrecFuncApply < minPrec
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

func formatCallArgValue(b *strings.Builder, v Expr, depth int) error {
	if _, isRange := v.(*Range); isRange {
		b.WriteByte('(')
		if err := formatExpr(b, v, token.PrecLowest, depth+1); err != nil {
			return err
		}
		b.WriteByte(')')
		return nil
	}
	return formatExpr(b, v, token.PrecRange, depth+1)
}

func formatArray(b *strings.Builder, arr *Array, depth int) error {
	b.WriteByte('[')
	for i, item := range arr.Items {
		if i > 0 {
			b.WriteString(", ")
		}
		if err := formatExpr(b, item, token.PrecPipe, depth+1); err != nil {
			return err
		}
	}
	b.WriteByte(']')
	return nil
}

func formatTuple(b *strings.Builder, tup *Tuple, depth int) error {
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
		if err := formatExpr(b, f.Value, token.PrecPipe, depth+1); err != nil {
			return err
		}
	}
	b.WriteString(" }")
	return nil
}

func formatRange(b *strings.Builder, r *Range, minPrec, depth int) error {
	needParen := token.PrecRange < minPrec
	if needParen {
		b.WriteByte('(')
	}
	if r.Start != nil {
		if err := formatExpr(b, r.Start, token.PrecRange+1, depth+1); err != nil {
			return err
		}
	}
	b.WriteString("..")
	if r.End != nil {
		if err := formatExpr(b, r.End, token.PrecRange+1, depth+1); err != nil {
			return err
		}
	}
	if needParen {
		b.WriteByte(')')
	}
	return nil
}

func exprContainsFString(e Expr, depth int) bool {
	if e == nil || depth > maxFormatDepth {
		return false
	}
	switch x := e.(type) {
	case *FString:
		return true
	case *Unary:
		return exprContainsFString(x.Expr, depth+1)
	case *Binary:
		return exprContainsFString(x.Left, depth+1) || exprContainsFString(x.Right, depth+1)
	case *IsNull:
		return exprContainsFString(x.Expr, depth+1)
	case *Call:
		for _, a := range x.Args {
			if exprContainsFString(a.Value, depth+1) {
				return true
			}
		}
	case *Range:
		return exprContainsFString(x.Start, depth+1) || exprContainsFString(x.End, depth+1)
	case *Array:
		return slices.ContainsFunc(x.Items, func(it Expr) bool {
			return exprContainsFString(it, depth+1)
		})
	case *Tuple:
		for _, f := range x.Fields {
			if exprContainsFString(f.Value, depth+1) {
				return true
			}
		}
	case *Case:
		for _, br := range x.Branches {
			if exprContainsFString(br.Condition, depth+1) || exprContainsFString(br.Value, depth+1) {
				return true
			}
		}
	}
	return false
}

func maxConsecutiveByte(s string, target byte) int {
	maxRun := 0
	cur := 0
	for i := range len(s) {
		if s[i] == target {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	return maxRun
}

func formatFString(b *strings.Builder, fs *FString, depth int) error {
	if depth > maxFormatDepth {
		return errors.New("format: maximum nesting depth exceeded")
	}
	hasNestedF := false
	for _, p := range fs.Parts {
		if p.Expr != nil && exprContainsFString(p.Expr, depth+1) {
			hasNestedF = true
			break
		}
	}
	if !hasNestedF {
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
				if err := formatExpr(&sub, p.Expr, token.PrecLowest, depth+1); err != nil {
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

	// Nested f-string present: use an odd double-quote delimiter longer than any
	// consecutive `"` run in the formatted interpolations so nested literals copy verbatim.
	formatted := make([]string, len(fs.Parts))
	isPlain := make([]bool, len(fs.Parts))
	maxRun := 1
	for i, p := range fs.Parts {
		if p.Expr == nil {
			continue
		}
		if seg, ok := plainFStringIdent(p.Expr); ok {
			formatted[i] = seg
			isPlain[i] = true
			continue
		}
		var sub strings.Builder
		if err := formatExpr(&sub, p.Expr, token.PrecLowest, depth+1); err != nil {
			return err
		}
		s := sub.String()
		formatted[i] = s
		if run := maxConsecutiveByte(s, '"'); run > maxRun {
			maxRun = run
		}
	}
	delim := maxRun + 2
	if maxRun%2 == 0 {
		delim = maxRun + 1
	}

	b.WriteByte('f')
	for range delim {
		b.WriteByte('"')
	}
	for i, p := range fs.Parts {
		if p.Expr == nil {
			writeEscapedStringBody(b, p.Text, true, false)
			continue
		}
		b.WriteByte('{')
		s := formatted[i]
		if !isPlain[i] && strings.HasPrefix(s, "{") {
			b.WriteByte(' ')
		}
		b.WriteString(s)
		if !isPlain[i] && strings.HasSuffix(s, "}") {
			b.WriteByte(' ')
		}
		b.WriteByte('}')
	}
	for range delim {
		b.WriteByte('"')
	}
	return nil
}

func plainFStringIdent(e Expr) (string, bool) {
	cr, ok := e.(*ColumnRef)
	if !ok || cr.RootQuoted || len(cr.Segments) != 1 {
		return "", false
	}
	seg := cr.Segments[0]
	if seg == "" {
		return "", false
	}
	if token.LookupKeyword(strings.ToLower(seg)) != token.TokenIdentifier {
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

func formatCase(b *strings.Builder, c *Case, depth int) error {
	if len(c.Branches) == 0 {
		return errors.New("format: case requires at least one branch")
	}
	b.WriteString("case [ ")
	for i, br := range c.Branches {
		if i > 0 {
			b.WriteString(", ")
		}
		if err := formatExpr(b, br.Condition, token.PrecLowest, depth+1); err != nil {
			return err
		}
		b.WriteString(" => ")
		if err := formatExpr(b, br.Value, token.PrecLowest, depth+1); err != nil {
			return err
		}
	}
	b.WriteString(" ]")
	return nil
}
