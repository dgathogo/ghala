package ir

import "testing"

func TestTypeString(t *testing.T) {
	tests := []struct {
		typ  Type
		want string
	}{
		{TypeNull, "null"},
		{TypeBool, "bool"},
		{TypeInt, "int"},
		{TypeFloat, "float"},
		{TypeText, "text"},
		{TypeDate, "date"},
		{TypeTime, "time"},
		{TypeTimestamp, "timestamp"},
		{TypeUUID, "uuid"},
		{TypeJSON, "json"},
		{TypeEnum, "enum"},
		{TypeComposite, "composite"},
		{TypeArray, "array"},
		{TypeTuple, "tuple"},
		{TypeRange, "range"},
		{TypeBlob, "blob"},
	}
	for _, tt := range tests {
		if got := tt.typ.String(); got != tt.want {
			t.Errorf("Type(%d).String() = %q, want %q", uint8(tt.typ), got, tt.want)
		}
	}

	// TypeUnknown and any unlisted value render as "unknown".
	for _, typ := range []Type{TypeUnknown, Type(200)} {
		if got := typ.String(); got != "unknown" {
			t.Errorf("Type(%d).String() = %q, want %q", uint8(typ), got, "unknown")
		}
	}
}

// TestNodeInterfaces confirms every IR node satisfies its marker interface, so
// the planner can switch over Expr and Transform exhaustively.
func TestNodeInterfaces(t *testing.T) {
	exprs := []Expr{
		&ColumnRef{},
		&ExcludedRef{},
		&Literal{},
		&BlobLit{},
		&Param{},
		&Unary{},
		&Binary{},
		&IsNull{},
		&Call{},
		&FString{},
		&Array{},
		&Tuple{},
		&Range{},
		&RowRef{},
		&EnumRef{},
		&Case{},
	}
	for _, e := range exprs {
		if e == nil {
			t.Errorf("nil expression node")
		}
	}

	transforms := []Transform{
		&Filter{},
		&Select{},
		&Derive{},
		&Sort{},
		&Take{},
		&Join{},
		&Aggregate{},
		&Group{},
		&SetOp{},
		&Window{},
		&SearchTransform{},
	}
	for _, tr := range transforms {
		if tr == nil {
			t.Errorf("nil transform node")
		}
	}

	stmts := []Statement{
		&PipelineStmt{},
		&CreateTypeStmt{},
		&CreateEnumStmt{},
		&CreateTableStmt{},
		&ImportTableStmt{},
		&CreateViewStmt{},
		&DropViewStmt{},
		&AlterTableStmt{},
		&CreateIndexStmt{},
		&DropStmt{},
		&InsertStmt{},
		&UpdateStmt{},
		&DeleteStmt{},
		&VacuumStmt{},
		&BeginStmt{},
		&ReleaseStmt{},
		&AdminStmt{},
		&LetStmt{},
	}
	for _, s := range stmts {
		if s == nil {
			t.Errorf("nil statement node")
		}
	}
}

func TestStatementReturnsRows(t *testing.T) {
	ret := []Assignment{{Name: "id", Value: &ColumnRef{Name: "id"}}}
	tests := []struct {
		name string
		stmt Statement
		want bool
	}{
		{"pipeline", &PipelineStmt{Pipeline: &Pipeline{Source: "users"}}, true},
		{"explain pipeline", &PipelineStmt{Pipeline: &Pipeline{Source: "users", Explain: true}}, true},
		{"insert plain", &InsertStmt{Table: "users"}, false},
		{"insert returning", &InsertStmt{Table: "users", Returning: ret}, true},
		{"update plain", &UpdateStmt{}, false},
		{"update returning", &UpdateStmt{Returning: ret}, true},
		{"delete plain", &DeleteStmt{}, false},
		{"delete returning", &DeleteStmt{Returning: ret}, true},
		{"create table", &CreateTableStmt{Name: "t"}, false},
		{"create view", &CreateViewStmt{Name: "v"}, false},
		{"drop view", &DropViewStmt{Name: "v"}, false},
		{"drop stmt", &DropStmt{Kind: "table", Name: "t"}, false},
		{"vacuum", &VacuumStmt{}, false},
		{"begin", &BeginStmt{ReadOnly: true}, false},
		{"release", &ReleaseStmt{Name: "s1"}, false},
		{"admin", &AdminStmt{Kind: "commit"}, false},
		{"let", &LetStmt{Name: "x"}, false},
	}
	for _, tt := range tests {
		if got := tt.stmt.ReturnsRows(); got != tt.want {
			t.Errorf("%s: ReturnsRows() = %v, want %v", tt.name, got, tt.want)
		}
	}
}
