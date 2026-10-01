package exec

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

var (
	// ErrTypeMismatch indicates incompatible types in expressions or DML.
	ErrTypeMismatch = errors.New("zenithdb: type mismatch")

	// ErrInvalidEnumLabel indicates a label that does not belong to the declared enum.
	ErrInvalidEnumLabel = errors.New("zenithdb: invalid enum label")

	// ErrCannotInferParamType indicates a parameter whose type cannot be inferred from context.
	ErrCannotInferParamType = errors.New("zenithdb: cannot infer parameter type")
)

// TypeChecker performs static type inference and operator compatibility checks.
type TypeChecker struct {
	cat       *catalog.Catalog
	cols      map[string]ColumnMeta
	paramSubs map[int]encoding.TypeID
}

// NewTypeChecker constructs a TypeChecker with catalog context and column metadata.
func NewTypeChecker(cat *catalog.Catalog, cols []ColumnMeta) *TypeChecker {
	colMap := make(map[string]ColumnMeta, len(cols))
	for _, c := range cols {
		colMap[strings.ToLower(c.Name)] = c
	}
	return &TypeChecker{
		cat:       cat,
		cols:      colMap,
		paramSubs: make(map[int]encoding.TypeID),
	}
}

// CheckExpr verifies type compatibility of an expression and returns its inferred TypeID.
func (tc *TypeChecker) CheckExpr(expr prql.Expr) (encoding.TypeID, error) {
	if expr == nil {
		return 0, errors.New("cannot check nil expression")
	}

	switch e := expr.(type) {
	case *prql.LiteralExpr:
		switch e.Type {
		case prql.TokenNumber:
			if strings.Contains(e.Value, ".") {
				return encoding.TypeDouble, nil
			}
			return encoding.TypeInt, nil
		case prql.TokenString:
			return encoding.TypeVarchar, nil
		case prql.TokenKeyword:
			if e.Value == "true" || e.Value == "false" {
				return encoding.TypeBoolean, nil
			}
			if e.Value == "null" {
				return 0, nil // untyped null
			}
		}
		return encoding.TypeVarchar, nil

	case *prql.IdentExpr:
		meta, ok := tc.cols[strings.ToLower(e.Name)]
		if !ok {
			return 0, fmt.Errorf("column %q not found", e.Name)
		}
		return meta.TypeID, nil

	case *prql.FieldAccessExpr:
		path := extractDottedPath(e)
		meta, ok := tc.cols[strings.ToLower(path)]
		if !ok {
			return 0, fmt.Errorf("column %q not found", path)
		}
		return meta.TypeID, nil

	case *prql.ParamExpr:
		if t, ok := tc.paramSubs[e.Index]; ok {
			return t, nil
		}
		return 0, nil // untyped param

	case *prql.UnaryExpr:
		t, err := tc.CheckExpr(e.Expr)
		if err != nil {
			return 0, err
		}
		switch e.Op {
		case prql.TokenNot:
			if t != encoding.TypeBoolean {
				return 0, fmt.Errorf("%w: cannot apply 'not' to %v", ErrTypeMismatch, t)
			}
			return encoding.TypeBoolean, nil
		case prql.TokenMinus:
			if t != encoding.TypeInt && t != encoding.TypeDouble {
				return 0, fmt.Errorf("%w: cannot apply '-' to %v", ErrTypeMismatch, t)
			}
			return t, nil
		default:
			return 0, fmt.Errorf("unsupported unary operator %v", e.Op)
		}

	case *prql.BinaryExpr:
		return tc.checkBinary(e)

	default:
		return 0, fmt.Errorf("unsupported expression type %T", expr)
	}
}

func (tc *TypeChecker) checkBinary(e *prql.BinaryExpr) (encoding.TypeID, error) {
	// Special-case enum comparison against string literals
	if tc.isEnumEquality(e.Left, e.Right) {
		return tc.checkEnumEquality(e)
	}
	if tc.isEnumEquality(e.Right, e.Left) {
		return tc.checkEnumEquality(&prql.BinaryExpr{
			Op:    e.Op,
			Left:  e.Right,
			Right: e.Left,
		})
	}

	leftType, err := tc.CheckExpr(e.Left)
	if err != nil {
		return 0, err
	}
	rightType, err := tc.CheckExpr(e.Right)
	if err != nil {
		return 0, err
	}

	switch e.Op {
	case prql.TokenEq, prql.TokenNeq:
		if leftType != rightType {
			return 0, fmt.Errorf("%w: cannot compare %v with %v", ErrTypeMismatch, leftType, rightType)
		}
		return encoding.TypeBoolean, nil

	case prql.TokenLt, prql.TokenLte, prql.TokenGt, prql.TokenGte:
		if leftType != rightType {
			return 0, fmt.Errorf("%w: cannot compare %v with %v", ErrTypeMismatch, leftType, rightType)
		}
		// Composites do not support ordering
		if tc.cat != nil {
			if _, isComp := tc.cat.GetCompositeTypeByID(leftType); isComp {
				return 0, fmt.Errorf("%w: composite types do not support ordering", ErrTypeMismatch)
			}
		}
		return encoding.TypeBoolean, nil

	case prql.TokenAnd, prql.TokenOr:
		if leftType != encoding.TypeBoolean || rightType != encoding.TypeBoolean {
			return 0, fmt.Errorf("%w: logical operators require boolean operands", ErrTypeMismatch)
		}
		return encoding.TypeBoolean, nil

	case prql.TokenPlus, prql.TokenMinus, prql.TokenStar, prql.TokenSlash,
		prql.TokenPercent, prql.TokenIntDiv, prql.TokenPow:
		if leftType != rightType || (leftType != encoding.TypeInt && leftType != encoding.TypeDouble) {
			return 0, fmt.Errorf("%w: arithmetic requires matching numeric operands", ErrTypeMismatch)
		}
		return leftType, nil

	case prql.TokenCoalesce:
		if leftType != rightType {
			return 0, fmt.Errorf("%w: cannot coalesce %v with %v", ErrTypeMismatch, leftType, rightType)
		}
		return leftType, nil

	case prql.TokenRegex:
		if leftType != encoding.TypeVarchar || rightType != encoding.TypeVarchar {
			return 0, fmt.Errorf("%w: '~=' requires string operands", ErrTypeMismatch)
		}
		return encoding.TypeBoolean, nil

	default:
		return 0, fmt.Errorf("unsupported binary operator %v", e.Op)
	}
}

func (tc *TypeChecker) isEnumEquality(left, right prql.Expr) bool {
	id, ok := left.(*prql.IdentExpr)
	if !ok {
		return false
	}
	meta, exists := tc.cols[strings.ToLower(id.Name)]
	if !exists {
		return false
	}
	if len(meta.EnumValues) == 0 && (tc.cat == nil || !tc.isEnum(meta.TypeID)) {
		return false
	}
	_, isLit := right.(*prql.LiteralExpr)
	return isLit
}

func (tc *TypeChecker) isEnum(t encoding.TypeID) bool {
	if tc.cat == nil {
		return false
	}
	_, ok := tc.cat.GetEnumTypeByID(t)
	return ok
}

func (tc *TypeChecker) checkEnumEquality(e *prql.BinaryExpr) (encoding.TypeID, error) {
	id := e.Left.(*prql.IdentExpr)
	meta := tc.cols[strings.ToLower(id.Name)]
	lit := e.Right.(*prql.LiteralExpr)

	if lit.Type != prql.TokenString {
		return 0, fmt.Errorf("%w: cannot compare enum %s with non-string literal", ErrTypeMismatch, meta.Name)
	}

	values := meta.EnumValues
	if len(values) == 0 && tc.cat != nil {
		if et, ok := tc.cat.GetEnumTypeByID(meta.TypeID); ok {
			values = et.Values
		}
	}

	found := false
	for _, v := range values {
		if strings.EqualFold(v, lit.Value) {
			found = true
			break
		}
	}
	if !found {
		return 0, fmt.Errorf("%w: %q is not a valid label for enum %s", ErrInvalidEnumLabel, lit.Value, meta.Name)
	}

	return encoding.TypeBoolean, nil
}

// extractDottedPath flattens a nested field-access expression into a dotted
// path (e.g. "location.zip").
func extractDottedPath(fa *prql.FieldAccessExpr) string {
	var parts []string
	var curr prql.Expr = fa
	for curr != nil {
		if f, ok := curr.(*prql.FieldAccessExpr); ok {
			parts = append([]string{f.Field}, parts...)
			curr = f.Parent
		} else if id, ok := curr.(*prql.IdentExpr); ok {
			parts = append([]string{id.Name}, parts...)
			break
		} else {
			break
		}
	}
	return strings.Join(parts, ".")
}

// InferParamTypes walks an expression and infers the expected TypeID for each parameter.
func (tc *TypeChecker) InferParamTypes(expr prql.Expr, maxParam int) ([]encoding.TypeID, error) {
	inferred := make([]encoding.TypeID, maxParam)
	if err := tc.walkInferParams(expr, inferred); err != nil {
		return nil, err
	}
	return inferred, nil
}

func (tc *TypeChecker) walkInferParams(expr prql.Expr, inferred []encoding.TypeID) error {
	if expr == nil {
		return nil
	}

	bin, ok := expr.(*prql.BinaryExpr)
	if !ok {
		return nil
	}

	// Check left = param, right = typed
	if p, isParam := bin.Right.(*prql.ParamExpr); isParam {
		t, err := tc.CheckExpr(bin.Left)
		if err == nil && t != 0 {
			if err := assignParamType(inferred, p.Index, t); err != nil {
				return err
			}
		}
	} else if p, isParam := bin.Left.(*prql.ParamExpr); isParam {
		t, err := tc.CheckExpr(bin.Right)
		if err == nil && t != 0 {
			if err := assignParamType(inferred, p.Index, t); err != nil {
				return err
			}
		}
	}

	if err := tc.walkInferParams(bin.Left, inferred); err != nil {
		return err
	}
	return tc.walkInferParams(bin.Right, inferred)
}

func assignParamType(inferred []encoding.TypeID, idx int, t encoding.TypeID) error {
	if idx <= 0 || idx > len(inferred) {
		return nil
	}
	curr := inferred[idx-1]
	if curr != 0 && curr != t {
		return fmt.Errorf("%w: parameter $%d has conflicting types %v and %v", ErrTypeMismatch, idx, curr, t)
	}
	inferred[idx-1] = t
	return nil
}
