package sema

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
)

func isNullLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.LiteralExpr)
	return ok && lit.Type == token.TokenKeyword && lit.Value == "null"
}

func dottedPath(fa *ast.FieldAccessExpr) string {
	// Dotted paths are shallow, so collect the segments into a stack buffer and
	// join them root-to-leaf. Only the result string is heap-allocated; a
	// pathologically deep path falls back to a growing slice.
	var buf [8]string
	n := 0
	var cur ast.Expr = fa
	for cur != nil {
		if n == len(buf) {
			return dottedPathDeep(fa)
		}
		switch e := cur.(type) {
		case *ast.FieldAccessExpr:
			buf[n] = e.Field
			n++
			cur = e.Parent
		case *ast.IdentExpr:
			buf[n] = e.Name
			n++
			cur = nil
		default:
			cur = nil
		}
	}
	if n == 1 {
		return buf[0]
	}
	total := n - 1 // separators
	for i := range n {
		total += len(buf[i])
	}
	var b strings.Builder
	b.Grow(total)
	for i := n - 1; i >= 0; i-- {
		if i != n-1 {
			b.WriteByte('.')
		}
		b.WriteString(buf[i])
	}
	return b.String()
}

// dottedPathDeep handles paths deeper than dottedPath's stack buffer.
func dottedPathDeep(fa *ast.FieldAccessExpr) string {
	var parts []string
	var cur ast.Expr = fa
	for cur != nil {
		switch e := cur.(type) {
		case *ast.FieldAccessExpr:
			parts = append(parts, e.Field)
			cur = e.Parent
		case *ast.IdentExpr:
			parts = append(parts, e.Name)
			cur = nil
		default:
			cur = nil
		}
	}
	total := len(parts) - 1 // separators
	for _, p := range parts {
		total += len(p)
	}
	var b strings.Builder
	b.Grow(total)
	for i, part := range slices.Backward(parts) {
		if i != len(parts)-1 {
			b.WriteByte('.')
		}
		b.WriteString(part)
	}
	return b.String()
}

func exprName(e ast.Expr) (string, error) {
	switch ex := e.(type) {
	case *ast.IdentExpr:
		return ex.Name, nil
	case *ast.FieldAccessExpr:
		return dottedPath(ex), nil
	default:
		return "", fmt.Errorf("%w: cannot determine a name for %T", ErrInvalidArgument, e)
	}
}

// inferName derives an output column name for a select field, stripping a
// leading source qualifier so `e.first_name` names the column `first_name`.
func (s *scope) inferName(e ast.Expr) (string, error) {
	name, err := exprName(e)
	if err != nil {
		return "", err
	}
	if s.source != "" {
		if rest, ok := strings.CutPrefix(name, s.source+"."); ok {
			return rest, nil
		}
	}
	return name, nil
}

func literal(lit *ast.LiteralExpr) (ir.Expr, error) {
	switch lit.Type {
	case token.TokenNumber:
		return numberLiteral(lit.Value)
	case token.TokenString:
		return &ir.Literal{Value: lit.Value, Type: ir.TypeText}, nil
	case token.TokenBlob:
		return nil, unimplemented("blob literals")
	case token.TokenDate:
		typ, err := classifyDateLiteral(lit.Value)
		if err != nil {
			return nil, err
		}
		return &ir.Literal{Value: lit.Value, Type: typ}, nil
	case token.TokenKeyword:
		switch lit.Value {
		case "true":
			return &ir.Literal{Value: true, Type: ir.TypeBool}, nil
		case "false":
			return &ir.Literal{Value: false, Type: ir.TypeBool}, nil
		case "null":
			return &ir.Literal{Value: nil, Type: ir.TypeNull}, nil
		}
	}
	return &ir.Literal{Value: lit.Value, Type: ir.TypeUnknown}, nil
}

// numberLiteral parses a numeric literal token into a typed IR literal. It
// honors PRQL's `_` separators, `e` scientific notation, and `0x`/`0o`/`0b`
// radix prefixes.
func numberLiteral(s string) (ir.Expr, error) {
	// Fast path: most literals have no digit separators, so skip the scan that
	// strings.ReplaceAll would perform.
	clean := s
	if strings.IndexByte(s, '_') >= 0 {
		clean = strings.ReplaceAll(s, "_", "")
	}
	if len(clean) > 1 && clean[0] == '0' {
		switch clean[1] {
		case 'x', 'X':
			return parseIntLiteral(clean[2:], 16, s)
		case 'o', 'O':
			return parseIntLiteral(clean[2:], 8, s)
		case 'b', 'B':
			return parseIntLiteral(clean[2:], 2, s)
		}
	}
	if strings.ContainsAny(clean, ".eE") {
		f, err := strconv.ParseFloat(clean, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid number %q: %w", ErrInvalidLiteral, s, err)
		}
		return &ir.Literal{Value: f, Type: ir.TypeFloat}, nil
	}
	i, err := strconv.ParseInt(clean, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid integer %q: %w", ErrInvalidLiteral, s, err)
	}
	return &ir.Literal{Value: i, Type: ir.TypeInt}, nil
}

func parseIntLiteral(digits string, base int, orig string) (ir.Expr, error) {
	i, err := strconv.ParseInt(digits, base, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid integer %q: %w", ErrInvalidLiteral, orig, err)
	}
	return &ir.Literal{Value: i, Type: ir.TypeInt}, nil
}

func exprType(e ir.Expr) ir.Type {
	switch ex := e.(type) {
	case *ir.ColumnRef:
		return ex.Type
	case *ir.Literal:
		return ex.Type
	case *ir.Param:
		return ex.Type
	case *ir.Unary:
		return ex.Type
	case *ir.Binary:
		return ex.Type
	case *ir.IsNull:
		return ir.TypeBool
	case *ir.Call:
		return ex.Type
	case *ir.Range:
		return ir.TypeRange
	case *ir.RowRef:
		return ir.TypeTuple
	case *ir.EnumRef:
		return ex.Type
	case *ir.FString:
		return ex.Type
	case *ir.Case:
		return ex.Type
	case *ir.ExcludedRef:
		return ex.Type
	case *ir.Array:
		return ex.Type
	case *ir.Tuple:
		return ex.Type
	default:
		return ir.TypeUnknown
	}
}

func unaryType(op token.Type, operand ir.Expr) ir.Type {
	switch op {
	case token.TokenNot:
		return ir.TypeBool
	case token.TokenMinus:
		return exprType(operand)
	default:
		return ir.TypeUnknown
	}
}

func binaryType(op token.Type, left, right ir.Expr) ir.Type {
	switch op {
	case token.TokenEq,
		token.TokenNeq,
		token.TokenLt,
		token.TokenLte,
		token.TokenGt,
		token.TokenGte,
		token.TokenAnd,
		token.TokenOr,
		token.TokenRegex,
		token.TokenTilde:
		return ir.TypeBool
	case token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenSlash, token.TokenPercent,
		token.TokenIntDiv, token.TokenPow, token.TokenCoalesce:
		lt, rt := exprType(left), exprType(right)
		if lt == rt {
			return lt
		}
		return ir.TypeUnknown
	default:
		return ir.TypeUnknown
	}
}

// isComparisonOp reports whether op is a comparison whose operands must share a
// type family.
func isComparisonOp(op token.Type) bool {
	switch op {
	case token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		return true
	default:
		return false
	}
}

// coerceComparison enforces the comparison type rule: the two operands must be in
// the same type family. int and float are one numeric family; every other type is
// its own family. A literal or parameter operand is first coerced to the other
// operand's type when the coercion is well defined (a text literal to a temporal
// column, a date literal to a timestamp), so `ts == "2026-09-15"` keeps working
// while `text_col == ts_col` is rejected. A cross-family comparison is an error.
func coerceComparison(op token.Type, left, right ir.Expr) (ir.Expr, ir.Expr, error) {
	if !isComparisonOp(op) {
		return left, right, nil
	}
	lt, rt := exprType(left), exprType(right)
	if isCoercibleOperand(left) && rt != ir.TypeUnknown {
		if c, ok := coerceOperand(left, rt); ok {
			left, lt = c, rt
		}
	}
	if isCoercibleOperand(right) && lt != ir.TypeUnknown {
		if c, ok := coerceOperand(right, lt); ok {
			right, rt = c, lt
		}
	}
	if !sameTypeFamily(lt, rt) {
		return nil, nil, fmt.Errorf("%w: cannot compare %s with %s", ErrTypeMismatch, lt, rt)
	}
	return left, right, nil
}

// isCoercibleOperand reports whether e is a literal or parameter, the operands
// that may be retyped to match the other side of a comparison.
func isCoercibleOperand(e ir.Expr) bool {
	switch e.(type) {
	case *ir.Literal, *ir.Param:
		return true
	default:
		return false
	}
}

// coerceOperand retypes a literal or parameter to the target type when the
// coercion is well defined, returning the retyped expression. An operand whose
// type is not yet known (a bare parameter) takes the target type. The value is
// left as written; the executor parses a temporal value from its string form.
func coerceOperand(e ir.Expr, to ir.Type) (ir.Expr, bool) {
	from := exprType(e)
	if from == to {
		return e, true
	}
	if from != ir.TypeUnknown && !coercibleType(from, to) {
		return nil, false
	}
	switch v := e.(type) {
	case *ir.Literal:
		lit := *v
		lit.Type = to
		return &lit, true
	case *ir.Param:
		p := *v
		p.Type = to
		return &p, true
	default:
		return nil, false
	}
}

// coercibleType reports whether a value of type from can be coerced to type to
// for a comparison. Only well-defined widenings are allowed: a text value to a
// temporal type (parsed at evaluation), a date to a timestamp or back, and a text
// label to an enum column (resolved to the declared member at plan build time).
func coercibleType(from, to ir.Type) bool {
	switch to {
	case ir.TypeTimestamp:
		return from == ir.TypeText || from == ir.TypeDate
	case ir.TypeDate:
		return from == ir.TypeText || from == ir.TypeTimestamp
	case ir.TypeTime:
		return from == ir.TypeText
	case ir.TypeEnum:
		return from == ir.TypeText
	default:
		return false
	}
}

// sameTypeFamily reports whether two types may be compared. int and float are one
// numeric family; every other type is its own family. An unknown or null type is
// allowed through: null comparisons are unknown (SQL semantics), not a type
// error, and an unresolved type is deferred to run time.
func sameTypeFamily(a, b ir.Type) bool {
	if a == ir.TypeUnknown || b == ir.TypeUnknown || a == ir.TypeNull || b == ir.TypeNull {
		return true
	}
	if isNumericType(a) && isNumericType(b) {
		return true
	}
	return a == b
}

// isNumericType reports whether t is an integer or floating-point type.
func isNumericType(t ir.Type) bool {
	return t == ir.TypeInt || t == ir.TypeFloat
}

func columnFor(e ir.Expr, name string) ir.Column {
	return ir.Column{Name: name, Type: exprType(e)}
}
