package sema

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
)

// enumWithMembers constructs an enum AST node with n members.
func enumWithMembers(n int, create bool) *ast.CreateEnumStmt {
	members := make([]ast.EnumMember, n)
	for i := range members {
		members[i] = ast.EnumMember{Name: fmt.Sprintf("m%d", i), Value: int64(i)}
	}
	return &ast.CreateEnumStmt{Name: "Status", Members: members, Create: create}
}

// TestLowerEnumMemberLimit confirms that an enum declaration with up to 1,000
// members is lowered into an ir.CreateEnumStmt, while an enum exceeding 1,000
// members is rejected with ErrEnumMemberLimit.
func TestLowerEnumMemberLimit(t *testing.T) {
	tests := []struct {
		name        string
		memberCount int
		wantErr     error
	}{
		{name: "empty enum", memberCount: 0, wantErr: nil},
		{name: "single member", memberCount: 1, wantErr: nil},
		{name: "boundary limit 1000", memberCount: 1000, wantErr: nil},
		{name: "over limit 1001", memberCount: 1001, wantErr: ErrEnumMemberLimit},
		{name: "excessive 2000", memberCount: 2000, wantErr: ErrEnumMemberLimit},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt := enumWithMembers(tt.memberCount, true)
			out, err := LowerStatement(stmt, usersProvider())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LowerStatement got err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LowerStatement unexpected err: %v", err)
			}
			enumStmt, ok := out.(*ir.CreateEnumStmt)
			if !ok {
				t.Fatalf("LowerStatement returned %T, want *ir.CreateEnumStmt", out)
			}
			if len(enumStmt.Members) != tt.memberCount {
				t.Errorf("got %d members, want %d", len(enumStmt.Members), tt.memberCount)
			}
		})
	}
}

// TestLowerBareEnumRejected confirms that a bare enum declaration (without the
// create keyword) is rejected at the lowering seam with ErrUnimplemented.
func TestLowerBareEnumRejected(t *testing.T) {
	stmt := enumWithMembers(3, false)
	_, err := LowerStatement(stmt, usersProvider())
	if !errors.Is(err, ErrUnimplemented) {
		t.Fatalf("LowerStatement got err = %v, want ErrUnimplemented", err)
	}
}
