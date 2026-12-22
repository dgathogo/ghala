package ir

import (
	"testing"

	"ghala.dev/internal/prql/token"
)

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

func TestWalkExprAndExprEnumID(t *testing.T) {
	t.Run("walk_expr_preorder_short_circuit_and_deep_spine", func(t *testing.T) {
		// Pre-order + all 9 compound node types.
		root := &Binary{
			Op: token.TokenPlus,
			Left: &Unary{
				Op:   token.TokenMinus,
				Expr: &IsNull{Expr: &ColumnRef{Name: "a"}},
			},
			Right: &Call{
				Func: "std.f",
				Args: []CallArg{{Value: &FString{
					Parts: []FStringPart{{Expr: &Array{Items: []Expr{
						&Tuple{Fields: []TupleField{{Value: &Range{
							Start: &Literal{Value: int64(1)},
							End: &Case{Branches: []CaseBranch{
								{Condition: &Literal{Value: true}, Value: &Literal{Value: int64(2)}},
							}},
						}}}},
					}}}},
				}}},
			},
		}
		count := 0
		if !WalkExpr(root, func(_ Expr) bool { count++; return true }) {
			t.Fatalf("expected full walk to return true")
		}
		if count != 13 {
			t.Fatalf("WalkExpr visited %d nodes, want 13", count)
		}
		stopped := 0
		if WalkExpr(root, func(_ Expr) bool { stopped++; return stopped < 3 }) {
			t.Fatalf("expected short-circuit walk to return false")
		}
		if stopped != 3 {
			t.Fatalf("short-circuit visited %d nodes, want 3", stopped)
		}

		// Deep 50,000-node left-leaning Binary spine must not stack-overflow.
		var deep Expr = &Literal{Value: int64(0)}
		for i := range 50_000 {
			deep = &Binary{Op: token.TokenPlus, Left: deep, Right: &Literal{Value: int64(i)}}
		}
		seen := 0
		if !WalkExpr(deep, func(_ Expr) bool { seen++; return true }) {
			t.Fatalf("deep walk returned false")
		}
		if seen != 100_001 {
			t.Fatalf("deep walk visited %d nodes, want 100001", seen)
		}
	})

	t.Run("expr_enum_id_compound", func(t *testing.T) {
		eCol := &ColumnRef{Name: "status", Type: TypeEnum, EnumID: 7}
		nullLit := &Literal{Value: nil, Type: TypeNull}

		if got := ExprEnumID(&Binary{Op: token.TokenCoalesce, Left: nullLit, Right: eCol}); got != 7 {
			t.Errorf("coalesce(null, enum#7) = %d, want 7", got)
		}
		if got := ExprEnumID(&Binary{Op: token.TokenCoalesce, Left: eCol, Right: nullLit}); got != 7 {
			t.Errorf("coalesce(enum#7, null) = %d, want 7", got)
		}
		if got := ExprEnumID(&Case{Branches: []CaseBranch{
			{Condition: &Literal{Value: true}, Value: nullLit},
			{Condition: &Literal{Value: true}, Value: eCol},
		}}); got != 7 {
			t.Errorf("case(null, enum#7) = %d, want 7", got)
		}
		for _, fn := range []string{"std.min", "std.max", "std.first", "std.last", "std.lag", "std.lead"} {
			call := &Call{Func: fn, Args: []CallArg{{Value: eCol}}}
			if got := ExprEnumID(call); got != 7 {
				t.Errorf("%s(enum#7) = %d, want 7", fn, got)
			}
		}
		if got := ExprEnumID(&Binary{Op: token.TokenPlus, Left: eCol, Right: eCol}); got != 0 {
			t.Errorf("non-coalesce binary = %d, want 0", got)
		}
	})
}
