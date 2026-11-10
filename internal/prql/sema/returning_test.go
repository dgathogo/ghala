package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// TestLowerReturning covers lowering the `returning` projection on insert,
// update, and delete: bare columns infer their name, aliases are kept, and an
// unknown column is rejected.
func TestLowerReturning(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		wantNames []string
		wantErr   error
	}{
		{
			name:      "insert bare columns",
			query:     `insert users [ { id = 1, name = "a" } ] returning { id, name }`,
			wantNames: []string{"id", "name"},
		},
		{
			name:      "insert aliased expression",
			query:     `insert users [ { id = 1, name = "a" } ] returning { id, upper = text.upper(name) }`,
			wantNames: []string{"id", "upper"},
		},
		{
			name:      "update",
			query:     `from users | filter id == 1 | update { name = "b" } returning { id }`,
			wantNames: []string{"id"},
		},
		{
			name:      "delete",
			query:     `from users | filter id == 1 | delete returning { id, name }`,
			wantNames: []string{"id", "name"},
		},
		{
			name:    "unknown column",
			query:   `insert users [ { id = 1 } ] returning { bogus }`,
			wantErr: ErrColumnNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := parser.ParseStatement(tt.query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			out, err := LowerStatement(stmt, usersProvider())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			names := returningNames(t, out)
			if len(names) != len(tt.wantNames) {
				t.Fatalf("returning names = %v, want %v", names, tt.wantNames)
			}
			for i, n := range tt.wantNames {
				if names[i] != n {
					t.Errorf("returning[%d] = %q, want %q", i, names[i], n)
				}
			}
		})
	}
}

func returningNames(t *testing.T, stmt ir.Statement) []string {
	t.Helper()
	var assigns []ir.Assignment
	switch s := stmt.(type) {
	case *ir.InsertStmt:
		assigns = s.Returning
	case *ir.UpdateStmt:
		assigns = s.Returning
	case *ir.DeleteStmt:
		assigns = s.Returning
	default:
		t.Fatalf("statement = %T, want a DML statement", stmt)
	}
	names := make([]string, len(assigns))
	for i, a := range assigns {
		names[i] = a.Name
	}
	return names
}
