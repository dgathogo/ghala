package sema

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// TestLowerInsert_Normalization confirms that insert statements are normalized
// to a deterministic column order with missing fields populated as nil.
func TestLowerInsert_Normalization(t *testing.T) {
	stmt, err := syntax.ParseStatement(`insert users [ { name = "Alice", id = 1 }, { id = 2 } ]`)
	if err != nil {
		t.Fatalf("parse insert: %v", err)
	}

	out, err := LowerStatement(stmt, usersProvider())
	if err != nil {
		t.Fatalf("lower insert: %v", err)
	}

	ins, ok := out.(*ir.InsertStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.InsertStmt", out)
	}

	wantCols := []string{"id", "name"}
	if len(ins.Columns) != len(wantCols) {
		t.Fatalf("columns = %v, want %v", ins.Columns, wantCols)
	}
	for i, col := range wantCols {
		if ins.Columns[i] != col {
			t.Errorf("column[%d] = %q, want %q", i, ins.Columns[i], col)
		}
	}

	if len(ins.Rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(ins.Rows))
	}

	// Row 0 has both fields set
	if ins.Rows[0][0] == nil || ins.Rows[0][1] == nil {
		t.Errorf("row 0 should have both id and name set")
	}

	// Row 1 has id set and name nil (omitted)
	if ins.Rows[1][0] == nil {
		t.Errorf("row 1 id should be set")
	}
	if ins.Rows[1][1] != nil {
		t.Errorf("row 1 name should be nil for omitted field")
	}
}

// TestLowerInsert_CompositeValidation confirms strict schema validation for composite fields:
// declared composite leaves lower successfully, while undeclared composite leaves produce ErrUnknownField.
func TestLowerInsert_CompositeValidation(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr error
	}{
		{
			name:    "valid dotted composite fields",
			query:   `insert users [ { id = 1, location.city = "New York", location.zip = 10001 } ]`,
			wantErr: nil,
		},
		{
			name:    "undeclared dotted composite leaf",
			query:   `insert users [ { id = 1, location.bogus = "nowhere" } ]`,
			wantErr: ErrUnknownField,
		},
		{
			name:    "undeclared tuple composite leaf",
			query:   `insert users [ { id = 1, location = { bogus = "nowhere" } } ]`,
			wantErr: ErrUnknownField,
		},
		{
			name:    "valid tuple composite fields",
			query:   `insert users [ { id = 1, location = { city = "Boston", zip = 2101 } } ]`,
			wantErr: nil,
		},
		{
			name:    "unknown top-level column",
			query:   `insert users [ { id = 1, nonexistent = 42 } ]`,
			wantErr: ErrColumnNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := syntax.ParseStatement(tt.query)
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			_, err = LowerStatement(stmt, usersProvider())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LowerStatement err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LowerStatement unexpected err: %v", err)
			}
		})
	}
}

// TestLowerInsert_OnConflict covers the `on conflict … do nothing` clause:
// lowering sets the flag and validates the conflict target against the schema.
func TestLowerInsert_OnConflict(t *testing.T) {
	tests := []struct {
		name       string
		query      string
		wantErr    error
		wantTarget string
	}{
		{
			name:       "bare do nothing",
			query:      `insert users [ { id = 1 } ] on conflict do nothing`,
			wantTarget: "",
		},
		{
			name:       "primary key target",
			query:      `insert users [ { id = 1 } ] on conflict id do nothing`,
			wantTarget: "id",
		},
		{
			name:    "non-primary-key target",
			query:   `insert users [ { id = 1 } ] on conflict name do nothing`,
			wantErr: ErrUnimplemented,
		},
		{
			name:    "unknown target",
			query:   `insert users [ { id = 1 } ] on conflict bogus do nothing`,
			wantErr: ErrColumnNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := syntax.ParseStatement(tt.query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			out, err := LowerStatement(stmt, usersProvider())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LowerStatement err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LowerStatement: %v", err)
			}
			ins, ok := out.(*ir.InsertStmt)
			if !ok {
				t.Fatalf("statement = %T, want *ir.InsertStmt", out)
			}
			if ins.Conflict == nil || !ins.Conflict.DoNothing {
				t.Errorf("Conflict = %#v, want do nothing", ins.Conflict)
			}
			gotTarget := ""
			if len(ins.Conflict.Targets) > 0 {
				gotTarget = strings.Join(ins.Conflict.Targets[0], ".")
			}
			if gotTarget != tt.wantTarget {
				t.Errorf("Conflict target = %q, want %q", gotTarget, tt.wantTarget)
			}
		})
	}
}

// TestLowerInsert_OnConflictDoUpdate covers the `do update` clause: lowering
// resolves the assignments with `excluded.<col>` enabled and validates the
// assignment targets.
func TestLowerInsert_OnConflictDoUpdate(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr error
	}{
		{
			name:  "excluded reference",
			query: `insert users [ { id = 1, name = "a" } ] on conflict id do update { name = excluded.name }`,
		},
		{
			name:  "existing-row reference",
			query: `insert users [ { id = 1, name = "a" } ] on conflict id do update { name = name }`,
		},
		{
			name:    "unknown assignment target",
			query:   `insert users [ { id = 1 } ] on conflict id do update { bogus = 1 }`,
			wantErr: ErrColumnNotFound,
		},
		{
			name:    "excluded outside do update",
			query:   `insert users [ { id = 1, name = excluded.name } ]`,
			wantErr: ErrInvalidQualifier,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := syntax.ParseStatement(tt.query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			out, err := LowerStatement(stmt, usersProvider())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LowerStatement err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LowerStatement: %v", err)
			}
			ins, ok := out.(*ir.InsertStmt)
			if !ok {
				t.Fatalf("statement = %T, want *ir.InsertStmt", out)
			}
			if ins.Conflict == nil || ins.Conflict.DoNothing {
				t.Fatalf("Conflict = %#v, want do update", ins.Conflict)
			}
			if len(ins.Conflict.Assignments) != 1 {
				t.Fatalf("assignments = %#v, want one", ins.Conflict.Assignments)
			}
		})
	}
}

// TestLowerInsert_OnConflictDoUpdateWhere covers the optional `filter` guard on
// a `do update` clause: it lowers into Conflict.Filter, must be boolean, and may
// reference `excluded.<col>`.
func TestLowerInsert_OnConflictDoUpdateWhere(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		wantErr   error
		wantWhere bool
	}{
		{
			name:      "boolean guard",
			query:     `insert users [ { id = 1, name = "a" } ] on conflict id do update { name = excluded.name } filter name != excluded.name`,
			wantWhere: true,
		},
		{
			name:      "excluded in guard",
			query:     `insert users [ { id = 1, name = "a" } ] on conflict id do update { name = excluded.name } filter excluded.name == "b"`,
			wantWhere: true,
		},
		{
			name:    "non-boolean guard",
			query:   `insert users [ { id = 1, name = "a" } ] on conflict id do update { name = excluded.name } filter name`,
			wantErr: ErrInvalidArgument,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := syntax.ParseStatement(tt.query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			out, err := LowerStatement(stmt, usersProvider())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LowerStatement err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LowerStatement: %v", err)
			}
			ins, ok := out.(*ir.InsertStmt)
			if !ok {
				t.Fatalf("statement = %T, want *ir.InsertStmt", out)
			}
			if ins.Conflict == nil {
				t.Fatal("Conflict is nil")
			}
			if got := ins.Conflict.Filter != nil; got != tt.wantWhere {
				t.Errorf("Conflict.Filter present = %t, want %t", got, tt.wantWhere)
			}
		})
	}
}

// TestLowerInsert_OnConflictUniqueTarget covers conflict targets on a
// unique-index column: accepted, while a plain non-constraint column is not.
func TestLowerInsert_OnConflictUniqueTarget(t *testing.T) {
	provider := fakeProvider{
		"users": {
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "email", Type: ir.TypeText, Unique: true},
			{Name: "name", Type: ir.TypeText},
		},
	}
	tests := []struct {
		name    string
		query   string
		wantErr error
	}{
		{
			name:  "unique index target",
			query: `insert users [ { id = 1, email = "a@x" } ] on conflict email do nothing`,
		},
		{
			name:    "non-constraint target",
			query:   `insert users [ { id = 1, name = "a" } ] on conflict name do nothing`,
			wantErr: ErrUnimplemented,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := syntax.ParseStatement(tt.query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			_, err = LowerStatement(stmt, provider)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LowerStatement err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LowerStatement: %v", err)
			}
		})
	}
}

// TestLowerInsert_UnknownTable confirms that inserting into an unknown table returns an error.
func TestLowerInsert_UnknownTable(t *testing.T) {
	stmt, err := syntax.ParseStatement(`insert non_existent_table [ { id = 1 } ]`)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	_, err = LowerStatement(stmt, usersProvider())
	if err == nil {
		t.Fatal("expected error inserting into non-existent table, got nil")
	}
}
