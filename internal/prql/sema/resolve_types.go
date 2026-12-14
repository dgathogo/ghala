package sema

import (
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

func isNullLiteral(e syntax.Expr) bool {
	lit, ok := e.(*syntax.LiteralExpr)
	return ok && lit.Type == token.TokenKeyword && lit.Value == "null"
}

func dottedPath(fa *syntax.FieldAccessExpr) string {
	// Dotted paths are shallow, so collect the segments into a stack buffer and
	// join them root-to-leaf. Only the result string is heap-allocated; a
	// pathologically deep path falls back to a growing slice.
	var buf [8]string
	n := 0
	var cur syntax.Expr = fa
	for cur != nil {
		if n == len(buf) {
			return dottedPathDeep(fa)
		}
		switch e := cur.(type) {
		case *syntax.FieldAccessExpr:
			buf[n] = e.Field
			n++
			cur = e.Parent
		case *syntax.IdentExpr:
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
func dottedPathDeep(fa *syntax.FieldAccessExpr) string {
	var parts []string
	var cur syntax.Expr = fa
	for cur != nil {
		switch e := cur.(type) {
		case *syntax.FieldAccessExpr:
			parts = append(parts, e.Field)
			cur = e.Parent
		case *syntax.IdentExpr:
			parts = append(parts, e.Name)
			cur = nil
		default:
			cur = nil
		}
	}
	var b strings.Builder
	for i, part := range slices.Backward(parts) {
		if i != len(parts)-1 {
			b.WriteByte('.')
		}
		b.WriteString(part)
	}
	return b.String()
}

// fieldAccessIdents collects discrete identifier segments from root to leaf.
// It returns false if the root is a non-identifier expression.
func fieldAccessIdents(fa *syntax.FieldAccessExpr) ([]syntax.Ident, bool) {
	var rev []syntax.Ident
	var cur syntax.Expr = fa
	for cur != nil {
		switch e := cur.(type) {
		case *syntax.FieldAccessExpr:
			rev = append(rev, syntax.Ident{Name: e.Field, Quoted: e.Quoted})
			cur = e.Parent
		case *syntax.IdentExpr:
			rev = append(rev, syntax.Ident{Name: e.Name, Quoted: e.Quoted})
			cur = nil
		default:
			return nil, false
		}
	}
	out := make([]syntax.Ident, len(rev))
	for i := range rev {
		out[i] = rev[len(rev)-1-i]
	}
	return out, true
}

func identsToStrings(idents []syntax.Ident) []string {
	if len(idents) == 0 {
		return nil
	}
	out := make([]string, len(idents))
	for i, id := range idents {
		out[i] = id.Name
	}
	return out
}

func exprIdents(e syntax.Expr) ([]syntax.Ident, bool) {
	switch ex := e.(type) {
	case *syntax.IdentExpr:
		return []syntax.Ident{{Name: ex.Name, Quoted: ex.Quoted}}, true
	case *syntax.FieldAccessExpr:
		return fieldAccessIdents(ex)
	default:
		return nil, false
	}
}

func exprName(e syntax.Expr) (string, error) {
	switch ex := e.(type) {
	case *syntax.IdentExpr:
		return ex.Name, nil
	case *syntax.FieldAccessExpr:
		return dottedPath(ex), nil
	default:
		return "", fmt.Errorf("%w: cannot determine a name for %T", ErrInvalidArgument, e)
	}
}

// inferName derives an output column name for a select field, stripping a
// leading source qualifier so `e.first_name` names the column `first_name`.
func (s *scope) inferName(e syntax.Expr) (string, error) {
	name, err := exprName(e)
	if err != nil {
		return "", err
	}
	if s.source != "" {
		if idents, ok := exprIdents(e); ok {
			if len(idents) > 1 && strings.EqualFold(idents[0].Name, s.source) {
				return joinStrings(identsToStrings(idents[1:])), nil
			}
			return name, nil
		}
		if rest, ok := strings.CutPrefix(name, s.source+"."); ok {
			return rest, nil
		}
	}
	return name, nil
}

// inferSegments derives discrete output column segments for an unaliased
// select/derive field, stripping a leading source qualifier when present.
func (s *scope) inferSegments(e syntax.Expr, fallbackName string) []string {
	if idents, ok := exprIdents(e); ok && len(idents) > 0 {
		if s.source != "" && len(idents) > 1 && strings.EqualFold(idents[0].Name, s.source) {
			return identsToStrings(idents[1:])
		}
		return identsToStrings(idents)
	}
	if fallbackName == "" {
		return nil
	}
	return []string{fallbackName}
}

func joinStrings(segs []string) string {
	return strings.Join(segs, ".")
}

func literal(lit *syntax.LiteralExpr) (ir.Expr, error) {
	switch lit.Type {
	case token.TokenNumber:
		return numberLiteral(lit.Value)
	case token.TokenString:
		return &ir.Literal{Value: lit.Value, Type: ir.TypeText}, nil
	case token.TokenBlob:
		data, err := hex.DecodeString(lit.Value)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid hex blob literal: %w", ErrInvalidLiteral, err)
		}
		return &ir.BlobLit{
			Data: data,
			Hex:  hex.EncodeToString(data),
			Type: ir.TypeBlob,
		}, nil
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
	case *ir.BlobLit:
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

func exprTypeIdentity(e ir.Expr) (ir.Type, string, int) {
	switch ex := e.(type) {
	case *ir.ColumnRef:
		return ex.Type, ex.TypeName, ex.EnumID
	case *ir.ExcludedRef:
		return ex.Type, ex.TypeName, ex.EnumID
	case *ir.Param:
		return ex.Type, ex.TypeName, ex.EnumID
	case *ir.EnumRef:
		return ex.Type, ex.TypeName, ex.EnumID
	case *ir.BlobLit:
		return ex.Type, "", 0
	case *ir.Literal:
		return ex.Type, "", 0
	case *ir.Binary:
		if ex.Op == token.TokenCoalesce {
			lt, ln, le := exprTypeIdentity(ex.Left)
			if lt != ir.TypeNull && lt != ir.TypeUnknown {
				return lt, ln, le
			}
			return exprTypeIdentity(ex.Right)
		}
		return ex.Type, "", 0
	case *ir.Call:
		switch ex.Func {
		case "std.min", "std.max", "std.first", "std.last", "std.lag", "std.lead":
			if len(ex.Args) == 1 {
				return exprTypeIdentity(ex.Args[0].Value)
			}
		}
		return ex.Type, "", 0
	case *ir.Case:
		for _, br := range ex.Branches {
			vt, vn, ve := exprTypeIdentity(br.Value)
			if vt != ir.TypeNull && vt != ir.TypeUnknown {
				return vt, vn, ve
			}
		}
		return ex.Type, "", 0
	default:
		return exprType(e), "", 0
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
	case token.TokenCoalesce:
		lt, rt := exprType(left), exprType(right)
		if lt != ir.TypeNull && lt != ir.TypeUnknown {
			return lt
		}
		return rt
	case token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenSlash, token.TokenPercent,
		token.TokenIntDiv, token.TokenPow:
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

// coerceMatch validates and coerces operands of `~` and `~=` (`text ~ text -> bool`).
func (s *scope) coerceMatch(left, right ir.Expr) (ir.Expr, ir.Expr, error) {
	if p, ok := left.(*ir.Param); ok && p.Type == ir.TypeUnknown {
		cp := *p
		cp.Type = ir.TypeText
		left = &cp
	}
	if p, ok := right.(*ir.Param); ok && p.Type == ir.TypeUnknown {
		cp := *p
		cp.Type = ir.TypeText
		right = &cp
	}
	lt, rt := exprType(left), exprType(right)
	if lt != ir.TypeUnknown && lt != ir.TypeNull && lt != ir.TypeText {
		return nil, nil, fmt.Errorf("%w: text match requires text operands, got %s", ErrTypeMismatch, lt)
	}
	if rt != ir.TypeUnknown && rt != ir.TypeNull && rt != ir.TypeText {
		return nil, nil, fmt.Errorf("%w: text match requires text operands, got %s", ErrTypeMismatch, rt)
	}
	return left, right, nil
}

// isArithmeticOp reports whether op is an arithmetic operator whose operands
// must be numeric (or unknown/null).
func isArithmeticOp(op token.Type) bool {
	switch op {
	case token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenSlash,
		token.TokenIntDiv, token.TokenPercent, token.TokenPow:
		return true
	default:
		return false
	}
}

func isArithmeticOperandType(t ir.Type) bool {
	return t == ir.TypeUnknown || t == ir.TypeNull || isNumericType(t)
}

// coerceComparison enforces type rules for comparisons, matches, coalesces, and
// arithmetic operators.
func (s *scope) coerceComparison(op token.Type, left, right ir.Expr) (ir.Expr, ir.Expr, error) {
	if op == token.TokenTilde || op == token.TokenRegex {
		return s.coerceMatch(left, right)
	}
	if op == token.TokenCoalesce {
		return s.coerceCoalesce(left, right)
	}
	if isArithmeticOp(op) {
		lt, rt := exprType(left), exprType(right)
		if !isArithmeticOperandType(lt) || !isArithmeticOperandType(rt) {
			return nil, nil, fmt.Errorf(
				"%w: arithmetic operator %s requires numeric operands, got %s and %s",
				ErrTypeMismatch, op, lt, rt,
			)
		}
		return left, right, nil
	}
	if !isComparisonOp(op) {
		return left, right, nil
	}
	lt, lName, lEnumID := exprTypeIdentity(left)
	rt, rName, rEnumID := exprTypeIdentity(right)
	if isCoercibleOperand(left) && rt != ir.TypeUnknown {
		c, ok, err := s.coerceOperandTo(left, rt, rName, rEnumID)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			left = c
			lt, lName, lEnumID = exprTypeIdentity(left)
		}
	}
	if isCoercibleOperand(right) && lt != ir.TypeUnknown {
		c, ok, err := s.coerceOperandTo(right, lt, lName, lEnumID)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			right = c
			rt, rName, rEnumID = exprTypeIdentity(right)
		}
	}
	if !sameTypeFamily(lt, rt) {
		return nil, nil, fmt.Errorf("%w: cannot compare %s with %s", ErrTypeMismatch, lt, rt)
	}
	if !sameTypeIdentity(lt, lName, lEnumID, rt, rName, rEnumID, s.provider) {
		return nil, nil, fmt.Errorf(
			"%w: cannot compare %s (%s) with %s (%s)",
			ErrTypeMismatch, lt, lName, rt, rName,
		)
	}
	return left, right, nil
}

func (s *scope) coerceCoalesce(left, right ir.Expr) (ir.Expr, ir.Expr, error) {
	lt, lName, lEnumID := exprTypeIdentity(left)
	rt, rName, rEnumID := exprTypeIdentity(right)
	if isCoercibleOperand(left) && rt != ir.TypeUnknown && rt != ir.TypeNull {
		c, ok, err := s.coerceOperandTo(left, rt, rName, rEnumID)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			left = c
			lt, lName, lEnumID = exprTypeIdentity(left)
		}
	}
	if isCoercibleOperand(right) && lt != ir.TypeUnknown && lt != ir.TypeNull {
		c, ok, err := s.coerceOperandTo(right, lt, lName, lEnumID)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			right = c
			rt, rName, rEnumID = exprTypeIdentity(right)
		}
	}
	if !sameTypeFamily(lt, rt) {
		return nil, nil, fmt.Errorf("%w: cannot coalesce %s with %s", ErrTypeMismatch, lt, rt)
	}
	if !sameTypeIdentity(lt, lName, lEnumID, rt, rName, rEnumID, s.provider) {
		return nil, nil, fmt.Errorf(
			"%w: cannot coalesce %s (%s) with %s (%s)",
			ErrTypeMismatch, lt, lName, rt, rName,
		)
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

// coerceOperandTo retypes a literal or parameter to the target type (and
// enum/composite identity) when the coercion is well defined, validating literal
// syntax/domain and resolving enum string literals to *ir.EnumRef at compile time.
func (s *scope) coerceOperandTo(
	e ir.Expr,
	to ir.Type,
	toName string,
	toEnumID int,
) (ir.Expr, bool, error) {
	from, fromName, fromEnumID := exprTypeIdentity(e)
	if from == to {
		if p, ok := e.(*ir.Param); ok && (p.TypeName == "" || p.EnumID == 0) {
			cp := *p
			if cp.TypeName == "" {
				cp.TypeName = toName
			}
			if cp.EnumID == 0 {
				cp.EnumID = toEnumID
			}
			return &cp, true, nil
		}
		_ = fromName
		_ = fromEnumID
		return e, true, nil
	}
	if from != ir.TypeUnknown && !coercibleType(from, to) {
		return nil, false, nil
	}
	switch v := e.(type) {
	case *ir.Literal:
		if str, ok := v.Value.(string); ok {
			if to == ir.TypeEnum {
				if toName != "" && s.provider != nil {
					ref, found, err := resolveEnumMemberByName(s.provider, toName, str)
					if err != nil {
						return nil, false, err
					}
					if found {
						return ref, true, nil
					}
				}
				// Without provider enum metadata, keep typed literal as fallback.
				lit := *v
				lit.Type = to
				return &lit, true, nil
			}
			if err := validateCoercedLiteral(str, to); err != nil {
				return nil, false, err
			}
		}
		lit := *v
		lit.Type = to
		return &lit, true, nil
	case *ir.Param:
		p := *v
		p.Type = to
		p.TypeName = toName
		p.EnumID = toEnumID
		return &p, true, nil
	default:
		return nil, false, nil
	}
}

func resolveEnumMemberByName(provider SchemaProvider, enumName, memberName string) (*ir.EnumRef, bool, error) {
	et, ok := provider.Enum(enumName)
	if !ok {
		return nil, false, nil
	}
	for i, m := range et.Members {
		if strings.EqualFold(m.Name, memberName) {
			if m.Value < int64(math.MinInt16) || m.Value > int64(math.MaxInt16) {
				return nil, true, fmt.Errorf(
					"%w: member %q of enum %q has value %d outside the 16-bit range",
					ErrInvalidLiteral, m.Name, enumName, m.Value,
				)
			}
			return &ir.EnumRef{
				EnumID:   et.ID,
				TypeName: enumName,
				Member:   m.Name,
				Index:    i,
				Value:    int16(m.Value),
				Type:     ir.TypeEnum,
			}, true, nil
		}
	}
	return nil, true, fmt.Errorf(
		"%w: %w: %q is not a member of enum %q",
		ErrInvalidLiteral, ErrFieldNotFound, memberName, enumName,
	)
}

func validateCoercedLiteral(s string, to ir.Type) error {
	switch to {
	case ir.TypeDate:
		if _, err := time.Parse(dateOnlyLayout, s); err == nil {
			return nil
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			if _, off := t.Zone(); off >= -86340 && off <= 86340 {
				return nil
			}
		}
		return fmt.Errorf("%w: %q is not a valid date", ErrInvalidLiteral, s)
	case ir.TypeTime:
		for _, layout := range timeOfDayLayouts {
			if _, err := time.Parse(layout, s); err == nil {
				return nil
			}
		}
		return fmt.Errorf("%w: %q is not a valid time", ErrInvalidLiteral, s)
	case ir.TypeTimestamp:
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			if _, off := t.Zone(); off >= -86340 && off <= 86340 {
				return nil
			}
		}
		if _, err := time.Parse(dateOnlyLayout, s); err == nil {
			return nil
		}
		for _, layout := range []string{
			"2006-01-02T15:04:05.999999999",
			"2006-01-02 15:04:05.999999999",
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
		} {
			if _, err := time.Parse(layout, s); err == nil {
				return nil
			}
		}
		return fmt.Errorf("%w: %q is not a valid timestamp", ErrInvalidLiteral, s)
	case ir.TypeUUID:
		if !isValidUUID(s) {
			return fmt.Errorf("%w: %q is not a valid uuid", ErrInvalidLiteral, s)
		}
		return nil
	case ir.TypeJSON:
		trimmed := strings.TrimSpace(s)
		if len(trimmed) == 0 || !jsontext.Value(trimmed).IsValid() {
			return fmt.Errorf("%w: %q is not valid json", ErrInvalidLiteral, s)
		}
		return nil
	default:
		return nil
	}
}

func isValidUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// coercibleType reports whether a value of type from can be coerced to type to
// for a comparison.
func coercibleType(from, to ir.Type) bool {
	switch to {
	case ir.TypeTimestamp:
		return from == ir.TypeText || from == ir.TypeDate
	case ir.TypeDate:
		return from == ir.TypeText || from == ir.TypeTimestamp
	case ir.TypeTime:
		return from == ir.TypeText
	case ir.TypeUUID:
		return from == ir.TypeText
	case ir.TypeJSON:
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

func sameTypeIdentity(
	lt ir.Type, lName string, lEnumID int,
	rt ir.Type, rName string, rEnumID int,
	provider SchemaProvider,
) bool {
	if lt != rt {
		return true
	}
	switch lt {
	case ir.TypeEnum:
		if lEnumID == 0 && lName != "" && provider != nil {
			if et, ok := provider.Enum(lName); ok {
				lEnumID = et.ID
			}
		}
		if rEnumID == 0 && rName != "" && provider != nil {
			if et, ok := provider.Enum(rName); ok {
				rEnumID = et.ID
			}
		}
		if lEnumID != 0 && rEnumID != 0 {
			return lEnumID == rEnumID
		}
		if lName != "" && rName != "" {
			return strings.EqualFold(lName, rName)
		}
		return true
	case ir.TypeComposite:
		if lName != "" && rName != "" {
			return strings.EqualFold(lName, rName)
		}
		return true
	default:
		return true
	}
}

// isNumericType reports whether t is an integer or floating-point type.
func isNumericType(t ir.Type) bool {
	return t == ir.TypeInt || t == ir.TypeFloat
}

func columnFor(e ir.Expr, name string) ir.Column {
	t, typeName, enumID := exprTypeIdentity(e)
	return ir.Column{
		Name:     name,
		Segments: []string{name},
		Type:     t,
		TypeName: typeName,
		EnumID:   enumID,
	}
}

func (s *scope) columnForSegments(e ir.Expr, name string, segs []string) ir.Column {
	t, typeName, enumID := exprTypeIdentity(e)
	if len(segs) == 0 && name != "" {
		segs = []string{name}
	}
	col := ir.Column{
		Name:     name,
		Segments: segs,
		Type:     t,
		TypeName: typeName,
		EnumID:   enumID,
	}
	if t == ir.TypeComposite {
		switch ex := e.(type) {
		case *ir.ColumnRef:
			if ex.Index >= 0 && ex.Index < len(s.columns) {
				src := s.columns[ex.Index]
				for _, fid := range ex.Path {
					for _, f := range src.Fields {
						if f.FieldID == fid {
							src = f
							break
						}
					}
				}
				col.Fields = src.Fields
			}
		}
		if len(col.Fields) == 0 && typeName != "" && s.provider != nil {
			if fields, ok := s.provider.Composite(typeName); ok {
				col.Fields = fields
			}
		}
	}
	return col
}
