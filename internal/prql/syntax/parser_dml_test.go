package syntax

import (
	"errors"
	"testing"
)

// Tests Extended DML: insert, pipeline update, pipeline delete

func TestParseInsertSingleRow(t *testing.T) {
	input := `insert users [ { id = $1, name = "Alice", role = "admin" } ]`
	stmt, err := ParseDML(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("expected *ast.InsertStmt, got %T", stmt)
	}

	if ins.Table != "users" {
		t.Errorf("got table %q, want 'users'", ins.Table)
	}
	if len(ins.Rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(ins.Rows))
	}

	fields := make(map[string]Expr, len(ins.Rows[0].OrderedFields))
	for _, f := range ins.Rows[0].OrderedFields {
		fields[f.Name] = f.Value
	}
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
  { id = 1, name = "Alice" },
  { id = 2, name = "Bob" }
]
`
	stmt, err := ParseDML(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("expected *ast.InsertStmt, got %T", stmt)
	}

	if len(ins.Rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(ins.Rows))
	}
	if ins.Rows[0].OrderedFields[1].Value.(*LiteralExpr).Value != "Alice" {
		t.Errorf("row 0 name mismatch: %v", ins.Rows[0].OrderedFields[1].Value)
	}
	if ins.Rows[1].OrderedFields[1].Value.(*LiteralExpr).Value != "Bob" {
		t.Errorf("row 1 name mismatch: %v", ins.Rows[1].OrderedFields[1].Value)
	}
}

// TestParseInsertTakesRelationLiteral locks in the decision that `insert`'s row
// list is a PRQL relation literal: an array of row tuples, written exactly as
// the rows of `from [ … ]`. A field is separated from its value by `=`.
func TestParseInsertTakesRelationLiteral(t *testing.T) {
	const rows = `{ id = 1, name = "Alice" }, { id = 2, name = "Bob" }`

	stmt, err := ParseDML("insert users [ " + rows + " ]")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("expected *ast.InsertStmt, got %T", stmt)
	}
	if ins.Table != "users" || len(ins.Rows) != 2 {
		t.Fatalf("got %#v, want two rows into users", ins)
	}
	if got := ins.Rows[1].OrderedFields[1].Value.(*LiteralExpr).Value; got != "Bob" {
		t.Errorf("row 1 name = %q, want Bob", got)
	}

	// The same row syntax is a relation literal in `from`.
	pipe, err := ParsePipeline("from [ " + rows + " ]")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	arr, ok := fromArg(t, pipe).Value.(*ArrayExpr)
	if !ok || len(arr.Items) != len(ins.Rows) {
		t.Fatalf(
			"from arg = %#v, want a relation literal with %d rows",
			fromArg(t, pipe).Value,
			len(ins.Rows),
		)
	}
}

// TestParseInsertOnConflictDoNothing covers the `on conflict [<target>] do
// nothing` clause: a bare clause, a targeted clause, and the absence of a
// clause on a plain insert.
func TestParseInsertFromPipeline(t *testing.T) {
	stmt, err := ParseStatement(`from stations | filter country == "US" | select { id, name } | insert favorites`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.InsertStmt", stmt)
	}
	if ins.Table != "favorites" {
		t.Errorf("table = %q, want favorites", ins.Table)
	}
	if ins.Source == nil {
		t.Fatal("Source is nil")
	}
	if len(ins.Rows) != 0 {
		t.Errorf("Rows = %d, want 0", len(ins.Rows))
	}

	// A conflict clause still parses after the target.
	withConflict, err := ParseStatement(`from src | insert dst on conflict do nothing`)
	if err != nil {
		t.Fatalf("parse with conflict: %v", err)
	}
	if c := withConflict.(*InsertStmt).Conflict; c == nil || c.Action != "nothing" {
		t.Errorf("conflict = %+v, want do nothing", c)
	}
}

func TestParseInsertOnConflictDoNothing(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantTarget string
	}{
		{"bare", `insert users [ { id = 1 } ] on conflict do nothing`, ""},
		{"targeted", `insert users [ { id = 1 } ] on conflict id do nothing`, "id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt, err := ParseStatement(tt.input)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			ins, ok := stmt.(*InsertStmt)
			if !ok {
				t.Fatalf("got %T, want *ast.InsertStmt", stmt)
			}
			if ins.Conflict == nil {
				t.Fatal("expected a conflict clause, got nil")
			}
			target := ""
			if len(ins.Conflict.Targets) > 0 && len(ins.Conflict.Targets[0]) > 0 {
				target = ins.Conflict.Targets[0][0].Name
			}
			if target != tt.wantTarget {
				t.Errorf("target = %q, want %q", target, tt.wantTarget)
			}
		})
	}

	// A plain insert carries no conflict clause.
	stmt, err := ParseStatement(`insert users [ { id = 1 } ]`)
	if err != nil {
		t.Fatalf("parse plain insert: %v", err)
	}
	if ins := stmt.(*InsertStmt); ins.Conflict != nil {
		t.Errorf("plain insert has conflict clause %#v, want nil", ins.Conflict)
	}
}

// TestParseInsertOnConflictDoUpdate covers the `on conflict [<target>] do
// update { … }` clause and its assignments.
func TestParseInsertOnConflictDoUpdate(t *testing.T) {
	stmt, err := ParseStatement(
		`insert settings [ { key = $1, value = $2 } ] on conflict key do update { value = excluded.value }`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.InsertStmt", stmt)
	}
	if ins.Conflict == nil {
		t.Fatal("expected a conflict clause, got nil")
	}
	if ins.Conflict.Action != "update" {
		t.Errorf("action = %q, want update", ins.Conflict.Action)
	}
	if len(ins.Conflict.Targets) != 1 || len(ins.Conflict.Targets[0]) != 1 || ins.Conflict.Targets[0][0].Name != "key" {
		t.Errorf("targets = %#v, want [[key]]", ins.Conflict.Targets)
	}
	if len(ins.Conflict.Assignments) != 1 || ins.Conflict.Assignments[0].Name != "value" {
		t.Fatalf("assignments = %#v, want one assignment to value", ins.Conflict.Assignments)
	}
}

// TestParseInsertOnConflictDoUpdateFilter covers the optional `filter` guard on a
// `do update` clause: it parses into Conflict.Filter, and a `do update` without
// one leaves it nil.
func TestParseInsertOnConflictDoUpdateFilter(t *testing.T) {
	stmt, err := ParseStatement(
		`insert settings [ { key = $1, value = $2 } ] on conflict key do update { value = excluded.value } filter value != excluded.value`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ins, ok := stmt.(*InsertStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.InsertStmt", stmt)
	}
	if ins.Conflict == nil || ins.Conflict.Filter == nil {
		t.Fatalf("Conflict = %#v, want a filter predicate", ins.Conflict)
	}

	// A `do update` without a filter leaves it nil.
	plain, err := ParseStatement(
		`insert settings [ { key = $1, value = $2 } ] on conflict key do update { value = excluded.value }`,
	)
	if err != nil {
		t.Fatalf("parse plain: %v", err)
	}
	if w := plain.(*InsertStmt).Conflict.Filter; w != nil {
		t.Errorf("Conflict.Filter = %v, want nil", w)
	}
}

// TestParseInsertOnConflictErrors covers malformed `on conflict` clauses.
func TestParseInsertOnConflictErrors(t *testing.T) {
	inputs := []string{
		`insert users [ { id = 1 } ] on`,
		`insert users [ { id = 1 } ] on conflict`,
		`insert users [ { id = 1 } ] on conflict id`,
		`insert users [ { id = 1 } ] on conflict id do`,
		`insert users [ { id = 1 } ] on conflict id do bogus`,
		`insert users [ { id = 1 } ] on conflict id do update`,
		`insert users [ { id = 1 } ] on conflict id do update { id = 1 } filter`,
		`insert users [ { id = 1 } ] on conflict id do update { id = 1 } where id > 0`,
	}
	for _, input := range inputs {
		if _, err := ParseStatement(input); err == nil {
			t.Errorf("expected error for %q, got nil", input)
		}
	}
}

// TestParseReturning covers the optional `| returning { … }` clause on insert,
// update, and delete: bare columns and aliased expressions, and the absence of
// the clause.
func TestParseReturning(t *testing.T) {
	t.Run("insert bare and aliased", func(t *testing.T) {
		stmt, err := ParseStatement(
			`insert users [ { id = 1, name = "a" } ] | returning { id, upper = text.upper(name) }`,
		)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		ins, ok := stmt.(*InsertStmt)
		if !ok {
			t.Fatalf("got %T, want *ast.InsertStmt", stmt)
		}
		if len(ins.Returning) != 2 {
			t.Fatalf("returning = %#v, want 2", ins.Returning)
		}
		if ins.Returning[0].Name != "" {
			t.Errorf("returning[0].Name = %q, want empty (bare)", ins.Returning[0].Name)
		}
		if ins.Returning[1].Name != "upper" {
			t.Errorf("returning[1].Name = %q, want upper", ins.Returning[1].Name)
		}
	})

	t.Run("update", func(t *testing.T) {
		stmt, err := ParseStatement(
			`from users | filter id == 1 | update { name = "b" } | returning { id, name }`,
		)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		upd, ok := stmt.(*UpdateStmt)
		if !ok {
			t.Fatalf("got %T, want *ast.UpdateStmt", stmt)
		}
		if len(upd.Returning) != 2 {
			t.Fatalf("returning = %#v, want 2", upd.Returning)
		}
	})

	t.Run("delete", func(t *testing.T) {
		stmt, err := ParseStatement(`from users | filter id == 1 | delete | returning { id }`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		del, ok := stmt.(*DeleteStmt)
		if !ok {
			t.Fatalf("got %T, want *ast.DeleteStmt", stmt)
		}
		if len(del.Returning) != 1 {
			t.Fatalf("returning = %#v, want 1", del.Returning)
		}
	})

	t.Run("absent", func(t *testing.T) {
		stmt, err := ParseStatement(`insert users [ { id = 1 } ]`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if ins := stmt.(*InsertStmt); ins.Returning != nil {
			t.Errorf("returning = %#v, want nil", ins.Returning)
		}
	})
}

// TestParseReturningErrors covers malformed `returning` clauses.
func TestParseReturningErrors(t *testing.T) {
	inputs := []string{
		`insert users [ { id = 1 } ] | returning`,
		`insert users [ { id = 1 } ] | returning {`,
		`insert users [ { id = 1 } ] | returning { }`,
		`insert users [ { id = 1 } ] | returning { id`,
		`insert users [ { id = 1 } ] returning { id }`,
		`from users | delete | returning`,
		`from users | delete returning { id }`,
	}
	for _, input := range inputs {
		if _, err := ParseStatement(input); err == nil {
			t.Errorf("expected error for %q, got nil", input)
		}
	}
}

func TestParseUpdatePipeline(t *testing.T) {
	input := `from users | filter id == $1 | update { status = "inactive", updated_at = @2026-09-15 }`
	stmt, err := ParseDML(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	upd, ok := stmt.(*UpdateStmt)
	if !ok {
		t.Fatalf("expected *ast.UpdateStmt, got %T", stmt)
	}

	if sourceName(t, &upd.Source) != "users" {
		t.Errorf("got source table %q, want 'users'", sourceName(t, &upd.Source))
	}
	if !upd.Source.HasTransforms() {
		t.Fatal("expected a filter transform in source")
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
		t.Fatalf("expected *ast.DeleteStmt, got %T", stmt)
	}

	if sourceName(t, &del.Source) != "users" {
		t.Errorf("got source table %q, want 'users'", sourceName(t, &del.Source))
	}
	if !del.Source.HasTransforms() {
		t.Fatal("expected a filter transform in source")
	}

	// Without filter (delete whole table)
	input2 := `from users | delete`
	stmt2, err := ParseDML(input2)
	if err != nil {
		t.Fatalf("unexpected error on unconditional delete: %v", err)
	}
	del2, ok := stmt2.(*DeleteStmt)
	if !ok || del2.Source.HasTransforms() {
		t.Fatalf("expected delete without transforms, got %v", stmt2)
	}
}

func TestParseStatementUnified(t *testing.T) {
	stmt, err := ParseStatement("create table users { id = int64 }")
	if err != nil || stmt == nil {
		t.Fatalf("expected DDL stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*CreateTableStmt); !ok {
		t.Errorf("expected *ast.CreateTableStmt, got %T", stmt)
	}

	stmt, err = ParseStatement(`insert users [ { id = 1 } ]`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Insert stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*InsertStmt); !ok {
		t.Errorf("expected *ast.InsertStmt, got %T", stmt)
	}

	stmt, err = ParseStatement(`from users | filter id == 1 | update { status = "active" }`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Update stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*UpdateStmt); !ok {
		t.Errorf("expected *ast.UpdateStmt, got %T", stmt)
	}

	stmt, err = ParseStatement(`from users | filter id == 1 | delete`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Delete stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*DeleteStmt); !ok {
		t.Errorf("expected *ast.DeleteStmt, got %T", stmt)
	}

	stmt, err = ParseStatement(`from users | select { id } | take 5`)
	if err != nil || stmt == nil {
		t.Fatalf("expected Pipeline stmt, got %v, err: %v", stmt, err)
	}
	if _, ok := stmt.(*PipelineStmt); !ok {
		t.Errorf("expected *ast.PipelineStmt, got %T", stmt)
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

// TestParseStatementsMultipleDML locks in that ParseStatements parses a sequence
// of DML statements: a pipeline `update`/`delete` ends at the line break, so the
// next statement is parsed rather than reported as trailing input.
func TestParseStatementsMultipleDML(t *testing.T) {
	input := `from users | filter id == 1 | update { status = "active" }
from users | filter id == 2 | delete
insert users [ { id = 3 } ]`
	stmts, err := ParseStatements(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("got %d statements, want 3", len(stmts))
	}
	if _, ok := stmts[0].(*UpdateStmt); !ok {
		t.Errorf("statement 0 = %T, want *ast.UpdateStmt", stmts[0])
	}
	if _, ok := stmts[1].(*DeleteStmt); !ok {
		t.Errorf("statement 1 = %T, want *ast.DeleteStmt", stmts[1])
	}
	if _, ok := stmts[2].(*InsertStmt); !ok {
		t.Errorf("statement 2 = %T, want *ast.InsertStmt", stmts[2])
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
					t.Fatalf("expected *ast.CheckpointStmt, got %T", stmt)
				}
				if cp.Pos().Line != 1 {
					t.Errorf("unexpected position line: %d", cp.Pos().Line)
				}
			},
		},
		{
			name:  "backup to",
			input: `backup to "snapshots/backup.ghala"`,
			validate: func(t *testing.T, stmt Statement) {
				bk, ok := stmt.(*BackupStmt)
				if !ok {
					t.Fatalf("expected *ast.BackupStmt, got %T", stmt)
				}
				if bk.Path != "snapshots/backup.ghala" {
					t.Errorf("expected path 'snapshots/backup.ghala', got %q", bk.Path)
				}
			},
		},
		{
			name:  "vacuum",
			input: "vacuum",
			validate: func(t *testing.T, stmt Statement) {
				if _, ok := stmt.(*VacuumStmt); !ok {
					t.Fatalf("expected *ast.VacuumStmt, got %T", stmt)
				}
			},
		},
		{
			name:  "begin",
			input: "begin",
			validate: func(t *testing.T, stmt Statement) {
				if _, ok := stmt.(*BeginStmt); !ok {
					t.Fatalf("expected *ast.BeginStmt, got %T", stmt)
				}
			},
		},
		{
			name:  "commit",
			input: "commit",
			validate: func(t *testing.T, stmt Statement) {
				if _, ok := stmt.(*CommitStmt); !ok {
					t.Fatalf("expected *ast.CommitStmt, got %T", stmt)
				}
			},
		},
		{
			name:  "rollback",
			input: "rollback",
			validate: func(t *testing.T, stmt Statement) {
				if _, ok := stmt.(*RollbackStmt); !ok {
					t.Fatalf("expected *ast.RollbackStmt, got %T", stmt)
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

// TestParseStatements_SeparatorOnlyInput verifies that statement terminators
// (`;` and newlines) and comments are skipped at top-level boundaries, while
// stray pipe tokens are rejected by every top-level parser entry point.
func TestParseStatements_SeparatorOnlyInput(t *testing.T) {
	for _, input := range []string{"", "   ", "\n\n", "# just a comment", ";", ";\n;"} {
		stmts, err := ParseStatements(input)
		if err != nil {
			t.Errorf("ParseStatements(%q) unexpected error: %v", input, err)
		}
		if len(stmts) != 0 {
			t.Errorf("ParseStatements(%q) expected 0 statements, got %d", input, len(stmts))
		}
	}

	// Non-terminator tokens (including stray pipes and "||", which lexes as
	// TokenOr) must be rejected, not silently dropped.
	for _, input := range []string{
		"|", "| ; |", "\n|\n", "||", "| )", "begin\n|", "| from t", "from t; |; from u",
		"from t |", "from t\n|", "from t |; from u", "explain | from t",
		"create table t { id = int } |", "insert t [{ id = 1 }] |",
	} {
		if _, err := ParseStatements(input); err == nil {
			t.Errorf("ParseStatements(%q) expected error for stray token, got nil", input)
		}
	}

	// Valid trailing terminators after statements are tolerated.
	for _, input := range []string{"begin\n;", "begin\n\n"} {
		stmts, err := ParseStatements(input)
		if err != nil {
			t.Errorf("ParseStatements(%q) unexpected error: %v", input, err)
		}
		if len(stmts) != 1 {
			t.Errorf("ParseStatements(%q) expected 1 statement, got %d", input, len(stmts))
		}
	}

	for _, tc := range []struct {
		name  string
		input string
		parse func(string) error
	}{
		{"ParseStatement leading pipe", "| from t", func(s string) error { _, err := ParseStatement(s); return err }},
		{"ParseStatement trailing pipe", "from t |;", func(s string) error { _, err := ParseStatement(s); return err }},
		{"ParsePipeline leading pipe", "| from t", func(s string) error { _, err := ParsePipeline(s); return err }},
		{"ParsePipeline trailing pipe", "from t |", func(s string) error { _, err := ParsePipeline(s); return err }},
		{"ParseDDL leading pipe", "| create table t { id = int }", func(s string) error { _, err := ParseDDL(s); return err }},
		{"ParseDDL view leading pipe", "create view v = (| from t)", func(s string) error { _, err := ParseDDL(s); return err }},
		{"ParseDDL view trailing pipe", "create view v = (from t |)", func(s string) error { _, err := ParseDDL(s); return err }},
		{"ParseDML leading pipe", "| insert t [{ id = 1 }]", func(s string) error { _, err := ParseDML(s); return err }},
		{"ParseDML trailing pipe", "from t |", func(s string) error { _, err := ParseDML(s); return err }},
	} {
		if err := tc.parse(tc.input); err == nil {
			t.Errorf("%s(%q) expected error for stray pipe, got nil", tc.name, tc.input)
		}
	}
}
