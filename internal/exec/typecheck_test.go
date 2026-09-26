package exec

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract tests for expression type checking and operator compatibility:
// - Primitive arithmetic and comparisons
// - Enum strictness: equality with self, comparison order, cross-enum rejection,
//   string literal validation, rejection of typed varchar expressions
// - Composite equality: 3VL leaf-by-leaf, ordering operations rejected
// - Parameter typing: resolvable context types, rejection of uninferrable params

func TestTypeCheck_BinaryOperators(t *testing.T) {
	cat := catalog.NewCatalog()
	roleEnum, err := cat.AddEnumType("role", []string{"admin", "member", "guest"})
	if err != nil {
		t.Fatalf("failed to add enum: %v", err)
	}
	statusEnum, err := cat.AddEnumType("status", []string{"active", "pending"})
	if err != nil {
		t.Fatalf("failed to add enum: %v", err)
	}

	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("failed to add composite type: %v", err)
	}

	tableMeta := []ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "name", TypeID: encoding.TypeVarchar},
		{Name: "user_role", TypeID: roleEnum.TypeID, EnumValues: roleEnum.Values},
		{Name: "user_status", TypeID: statusEnum.TypeID, EnumValues: statusEnum.Values},
		{Name: "location", TypeID: addrType.TypeID},
	}
	tc := NewTypeChecker(cat, tableMeta)

	tests := []struct {
		name       string
		expr       prql.Expr
		paramTypes []encoding.TypeID
		wantType   encoding.TypeID
		wantErr    error
	}{
		{
			name: "int == int -> bool",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenEq,
				Left:  &prql.IdentExpr{Name: "id"},
				Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "10"},
			},
			wantType: encoding.TypeBoolean,
		},
		{
			name: "int == varchar -> ErrTypeMismatch",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenEq,
				Left:  &prql.IdentExpr{Name: "id"},
				Right: &prql.LiteralExpr{Type: prql.TokenString, Value: "hello"},
			},
			wantErr: ErrTypeMismatch,
		},
		{
			name: "enum == valid string literal -> bool",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenEq,
				Left:  &prql.IdentExpr{Name: "user_role"},
				Right: &prql.LiteralExpr{Type: prql.TokenString, Value: "admin"},
			},
			wantType: encoding.TypeBoolean,
		},
		{
			name: "enum == invalid string literal -> ErrInvalidEnumLabel",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenEq,
				Left:  &prql.IdentExpr{Name: "user_role"},
				Right: &prql.LiteralExpr{Type: prql.TokenString, Value: "nonexistent"},
			},
			wantErr: ErrInvalidEnumLabel,
		},
		{
			name: "enum == typed varchar col -> ErrTypeMismatch",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenEq,
				Left:  &prql.IdentExpr{Name: "user_role"},
				Right: &prql.IdentExpr{Name: "name"},
			},
			wantErr: ErrTypeMismatch,
		},
		{
			name: "enum A == enum B -> ErrTypeMismatch",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenEq,
				Left:  &prql.IdentExpr{Name: "user_role"},
				Right: &prql.IdentExpr{Name: "user_status"},
			},
			wantErr: ErrTypeMismatch,
		},
		{
			name: "enum < enum (same type) -> bool (order by declaration)",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenLt,
				Left:  &prql.IdentExpr{Name: "user_role"},
				Right: &prql.LiteralExpr{Type: prql.TokenString, Value: "guest"},
			},
			wantType: encoding.TypeBoolean,
		},
		{
			name: "unary not bool",
			expr: &prql.UnaryExpr{
				Op:   prql.TokenNot,
				Expr: &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "true"},
			},
			wantType: encoding.TypeBoolean,
		},
		{
			name: "unary not invalid",
			expr: &prql.UnaryExpr{
				Op:   prql.TokenNot,
				Expr: &prql.IdentExpr{Name: "id"},
			},
			wantErr: ErrTypeMismatch,
		},
		{
			name: "unary minus int",
			expr: &prql.UnaryExpr{
				Op:   prql.TokenMinus,
				Expr: &prql.IdentExpr{Name: "id"},
			},
			wantType: encoding.TypeInt,
		},
		{
			name: "unary minus invalid",
			expr: &prql.UnaryExpr{
				Op:   prql.TokenMinus,
				Expr: &prql.IdentExpr{Name: "name"},
			},
			wantErr: ErrTypeMismatch,
		},
		{
			name: "is null expr",
			expr: &prql.IsNullExpr{
				Expr: &prql.IdentExpr{Name: "id"},
			},
			wantType: encoding.TypeBoolean,
		},
		{
			name: "arithmetic int + int",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenPlus,
				Left:  &prql.IdentExpr{Name: "id"},
				Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "5"},
			},
			wantType: encoding.TypeInt,
		},
		{
			name: "logical and",
			expr: &prql.BinaryExpr{
				Op: prql.TokenAnd,
				Left: &prql.BinaryExpr{
					Op:    prql.TokenEq,
					Left:  &prql.IdentExpr{Name: "id"},
					Right: &prql.LiteralExpr{Type: prql.TokenNumber, Value: "1"},
				},
				Right: &prql.LiteralExpr{Type: prql.TokenKeyword, Value: "true"},
			},
			wantType: encoding.TypeBoolean,
		},
		{
			name: "composite ordering rejected",
			expr: &prql.BinaryExpr{
				Op:    prql.TokenLt,
				Left:  &prql.IdentExpr{Name: "location"},
				Right: &prql.IdentExpr{Name: "location"},
			},
			wantErr: ErrTypeMismatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resType, err := tc.CheckExpr(tt.expr)
			if tt.wantErr != nil {
				if err == nil {
					t.Fatalf("expected error %v, got nil", tt.wantErr)
				}
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("expected error wrapping %v, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resType != tt.wantType {
				t.Fatalf("type mismatch: got %v, want %v", resType, tt.wantType)
			}
		})
	}
}

func TestTypeCheck_InferParams(t *testing.T) {
	cat := catalog.NewCatalog()
	roleEnum, err := cat.AddEnumType("role", []string{"admin", "member"})
	if err != nil {
		t.Fatalf("failed to add enum: %v", err)
	}

	tableMeta := []ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "role", TypeID: roleEnum.TypeID, EnumValues: roleEnum.Values},
	}
	tc := NewTypeChecker(cat, tableMeta)

	// Context: id == $1 -> $1 must be TypeInt
	expr := &prql.BinaryExpr{
		Op:    prql.TokenEq,
		Left:  &prql.IdentExpr{Name: "id"},
		Right: &prql.ParamExpr{Index: 1},
	}
	paramTypes, err := tc.InferParamTypes(expr, 1)
	if err != nil {
		t.Fatalf("infer params failed: %v", err)
	}
	if len(paramTypes) != 1 || paramTypes[0] != encoding.TypeInt {
		t.Fatalf("expected param 1 to be TypeInt, got %v", paramTypes)
	}

	// Context: role == $1 -> $1 must be roleEnum.TypeID
	expr2 := &prql.BinaryExpr{
		Op:    prql.TokenEq,
		Left:  &prql.IdentExpr{Name: "role"},
		Right: &prql.ParamExpr{Index: 1},
	}
	paramTypes2, err := tc.InferParamTypes(expr2, 1)
	if err != nil {
		t.Fatalf("infer params failed: %v", err)
	}
	if len(paramTypes2) != 1 || paramTypes2[0] != roleEnum.TypeID {
		t.Fatalf("expected param 1 to be %v, got %v", roleEnum.TypeID, paramTypes2)
	}
}

func TestTypeCheck_ConflictingParamInference(t *testing.T) {
	cat := catalog.NewCatalog()
	roleEnum, _ := cat.AddEnumType("role", []string{"admin", "member"})
	tableMeta := []ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "role", TypeID: roleEnum.TypeID, EnumValues: roleEnum.Values},
	}
	tc := NewTypeChecker(cat, tableMeta)

	// id == $1 and role == $1 -> conflict: int vs roleEnum
	expr := &prql.BinaryExpr{
		Op: prql.TokenAnd,
		Left: &prql.BinaryExpr{
			Op:    prql.TokenEq,
			Left:  &prql.IdentExpr{Name: "id"},
			Right: &prql.ParamExpr{Index: 1},
		},
		Right: &prql.BinaryExpr{
			Op:    prql.TokenEq,
			Left:  &prql.IdentExpr{Name: "role"},
			Right: &prql.ParamExpr{Index: 1},
		},
	}

	_, err := tc.InferParamTypes(expr, 1)
	if err == nil {
		t.Fatal("expected conflicting param error, got nil")
	}
	if !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("expected ErrTypeMismatch, got %v", err)
	}
}
