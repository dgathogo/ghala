package prql

import (
	"errors"
	"testing"
)

// Tests implementation of SPEC.md Section 6:
// "PRQL Surface, Lexer, Parser & Query Interface"
// Extended DDL: create enum, create type, create table, create index, drop table, drop index

func TestParseCreateEnum(t *testing.T) {
	input := `create enum UserRole [ 'admin', 'member', 'guest' ]`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	enumStmt, ok := stmt.(*CreateEnumStmt)
	if !ok {
		t.Fatalf("expected *CreateEnumStmt, got %T", stmt)
	}

	if enumStmt.Name != "userrole" {
		t.Errorf("got name %q, want 'userrole'", enumStmt.Name)
	}
	if len(enumStmt.Values) != 3 {
		t.Fatalf("expected 3 values, got %d", len(enumStmt.Values))
	}
	expectedVals := []string{"admin", "member", "guest"}
	for i, v := range expectedVals {
		if enumStmt.Values[i] != v {
			t.Errorf("[%d] got value %q, want %q", i, enumStmt.Values[i], v)
		}
	}
}

func TestParseCreateType(t *testing.T) {
	input := `
create type Address [
  street: string,
  city: string,
  zip: int64
]
`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	typeStmt, ok := stmt.(*CreateTypeStmt)
	if !ok {
		t.Fatalf("expected *CreateTypeStmt, got %T", stmt)
	}

	if typeStmt.Name != "address" {
		t.Errorf("got name %q, want 'address'", typeStmt.Name)
	}
	if len(typeStmt.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(typeStmt.Fields))
	}
	expectedFields := []TypeField{
		{Name: "street", Type: "string"},
		{Name: "city", Type: "string"},
		{Name: "zip", Type: "int64"},
	}
	for i, f := range expectedFields {
		if typeStmt.Fields[i].Name != f.Name || typeStmt.Fields[i].Type != f.Type {
			t.Errorf("[%d] got field %+v, want %+v", i, typeStmt.Fields[i], f)
		}
	}
}

func TestParseCreateTable(t *testing.T) {
	input := `
create table users [
  id: int64 primary_key,
  name: string not_null,
  email: string unique,
  role: UserRole,
  location: Address
]
`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tableStmt, ok := stmt.(*CreateTableStmt)
	if !ok {
		t.Fatalf("expected *CreateTableStmt, got %T", stmt)
	}

	if tableStmt.Name != "users" {
		t.Errorf("got name %q, want 'users'", tableStmt.Name)
	}
	if len(tableStmt.Columns) != 5 {
		t.Fatalf("expected 5 columns, got %d", len(tableStmt.Columns))
	}

	col0 := tableStmt.Columns[0]
	if col0.Name != "id" || col0.Type != "int64" || !col0.PrimaryKey {
		t.Errorf("col0 mismatch: %+v", col0)
	}

	col1 := tableStmt.Columns[1]
	if col1.Name != "name" || col1.Type != "string" || !col1.NotNull {
		t.Errorf("col1 mismatch: %+v", col1)
	}

	col2 := tableStmt.Columns[2]
	if col2.Name != "email" || col2.Type != "string" || !col2.Unique {
		t.Errorf("col2 mismatch: %+v", col2)
	}
}

func TestParseCreateIndex(t *testing.T) {
	input := `create index idx_user_zip on users [ location.zip, created_at ]`
	stmt, err := ParseDDL(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	idxStmt, ok := stmt.(*CreateIndexStmt)
	if !ok {
		t.Fatalf("expected *CreateIndexStmt, got %T", stmt)
	}

	if idxStmt.Name != "idx_user_zip" {
		t.Errorf("got name %q, want 'idx_user_zip'", idxStmt.Name)
	}
	if idxStmt.Table != "users" {
		t.Errorf("got table %q, want 'users'", idxStmt.Table)
	}
	if len(idxStmt.Columns) != 2 || idxStmt.Columns[0] != "location.zip" || idxStmt.Columns[1] != "created_at" {
		t.Errorf("columns mismatch: %v", idxStmt.Columns)
	}
}

func TestParseDrop(t *testing.T) {
	// Drop table
	stmt, err := ParseDDL("drop table users")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	dropTable, ok := stmt.(*DropTableStmt)
	if !ok || dropTable.Name != "users" {
		t.Fatalf("expected drop table users, got %v", stmt)
	}

	// Drop index
	stmt, err = ParseDDL("drop index idx_user_zip")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	dropIdx, ok := stmt.(*DropIndexStmt)
	if !ok || dropIdx.Name != "idx_user_zip" {
		t.Fatalf("expected drop index idx_user_zip, got %v", stmt)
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
		{"create table unclosed bracket", "create table users [ id: int64"},
		{"create table missing colon", "create table users [ id int64 ]"},
		{"create index missing on", "create index idx_name users [ col ]"},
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
			var parseErr *ParseError
			if !errors.As(err, &parseErr) {
				t.Logf("returned error: %v", err)
			}
		})
	}
}
