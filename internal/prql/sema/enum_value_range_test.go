package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
)

// Contract: enum member values are hard-bounded to the 16-bit range the
// physical encoding reserves for them. A declaration whose member value falls
// outside [-32768, 32767] is rejected at compile time with a structured
// sentinel; boundary values are accepted.

func enumWithValue(v int64) ast.Statement {
	return &ast.CreateEnumStmt{
		Create: true,
		Name:   "grade",
		Members: []ast.EnumMember{
			{Name: "a", Value: v},
		},
	}
}

func TestEnumMemberValueRange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   int64
		wantErr error
	}{
		{"minimum allowed", -32768, nil},
		{"minimum boundary plus one", -32769, ErrEnumValueOutOfRange},
		{"below minimum", -40000, ErrEnumValueOutOfRange},
		{"maximum allowed", 32767, nil},
		{"maximum boundary plus one", 32768, ErrEnumValueOutOfRange},
		{"above maximum", 40000, ErrEnumValueOutOfRange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LowerStatement(enumWithValue(tc.value), nil)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("LowerStatement = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("LowerStatement = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
