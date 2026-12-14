package sema

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// enumWithMembers constructs an enum AST node with n members using valid int16 values.
func enumWithMembers(n int) *syntax.CreateEnumStmt {
	members := make([]syntax.EnumMember, n)
	for i := range members {
		val := min(int64(math.MinInt16)+int64(i), math.MaxInt16)
		members[i] = syntax.EnumMember{Name: fmt.Sprintf("m%d", i), Value: val}
	}
	return &syntax.CreateEnumStmt{Name: "Status", Members: members}
}

// TestLowerEnumMemberLimit confirms that an enum declaration with up to 65,536
// members is lowered into an ir.CreateEnumStmt, while an enum exceeding 65,536
// members is rejected with ErrEnumMemberLimit.
func TestLowerEnumMemberLimit(t *testing.T) {
	tests := []struct {
		name        string
		memberCount int
		wantErr     error
	}{
		{name: "empty enum", memberCount: 0, wantErr: nil},
		{name: "single member", memberCount: 1, wantErr: nil},
		{name: "boundary limit 65536", memberCount: MaxEnumMembers, wantErr: nil},
		{name: "over limit 65537", memberCount: MaxEnumMembers + 1, wantErr: ErrEnumMemberLimit},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt := enumWithMembers(tt.memberCount)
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
