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
		{TypeBlob, "blob"},
		{TypeEnum, "enum"},
		{TypeComposite, "composite"},
		{TypeArray, "array"},
		{TypeTuple, "tuple"},
		{TypeRange, "range"},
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
		&Literal{},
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
		&CreateIndexStmt{},
		&DropStmt{},
		&InsertStmt{},
		&UpdateStmt{},
		&DeleteStmt{},
		&AdminStmt{},
	}
	for _, s := range stmts {
		if s == nil {
			t.Errorf("nil statement node")
		}
	}
}
