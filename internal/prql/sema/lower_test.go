package sema

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/parser"
	"ghala.dev/internal/prql/token"
)

// Contract tests for the backend gate. The parser accepts the full PRQL
// grammar; sema is where capability is decided. Every statement and expression
// the engine cannot execute must be reported as unimplemented, and the
// implemented subset must lower to resolved IR.

func lower(t *testing.T, input string) ir.Statement {
	t.Helper()
	stmt, err := parser.ParseStatement(input)
	if err != nil {
		t.Fatalf("parse %q: %v", input, err)
	}
	out, err := LowerStatement(stmt, usersProvider())
	if err != nil {
		t.Fatalf("lower %q: %v", input, err)
	}
	return out
}

func TestLowerStatementPipeline(t *testing.T) {
	out, ok := lower(t, `from users | take 5`).(*ir.PipelineStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.PipelineStmt", out)
	}
	if out.Pipeline.Source != "users" || len(out.Pipeline.Transforms) != 1 {
		t.Fatalf("pipeline = %#v, want `from users | take 5`", out.Pipeline)
	}
}

func TestLowerStatementCreateType(t *testing.T) {
	out, ok := lower(t, `create type Address = { street = text, zip = int }`).(*ir.CreateTypeStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateTypeStmt", out)
	}
	if out.Name != "address" {
		t.Errorf("name = %q, want address", out.Name)
	}
	if len(out.Fields) != 2 || out.Fields[0].Name != "street" || out.Fields[0].Type != ir.TypeText {
		t.Fatalf("fields = %#v, want street: text", out.Fields)
	}
	if out.Fields[1].Name != "zip" || out.Fields[1].Type != ir.TypeInt {
		t.Fatalf("field 1 = %#v, want zip: int", out.Fields[1])
	}
}

func TestLowerStatementCreateEnum(t *testing.T) {
	out, ok := lower(t, `create enum UserRole { admin = 0, member = 1 }`).(*ir.CreateEnumStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateEnumStmt", out)
	}
	if out.Name != "userrole" || len(out.Members) != 2 {
		t.Fatalf("enum = %#v, want userrole with 2 members", out)
	}
	if out.Members[1].Name != "member" || out.Members[1].Value != 1 {
		t.Errorf("member 1 = %#v, want member = 1", out.Members[1])
	}
}

func TestLowerStatementCreateTable(t *testing.T) {
	out, ok := lower(t, `create table users { id = int primary_key, name = text not_null }`).(*ir.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateTableStmt", out)
	}
	if out.Name != "users" || len(out.Columns) != 2 {
		t.Fatalf("table = %#v, want users with 2 columns", out)
	}
	if !out.Columns[0].PrimaryKey || out.Columns[0].Type != ir.TypeInt {
		t.Errorf("column 0 = %#v, want id int primary_key", out.Columns[0])
	}
	if !out.Columns[1].NotNull || out.Columns[1].Type != ir.TypeText {
		t.Errorf("column 1 = %#v, want name text not_null", out.Columns[1])
	}
}

// TestLowerCreateTableAutoIncrement covers the autoincrement attribute: it
// lowers on an int primary key and is rejected otherwise.
func TestLowerCreateTableAutoIncrement(t *testing.T) {
	out, ok := lower(
		t,
		`create table playlists { id = int primary_key autoincrement, name = text }`,
	).(*ir.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateTableStmt", out)
	}
	if !out.Columns[0].AutoIncrement {
		t.Errorf("column 0 = %#v, want autoincrement", out.Columns[0])
	}

	for _, query := range []string{
		`create table playlists { id = int autoincrement }`,
		`create table playlists { id = text primary_key autoincrement }`,
	} {
		stmt, err := parser.ParseStatement(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := LowerStatement(stmt, usersProvider()); err == nil {
			t.Errorf("lower %q: expected error, got nil", query)
		}
	}
}

// TestLowerCreateTableDefault covers the `default` attribute: a literal or
// `date.now` lowers to a resolved expression, and a column reference is
// rejected because a default is a constant.
func TestLowerCreateTableDefault(t *testing.T) {
	out, ok := lower(t, `create table favorites {
		stationuuid = text primary_key,
		added_at = timestamp default date.now,
		reason = text default '',
		count = int default 0
	}`).(*ir.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateTableStmt", out)
	}
	if out.Columns[0].Default != nil {
		t.Errorf("stationuuid default = %#v, want nil", out.Columns[0].Default)
	}
	call, ok := out.Columns[1].Default.(*ir.Call)
	if !ok || call.Func != "std.date.now" {
		t.Errorf("added_at default = %#v, want std.date.now", out.Columns[1].Default)
	}
	if lit, ok := out.Columns[2].Default.(*ir.Literal); !ok || lit.Value != "" {
		t.Errorf("reason default = %#v, want empty string", out.Columns[2].Default)
	}
	if lit, ok := out.Columns[3].Default.(*ir.Literal); !ok || lit.Value != int64(0) {
		t.Errorf("count default = %#v, want 0", out.Columns[3].Default)
	}

	stmt, err := parser.ParseStatement(`create table t { a = int, b = int default a }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, usersProvider()); err == nil {
		t.Error("expected an error for a default referencing a column")
	}
}

func TestLowerAlterTableAddColumn(t *testing.T) {
	out, ok := lower(t, `alter table users add age = int not_null default 0`).(*ir.AlterTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.AlterTableStmt", out)
	}
	if out.Table != "users" || out.Add == nil {
		t.Fatalf("alter = %+v", out)
	}
	if out.Add.Name != "age" || out.Add.Type != ir.TypeInt || !out.Add.NotNull {
		t.Errorf("column = %+v", out.Add)
	}
	if lit, ok := out.Add.Default.(*ir.Literal); !ok || lit.Value != int64(0) {
		t.Errorf("default = %#v, want 0", out.Add.Default)
	}
}

// TestLowerAlterRename covers lowering `alter table … rename` for both a table
// and a column.
func TestLowerAlterRename(t *testing.T) {
	table := lower(t, `alter table users rename to people`).(*ir.AlterTableStmt)
	if table.Rename == nil || table.Rename.Column != "" || table.Rename.To != "people" {
		t.Errorf("table rename = %+v, want a table rename to people", table.Rename)
	}

	col := lower(t, `alter table users rename column age to years`).(*ir.AlterTableStmt)
	if col.Rename == nil || col.Rename.Column != "age" || col.Rename.To != "years" {
		t.Errorf("column rename = %+v, want age -> years", col.Rename)
	}
}

func TestLowerAlterRestart(t *testing.T) {
	out, ok := lower(t, `alter table items restart id = 101`).(*ir.AlterTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.AlterTableStmt", out)
	}
	if out.Table != "items" || out.Restart == nil || out.Restart.Column != "id" ||
		len(out.Restart.ColumnSegments) != 1 || out.Restart.ColumnSegments[0] != "id" || out.Restart.Value != 101 {
		t.Fatalf("alter = %+v, want restart id = 101", out)
	}

	for _, invalid := range []string{
		`alter table items restart id = 0`,
		`alter table items restart id = -1`,
	} {
		stmt, err := parser.ParseStatement(invalid)
		if err != nil {
			t.Fatalf("parse %q: %v", invalid, err)
		}
		if _, err := LowerStatement(stmt, usersProvider()); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%q: err = %v, want ErrInvalidArgument", invalid, err)
		}
	}
}

// TestLowerCreateTableCompositePrimaryKey covers a table-level `primary key`
// constraint: it folds into the named columns and validates them.
func TestLowerCreateTableCompositePrimaryKey(t *testing.T) {
	out, ok := lower(
		t,
		`create table station_tags { stationuuid = text, tag = text, primary_key {stationuuid, tag} }`,
	).(*ir.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateTableStmt", out)
	}
	if !out.Columns[0].PrimaryKey || !out.Columns[1].PrimaryKey {
		t.Fatalf("columns = %#v, want both primary", out.Columns)
	}

	for _, query := range []string{
		`create table t { a = text, primary_key {b} }`,
		`create table t { a = text primary_key, primary_key {a} }`,
	} {
		stmt, err := parser.ParseStatement(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if _, err := LowerStatement(stmt, usersProvider()); err == nil {
			t.Errorf("lower %q: expected error, got nil", query)
		}
	}
}

func TestLowerStatementCreateIndex(t *testing.T) {
	out, ok := lower(t, `create unique index idx on users { name }`).(*ir.CreateIndexStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.CreateIndexStmt", out)
	}
	if out.Name != "idx" || out.Table != "users" || !out.Unique || len(out.Columns) != 1 {
		t.Fatalf("index = %#v, want unique idx on users(name)", out)
	}
}

func TestLowerStatementDrop(t *testing.T) {
	for _, tc := range []struct {
		input string
		kind  string
		name  string
	}{
		{`drop table users`, "table", "users"},
		{`drop index idx`, "index", "idx"},
		{`drop type address`, "type", "address"},
		{`drop enum userrole`, "enum", "userrole"},
	} {
		out, ok := lower(t, tc.input).(*ir.DropStmt)
		if !ok {
			t.Fatalf("%q: got %T, want *ir.DropStmt", tc.input, out)
		}
		if out.Kind != tc.kind || out.Name != tc.name {
			t.Errorf("%q: got %#v, want %s %s", tc.input, out, tc.kind, tc.name)
		}
	}
}

func TestLowerStatementInsert(t *testing.T) {
	out, ok := lower(t, `insert users [ { id = 1, name = "Jack" } ]`).(*ir.InsertStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.InsertStmt", out)
	}
	if out.Table != "users" || len(out.Rows) != 1 || len(out.Rows[0]) != 2 {
		t.Fatalf("insert = %#v, want one row with two fields", out)
	}
}

func TestLowerStatementInsertFromPipeline(t *testing.T) {
	out, ok := lower(
		t,
		`from users | filter id == 1 | select { id, name } | insert users`,
	).(*ir.InsertStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.InsertStmt", out)
	}
	if out.Source == nil {
		t.Fatal("Source is nil")
	}
	if len(out.Rows) != 0 {
		t.Errorf("Rows = %d, want 0", len(out.Rows))
	}
	if len(out.Columns) != 2 || out.Columns[0] != "id" || out.Columns[1] != "name" {
		t.Errorf("columns = %v, want [id name]", out.Columns)
	}
}

func TestLowerStatementUpdateDelete(t *testing.T) {
	upd, ok := lower(t, `from users | filter id == 1 | update { status = "x" }`).(*ir.UpdateStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.UpdateStmt", upd)
	}
	if upd.Pipeline.Source != "users" || len(upd.Assignments) != 1 ||
		upd.Assignments[0].Name != "status" {
		t.Fatalf("update = %#v, want one assignment to status", upd)
	}

	del, ok := lower(t, `from users | filter id == 1 | delete`).(*ir.DeleteStmt)
	if !ok {
		t.Fatalf("got %T, want *ir.DeleteStmt", del)
	}
	if del.Pipeline.Source != "users" {
		t.Fatalf("delete = %#v, want a delete from users", del)
	}
}

func TestLowerStatementAdmin(t *testing.T) {
	for _, tc := range []struct {
		input string
		kind  string
	}{
		{"checkpoint", "checkpoint"},
		{"commit", "commit"},
		{"rollback", "rollback"},
	} {
		out, ok := lower(t, tc.input).(*ir.AdminStmt)
		if !ok {
			t.Fatalf("%q: got %T, want *ir.AdminStmt", tc.input, out)
		}
		if out.Kind != tc.kind {
			t.Errorf("%q: kind = %q, want %q", tc.input, out.Kind, tc.kind)
		}
	}

	bg, ok := lower(t, "begin").(*ir.BeginStmt)
	if !ok || bg.ReadOnly {
		t.Fatalf("begin: got %#v, want *ir.BeginStmt{ReadOnly:false}", bg)
	}
	bgRO, ok := lower(t, "begin read only").(*ir.BeginStmt)
	if !ok || !bgRO.ReadOnly {
		t.Fatalf("begin read only: got %#v, want *ir.BeginStmt{ReadOnly:true}", bgRO)
	}
}

func TestLowerStatementUnimplemented(t *testing.T) {
	// Valid PRQL that Ghala cannot execute is reported as unimplemented, not
	// as a syntax error.
	for _, input := range []string{
		"let f = func x:1 -> x",
		"from users | loop (take 1)",
	} {
		stmt, err := parser.ParseStatement(input)
		if err != nil {
			t.Fatalf("parse %q: %v", input, err)
		}
		_, err = LowerStatement(stmt, usersProvider())
		if !errors.Is(err, ErrUnimplemented) {
			t.Errorf("%q: err = %v, want ErrUnimplemented", input, err)
		}
	}
}

func TestResolveUnimplementedIsSentinel(t *testing.T) {
	// Unimplemented transforms and functions wrap ErrUnimplemented.
	for _, query := range []string{
		`from users | aggregate {n = concat_array id}`,
		`from users | derive { r = concat_array id }`,
		`from users | derive { r = tuple_reverse name }`,
	} {
		stmt, err := parser.ParsePipeline(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		_, err = Resolve(stmt, usersProvider())
		if !errors.Is(err, ErrUnimplemented) {
			t.Errorf("%q: err = %v, want ErrUnimplemented", query, err)
		}
	}
}

func TestResolveExprUnimplementedNodes(t *testing.T) {
	pos := token.Pos{Line: 1, Column: 1}
	exprs := []ast.Expr{
		&ast.FuncExpr{Position: pos},
	}
	for _, e := range exprs {
		_, err := ResolveExpr(e, nil)
		if !errors.Is(err, ErrUnimplemented) {
			t.Errorf("ResolveExpr(%T) err = %v, want ErrUnimplemented", e, err)
		}
	}
}
