package parser

import (
	"errors"
	"testing"

	"ghala.dev/internal/prql/ast"
)

// Tests Extended DDL: create enum, create type, create table, create index, drop table, drop index

func TestParseCreateEnum(t *testing.T) {
	input := `create enum UserRole { admin = 0, member = 1, guest = 2 }`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	enumStmt, ok := stmt.(*ast.CreateEnumStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateEnumStmt, got %T", stmt)
	}

	if enumStmt.Name != "userrole" {
		t.Errorf("got name %q, want 'userrole'", enumStmt.Name)
	}
	if len(enumStmt.Members) != 3 {
		t.Fatalf("expected 3 members, got %d", len(enumStmt.Members))
	}
	expected := []ast.EnumMember{
		{Name: "admin", Value: 0},
		{Name: "member", Value: 1},
		{Name: "guest", Value: 2},
	}
	for i, want := range expected {
		if enumStmt.Members[i] != want {
			t.Errorf("[%d] got member %+v, want %+v", i, enumStmt.Members[i], want)
		}
	}
}

func TestParseCreateType(t *testing.T) {
	input := `
create type Address = {
  street = string,
  city = string,
  zip = int64
}
`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	typeStmt, ok := stmt.(*ast.CreateTypeStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateTypeStmt, got %T", stmt)
	}

	if typeStmt.Name != "address" {
		t.Errorf("got name %q, want 'address'", typeStmt.Name)
	}
	tup, ok := typeStmt.Type.(*ast.TupleType)
	if !ok {
		t.Fatalf("type = %T, want *ast.TupleType", typeStmt.Type)
	}
	if len(tup.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(tup.Fields))
	}
	expectedFields := []ast.TypeField{
		{Name: "street", Type: &ast.NamedType{Name: "string"}},
		{Name: "city", Type: &ast.NamedType{Name: "string"}},
		{Name: "zip", Type: &ast.NamedType{Name: "int64"}},
	}
	for i, f := range expectedFields {
		if tup.Fields[i].Name != f.Name || tup.Fields[i].Type.String() != f.Type.String() {
			t.Errorf("[%d] got field %+v, want %+v", i, tup.Fields[i], f)
		}
	}
}

func TestParseCreateTable(t *testing.T) {
	input := `
create table users {
  id = int64 primary_key,
  name = string not_null,
  email = string unique,
  role = UserRole,
  location = Address
}
`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tableStmt, ok := stmt.(*ast.CreateTableStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateTableStmt, got %T", stmt)
	}

	if tableStmt.Name != "users" {
		t.Errorf("got name %q, want 'users'", tableStmt.Name)
	}
	if len(tableStmt.Columns) != 5 {
		t.Fatalf("expected 5 columns, got %d", len(tableStmt.Columns))
	}

	col0 := tableStmt.Columns[0]
	if col0.Name != "id" || col0.Type.String() != "int64" || !col0.PrimaryKey {
		t.Errorf("col0 mismatch: %+v", col0)
	}

	col1 := tableStmt.Columns[1]
	if col1.Name != "name" || col1.Type.String() != "string" || !col1.NotNull {
		t.Errorf("col1 mismatch: %+v", col1)
	}

	col2 := tableStmt.Columns[2]
	if col2.Name != "email" || col2.Type.String() != "string" || !col2.Unique {
		t.Errorf("col2 mismatch: %+v", col2)
	}
}

func TestParseCreateIndex(t *testing.T) {
	input := `create index idx_user_zip on users { location.zip, created_at }`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	idxStmt, ok := stmt.(*ast.CreateIndexStmt)
	if !ok {
		t.Fatalf("expected *ast.CreateIndexStmt, got %T", stmt)
	}

	if idxStmt.Name != "idx_user_zip" {
		t.Errorf("got name %q, want 'idx_user_zip'", idxStmt.Name)
	}
	if idxStmt.Table != "users" {
		t.Errorf("got table %q, want 'users'", idxStmt.Table)
	}
	if len(idxStmt.Columns) != 2 || idxStmt.Columns[0] != "location.zip" ||
		idxStmt.Columns[1] != "created_at" {
		t.Errorf("columns mismatch: %v", idxStmt.Columns)
	}
}

func TestParseCreateUniqueIndex(t *testing.T) {
	stmt, err := ParseDDL(`create unique index idx_email on users { email }`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	idx, ok := stmt.(*ast.CreateIndexStmt)
	if !ok || !idx.Unique || idx.Name != "idx_email" || idx.Table != "users" {
		t.Fatalf("expected a unique index on users, got %#v", stmt)
	}
}

func TestParseCreateTextIndex(t *testing.T) {
	stmt, err := ParseDDL(`create text index idx_name on stations { name }`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	idx, ok := stmt.(*ast.CreateIndexStmt)
	if !ok || !idx.Text || idx.Unique || idx.Name != "idx_name" || idx.Table != "stations" {
		t.Fatalf("expected a text index on stations, got %#v", stmt)
	}
	if len(idx.Columns) != 1 || idx.Columns[0] != "name" {
		t.Fatalf("columns = %v, want [name]", idx.Columns)
	}
}

func TestParseCreateTextIndexMultiColumn(t *testing.T) {
	stmt, err := ParseDDL(`create text index idx_text on stations { name, genre }`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	idx, ok := stmt.(*ast.CreateIndexStmt)
	if !ok || !idx.Text || idx.Unique || idx.Name != "idx_text" || idx.Table != "stations" {
		t.Fatalf("expected a multi-column text index on stations, got %#v", stmt)
	}
	if len(idx.Columns) != 2 || idx.Columns[0] != "name" || idx.Columns[1] != "genre" {
		t.Fatalf("columns = %v, want [name genre]", idx.Columns)
	}
}

func TestParseColumnDefault(t *testing.T) {
	stmt, err := ParseDDL(`create table favorites {
		stationuuid = text primary_key,
		added_at = timestamp default date.now,
		reason = text default '',
		count = int default 0
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tbl, ok := stmt.(*ast.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.CreateTableStmt", stmt)
	}
	if tbl.Columns[0].Default != nil {
		t.Errorf("stationuuid default = %#v, want nil", tbl.Columns[0].Default)
	}
	if _, ok := tbl.Columns[1].Default.(*ast.FieldAccessExpr); !ok {
		t.Errorf("added_at default = %T, want *ast.FieldAccessExpr", tbl.Columns[1].Default)
	}
	if lit, ok := tbl.Columns[2].Default.(*ast.LiteralExpr); !ok || lit.Value != "" {
		t.Errorf("reason default = %#v, want empty string literal", tbl.Columns[2].Default)
	}
	if lit, ok := tbl.Columns[3].Default.(*ast.LiteralExpr); !ok || lit.Value != "0" {
		t.Errorf("count default = %#v, want 0 literal", tbl.Columns[3].Default)
	}

	// An attribute after `default` still parses.
	withAttr, err := ParseDDL(`create table t { at = timestamp default date.now not_null }`)
	if err != nil {
		t.Fatalf("parse with attribute: %v", err)
	}
	tbl, ok = withAttr.(*ast.CreateTableStmt)
	if !ok || !tbl.Columns[0].NotNull || tbl.Columns[0].Default == nil {
		t.Fatalf("got %#v, want a not-null column with a default", withAttr)
	}
}

func TestParseForeignKey(t *testing.T) {
	stmt, err := ParseDDL(`create table playlist_items {
		playlist_id = int not_null references playlists(id) on delete cascade,
		stationuuid = text not_null references stations(stationuuid) on delete cascade,
		position = int not_null
	}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tbl, ok := stmt.(*ast.CreateTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.CreateTableStmt", stmt)
	}
	if tbl.Columns[0].References == nil {
		t.Fatal("playlist_id has no references")
	}
	if got := *tbl.Columns[0].References; got.Table != "playlists" ||
		got.Column != "id" || got.OnDelete != "cascade" {
		t.Errorf("playlist_id references = %+v", got)
	}
	if got := *tbl.Columns[1].References; got.Table != "stations" ||
		got.Column != "stationuuid" || got.OnDelete != "cascade" {
		t.Errorf("stationuuid references = %+v", got)
	}
	if tbl.Columns[2].References != nil {
		t.Errorf("position references = %+v, want nil", tbl.Columns[2].References)
	}
}

func TestParseForeignKeyActions(t *testing.T) {
	for _, tc := range []struct {
		clause string
		want   string
	}{
		{"references t(id)", ""},
		{"references t(id) on delete cascade", "cascade"},
		{"references t(id) on delete restrict", "restrict"},
		{"references t(id) on delete set null", "set null"},
		{"references t(id) on delete no action", "no action"},
		{"references t(id) on delete CASCADE", "cascade"},
	} {
		t.Run(tc.clause, func(t *testing.T) {
			stmt, err := ParseDDL("create table c { id = int " + tc.clause + " }")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			tbl := stmt.(*ast.CreateTableStmt)
			if tbl.Columns[0].References == nil {
				t.Fatal("no references parsed")
			}
			if got := tbl.Columns[0].References.OnDelete; got != tc.want {
				t.Errorf("on_delete = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseForeignKeyErrors(t *testing.T) {
	for _, input := range []string{
		`create table c { id = int references t }`,
		`create table c { id = int references t(id }`,
		`create table c { id = int references t(id) on }`,
		`create table c { id = int references t(id) on delete }`,
		`create table c { id = int references t(id) on delete explode }`,
		`create table c { id = int references t(id) on delete set }`,
	} {
		t.Run(input, func(t *testing.T) {
			if _, err := ParseDDL(input); err == nil {
				t.Fatalf("expected error for %q", input)
			}
		})
	}
}

func TestParseAlterTableAddColumn(t *testing.T) {
	stmt, err := ParseDDL(`alter table users add age = int not_null default 0`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	alter, ok := stmt.(*ast.AlterTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.AlterTableStmt", stmt)
	}
	if alter.Table != "users" || alter.Add == nil {
		t.Fatalf("alter = %+v", alter)
	}
	if alter.Add.Name != "age" || alter.Add.Type.String() != "int" ||
		!alter.Add.NotNull || alter.Add.Default == nil {
		t.Errorf("column = %+v", alter.Add)
	}
}

func TestParseAlterTableErrors(t *testing.T) {
	for _, input := range []string{
		`alter table`,
		`alter table users`,
		`alter table users drop`,
		`alter users add x = int`,
		`alter table users add x`,
	} {
		t.Run(input, func(t *testing.T) {
			if _, err := ParseDDL(input); err == nil {
				t.Fatalf("expected error for %q", input)
			}
		})
	}
}

// TestParseAlterRename covers `alter table <t> rename to <new>` (table) and
// `alter table <t> rename [column] <c> to <new>` (column).
func TestParseAlterRename(t *testing.T) {
	t.Run("table", func(t *testing.T) {
		stmt, err := ParseDDL(`alter table users rename to people`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		alter, ok := stmt.(*ast.AlterTableStmt)
		if !ok {
			t.Fatalf("got %T, want *ast.AlterTableStmt", stmt)
		}
		if alter.Table != "users" || alter.Rename == nil {
			t.Fatalf("alter = %+v", alter)
		}
		if alter.Rename.Column != "" || alter.Rename.To != "people" {
			t.Errorf("rename = %+v, want a table rename to people", alter.Rename)
		}
	})

	t.Run("column with keyword", func(t *testing.T) {
		stmt, err := ParseDDL(`alter table users rename column age to years`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		alter := stmt.(*ast.AlterTableStmt)
		if alter.Rename == nil || alter.Rename.Column != "age" || alter.Rename.To != "years" {
			t.Errorf("rename = %+v, want age -> years", alter.Rename)
		}
	})

	t.Run("column without keyword", func(t *testing.T) {
		stmt, err := ParseDDL(`alter table users rename age to years`)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		alter := stmt.(*ast.AlterTableStmt)
		if alter.Rename == nil || alter.Rename.Column != "age" || alter.Rename.To != "years" {
			t.Errorf("rename = %+v, want age -> years", alter.Rename)
		}
	})
}

// TestParseAlterRenameErrors covers malformed `rename` clauses.
func TestParseAlterRenameErrors(t *testing.T) {
	for _, input := range []string{
		`alter table users rename`,
		`alter table users rename column age`,
		`alter table users rename column age to`,
		`alter table users rename to`,
	} {
		t.Run(input, func(t *testing.T) {
			if _, err := ParseDDL(input); err == nil {
				t.Fatalf("expected error for %q", input)
			}
		})
	}
}

func TestParseAlterRestart(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		for _, tc := range []struct {
			input     string
			table     string
			col       string
			colQuoted bool
			val       int64
		}{
			{input: `alter table items restart id = 101`, table: "items", col: "id", val: 101},
			{input: "alter table `MyItems` restart `MyID` = 42", table: "MyItems", col: "MyID", colQuoted: true, val: 42},
			{input: `alter table items restart id = 1_000`, table: "items", col: "id", val: 1000},
			{input: `alter table items restart id = -5`, table: "items", col: "id", val: -5},
		} {
			stmt, err := ParseDDL(tc.input)
			if err != nil {
				t.Fatalf("ParseDDL(%q): %v", tc.input, err)
			}
			alter, ok := stmt.(*ast.AlterTableStmt)
			if !ok {
				t.Fatalf("got %T, want *ast.AlterTableStmt", stmt)
			}
			if alter.Table != tc.table || alter.Restart == nil {
				t.Fatalf("alter = %+v, want table=%q with Restart", alter, tc.table)
			}
			if alter.Restart.Column != tc.col || alter.Restart.ColumnQuoted != tc.colQuoted ||
				alter.Restart.Value != tc.val {
				t.Errorf("restart = %+v, want col=%q quoted=%v val=%d", alter.Restart, tc.col, tc.colQuoted, tc.val)
			}
		}
	})

	t.Run("errors", func(t *testing.T) {
		for _, input := range []string{
			`alter table items restart`,
			`alter table items restart id`,
			`alter table items restart id =`,
			`alter table items restart id = "abc"`,
			`alter table items restart id = 99999999999999999999`,
			`alter table items restart id = 10 extra`,
		} {
			if _, err := ParseDDL(input); err == nil {
				t.Errorf("expected parse error for %q", input)
			}
		}
	})
}

func TestParseIfNotExists(t *testing.T) {
	table, err := ParseDDL(`create table if not exists users { id = int }`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	tbl, ok := table.(*ast.CreateTableStmt)
	if !ok || !tbl.IfNotExists || tbl.Name != "users" {
		t.Fatalf("got %#v, want a table named users with if_not_exists", table)
	}

	index, err := ParseDDL(`create index if not exists idx on users { email }`)
	if err != nil {
		t.Fatalf("create index: %v", err)
	}
	idx, ok := index.(*ast.CreateIndexStmt)
	if !ok || !idx.IfNotExists || idx.Name != "idx" {
		t.Fatalf("got %#v, want an index named idx with if_not_exists", index)
	}

	unique, err := ParseDDL(`create unique index if not exists idx on users { email }`)
	if err != nil {
		t.Fatalf("create unique index: %v", err)
	}
	uidx, ok := unique.(*ast.CreateIndexStmt)
	if !ok || !uidx.IfNotExists || !uidx.Unique {
		t.Fatalf("got %#v, want a unique index with if_not_exists", unique)
	}

	// A table whose name merely starts with `if` still parses as a name.
	plain, err := ParseDDL(`create table iffy { id = int }`)
	if err != nil {
		t.Fatalf("create table iffy: %v", err)
	}
	p, ok := plain.(*ast.CreateTableStmt)
	if !ok || p.IfNotExists || p.Name != "iffy" {
		t.Fatalf("got %#v, want a table named iffy without if_not_exists", plain)
	}
}

func TestParseImportTable(t *testing.T) {
	stmt, err := ParseDDL(`create table stations from_csv "stations.csv"`)
	if err != nil {
		t.Fatalf("parse from_csv: %v", err)
	}
	imp, ok := stmt.(*ast.ImportTableStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.ImportTableStmt", stmt)
	}
	if imp.Name != "stations" || imp.IfNotExists {
		t.Errorf("import = %+v, want name stations without if_not_exists", imp)
	}
	if imp.Source == nil || imp.Source.Func != "from_csv" || len(imp.Source.Args) != 1 {
		t.Fatalf("source = %+v, want a single-argument from_csv call", imp.Source)
	}

	stmt, err = ParseDDL(
		`create table if not exists events from_text format:csv "id,name" sep:";" header:false`,
	)
	if err != nil {
		t.Fatalf("parse from_text: %v", err)
	}
	imp, ok = stmt.(*ast.ImportTableStmt)
	if !ok || imp.Name != "events" || !imp.IfNotExists {
		t.Fatalf("got %#v, want events with if_not_exists", stmt)
	}
	if imp.Source.Func != "from_text" || len(imp.Source.Args) != 4 {
		t.Fatalf("source = %+v, want a four-argument from_text call", imp.Source)
	}
}

func TestParseImportTableErrors(t *testing.T) {
	for _, input := range []string{
		`create table stations from_csv`,
		`create table stations from_json "stations.json"`,
		`create table stations from_csv "stations.csv" | sort { id }`,
	} {
		t.Run(input, func(t *testing.T) {
			if _, err := ParseDDL(input); err == nil {
				t.Fatalf("expected error for %q", input)
			}
		})
	}
}

func TestParseDrop(t *testing.T) {
	// Drop table
	stmt, err := ParseDDL("drop table users")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	dropTable, ok := stmt.(*ast.DropTableStmt)
	if !ok || dropTable.Name != "users" {
		t.Fatalf("expected drop table users, got %v", stmt)
	}

	// Drop index
	stmt, err = ParseDDL("drop index idx_user_zip")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	dropIdx, ok := stmt.(*ast.DropIndexStmt)
	if !ok || dropIdx.Name != "idx_user_zip" {
		t.Fatalf("expected drop index idx_user_zip, got %v", stmt)
	}
}

func TestParseDDLArgumentWordsAreIdentifiers(t *testing.T) {
	// DDL argument words (table, index, on, primary_key, not_null, unique) are not
	// reserved, so they can name tables, columns, and indexes.
	stmt, err := ParseDDL(`create table table { index = int64, unique = string, on = int64 }`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tbl, ok := stmt.(*ast.CreateTableStmt)
	if !ok || tbl.Name != "table" || len(tbl.Columns) != 3 {
		t.Fatalf("got %#v, want a table named table with 3 columns", stmt)
	}
	want := []string{"index", "unique", "on"}
	for i, w := range want {
		if tbl.Columns[i].Name != w {
			t.Errorf("column %d name = %q, want %q", i, tbl.Columns[i].Name, w)
		}
	}

	stmt, err = ParseDDL(`create index index on table { index }`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	idx, ok := stmt.(*ast.CreateIndexStmt)
	if !ok || idx.Name != "index" || idx.Table != "table" || len(idx.Columns) != 1 {
		t.Fatalf("got %#v, want an index named index on table", stmt)
	}
}

func TestParseDDLErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"empty input", ""},
		{"invalid command", "alter table users"},
		{"create without entity", "create"},
		{"create unknown entity", "create database mydb"},
		{"create enum missing name", "create enum"},
		{"create enum missing bracket", "create enum UserRole"},
		{"create enum unclosed bracket", "create enum UserRole [ 'admin'"},
		{"create enum invalid value", "create enum UserRole [ 123 ]"},
		{"create type missing colon", "create type Address [ street string ]"},
		{"create table unclosed brace", "create table users { id = int64"},
		{"create table missing equals", "create table users { id int64 }"},
		{"create index missing on", "create index idx_name users { col }"},
		{"create unique without index", "create unique foo"},
		{"drop missing entity", "drop"},
		{"drop unknown entity", "drop schema s"},
		{"drop table missing name", "drop table"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDDL(tt.input)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tt.input)
			}
			if _, ok := errors.AsType[*ParseError](err); !ok {
				t.Logf("returned error: %v", err)
			}
		})
	}
}
