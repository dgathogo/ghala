package prql

import (
	"errors"
	"testing"
)

// Tests Extended DML: insert, pipeline update, pipeline delete

func TestParseInsertSingleRow(t *testing.T) {
	input := `insert users [ { id: $1, name: "Alice", role: "admin" } ]`
	stmt, err := ParseDML(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("expected *InsertStmt, got %T", stmt)
	}

	if ins.Table != "users" {
		t.Errorf("got table %q, want 'users'", ins.Table)
	}
	if len(ins.Rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(ins.Rows))
	}

	fields := ins.Rows[0].Fields
	if len(fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(fields))
	}
	if _, ok := fields["id"].(*ParamExpr); !ok {
		t.Errorf("expected param for id, got %T", fields["id"])
	}
	nameLit, ok := fields["name"].(*LiteralExpr)
	if !ok || nameLit.Value != "Alice" {
		t.Errorf("expected string 'Alice' for name, got %v", fields["name"])
	}
}

func TestParseInsertMultipleRows(t *testing.T) {
	input := `
insert users [
  { id: 1, name: "Alice" },
  { id: 2, name: "Bob" }
]
`
	stmt, err := ParseDML(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("expected *InsertStmt, got %T", stmt)
	}

	if len(ins.Rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(ins.Rows))
	}
	if ins.Rows[0].Fields["name"].(*LiteralExpr).Value != "Alice" {
		t.Errorf("row 0 name mismatch: %v", ins.Rows[0].Fields["name"])
	}
	if ins.Rows[1].Fields["name"].(*LiteralExpr).Value != "Bob" {
		t.Errorf("row 1 name mismatch: %v", ins.Rows[1].Fields["name"])
	}
}

func TestParseUpdatePipeline(t *testing.T) {
	input := `from users | filter id == $1 | update { status: "inactive", updated_at: @2026-09-15 }`
	stmt, err := ParseDML(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	upd, ok := stmt.(*UpdateStmt)
	if !ok {
		t.Fatalf("expected *UpdateStmt, got %T", stmt)
	}

	if upd.Source.Source != "users" {
		t.Errorf("got source table %q, want 'users'", upd.Source.Source)
	}
	if len(upd.Source.Transforms) != 1 {
		t.Fatalf("expected 1 filter transform in source, got %d", len(upd.Source.Transforms))
	}
	if len(upd.Assignments) != 2 {
		t.Fatalf("expected 2 assignments, got %d", len(upd.Assignments))
	}
	if upd.Assignments[0].Name != "status" || upd.Assignments[1].Name != "updated_at" {
		t.Errorf("assignments mismatch: %v", upd.Assignments)
	}
}

func TestParseDeletePipeline(t *testing.T) {
	// With filter
	input := `from users | filter id == $1 | delete`
	stmt, err := ParseDML(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	del, ok := stmt.(*DeleteStmt)
	if !ok {
		t.Fatalf("expected *DeleteStmt, got %T", stmt)
	}

	if del.Source.Source != "users" {
		t.Errorf("got source table %q, want 'users'", del.Source.Source)
	}
	if len(del.Source.Transforms) != 1 {
		t.Fatalf("expected 1 filter transform in source, got %d", len(del.Source.Transforms))
	}

	// Without filter (delete whole table)
	input2 := `from users | delete`
	stmt2, err := ParseDML(input2)
	if err != nil {
		t.Fatalf("unexpected error on unconditional delete: %v", err)
	}
	del2, ok := stmt2.(*DeleteStmt)
	if !ok || len(del2.Source.Transforms) != 0 {
		t.Fatalf("expected delete without transforms, got %v", stmt2)
	}
}

func TestParseStatementUnified(t *testing.T) {
	// DDL
	stmt, err := ParseStatement("create table users [ id: int64 ]")
	if err != nil || stmt == nil {
		t.Fatalf("expected DDL stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*CreateTableStmt); !ok {
		t.Errorf("expected *CreateTableStmt, got %T", stmt)
	}

	// Insert
	stmt, err = ParseStatement(`insert users [ { id: 1 } ]`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Insert stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*InsertStmt); !ok {
		t.Errorf("expected *InsertStmt, got %T", stmt)
	}

	// Update
	stmt, err = ParseStatement(`from users | filter id == 1 | update { status: "active" }`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Update stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*UpdateStmt); !ok {
		t.Errorf("expected *UpdateStmt, got %T", stmt)
	}

	// Delete
	stmt, err = ParseStatement(`from users | filter id == 1 | delete`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Delete stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*DeleteStmt); !ok {
		t.Errorf("expected *DeleteStmt, got %T", stmt)
	}

	// Query
	stmt, err = ParseStatement(`from users | select { id } | take 5`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Pipeline stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*PipelineStmt); !ok {
		t.Errorf("expected *PipelineStmt, got %T", stmt)
	}
}

func TestParseDMLErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"insert missing table", "insert"},
		{"insert missing bracket", "insert users"},
		{"insert unclosed bracket", "insert users [ { id: 1 }"},
		{"insert missing row braces", "insert users [ id: 1 ]"},
		{"insert missing colon in field", "insert users [ { id 1 } ]"},
		{"update missing assignments", "from users | update"},
		{"update unclosed braces", "from users | update { status: 1"},
		{"delete with unexpected trailing token", "from users | delete extra"},
		{"unknown statement", "foo bar baz"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseStatement(tt.input)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tt.input)
			}
			if _, ok := errors.AsType[*ParseError](err); !ok {
				t.Logf("returned error: %v", err)
			}
		})
	}
}

func TestParseAdminStatements(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		validate func(t *testing.T, stmt Statement)
	}{
		{
			name:  "checkpoint",
			input: "checkpoint",
			validate: func(t *testing.T, stmt Statement) {
				cp, ok := stmt.(*CheckpointStmt)
				if !ok {
					t.Fatalf("expected *CheckpointStmt, got %T", stmt)
				}
				if cp.Pos().Line != 1 {
					t.Errorf("unexpected position line: %d", cp.Pos().Line)
				}
			},
		},
		{
			name:  "flush indexes",
			input: "flush indexes",
			validate: func(t *testing.T, stmt Statement) {
				fl, ok := stmt.(*FlushStmt)
				if !ok {
					t.Fatalf("expected *FlushStmt, got %T", stmt)
				}
				if fl.Target != "indexes" {
					t.Errorf("expected target 'indexes', got %q", fl.Target)
				}
			},
		},
		{
			name:  "flush",
			input: "flush",
			validate: func(t *testing.T, stmt Statement) {
				fl, ok := stmt.(*FlushStmt)
				if !ok {
					t.Fatalf("expected *FlushStmt, got %T", stmt)
				}
				if fl.Target != "" {
					t.Errorf("expected empty target, got %q", fl.Target)
				}
			},
		},
		{
			name:  "begin",
			input: "begin",
			validate: func(t *testing.T, stmt Statement) {
				if _, ok := stmt.(*BeginStmt); !ok {
					t.Fatalf("expected *BeginStmt, got %T", stmt)
				}
			},
		},
		{
			name:  "commit",
			input: "commit",
			validate: func(t *testing.T, stmt Statement) {
				if _, ok := stmt.(*CommitStmt); !ok {
					t.Fatalf("expected *CommitStmt, got %T", stmt)
				}
			},
		},
		{
			name:  "rollback",
			input: "rollback",
			validate: func(t *testing.T, stmt Statement) {
				if _, ok := stmt.(*RollbackStmt); !ok {
					t.Fatalf("expected *RollbackStmt, got %T", stmt)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := ParseStatement(tt.input)
			if err != nil {
				t.Fatalf("failed to parse %q: %v", tt.input, err)
			}
			tt.validate(t, stmt)
		})
	}
}

// TestParseStatements_SeparatorOnlyInput locks in the fuzz-calibrated contract:
// input whose tokens are all separators (pipes/newlines) or comments parses to
// zero statements with nil error, and trailing separators after valid statements
// are tolerated. Non-separator tokens must always parse or error — never drop.
func TestParseStatements_SeparatorOnlyInput(t *testing.T) {
	// Separator-only and comment-only inputs legitimately yield zero statements.
	// Note "||" is a single TokenOr (logical OR), not two pipes, so it is NOT a
	// separator — it belongs in the rejected list below.
	for _, input := range []string{"", "   ", "\n\n", "# just a comment", "|", "| | |", "\n|\n"} {
		stmts, err := ParseStatements(input)
		if err != nil {
			t.Errorf("ParseStatements(%q) unexpected error: %v", input, err)
		}
		if len(stmts) != 0 {
			t.Errorf("ParseStatements(%q) expected 0 statements, got %d", input, len(stmts))
		}
	}

	// Non-separator tokens must be rejected, not silently dropped.
	for _, input := range []string{"||", "| garbage"} {
		if _, err := ParseStatements(input); err == nil {
			t.Errorf("ParseStatements(%q) expected error for non-separator token, got nil", input)
		}
	}

	// Trailing separators after valid statements are tolerated.
	stmts, err := ParseStatements("begin\n|")
	if err != nil {
		t.Errorf("ParseStatements with trailing separator unexpected error: %v", err)
	}
	if len(stmts) != 1 {
		t.Errorf("expected 1 statement, got %d", len(stmts))
	}
}
