package ir_test

import (
	"errors"
	"math"
	"strings"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

func TestFormatIdentAndRoundTrip(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"users", "users"},
		{"_id_2", "_id_2"},
		{"UserRole", "`UserRole`"},
		{"first name", "`first name`"},
		{"a.b", "`a.b`"},
		{"123col", "`123col`"},
		{"create", "`create`"},
		{"true", "`true`"},
		{"false", "`false`"},
		{"null", "`null`"},
		{"this", "`this`"},
		{"that", "`that`"},
		{"on", "`on`"},
		{"do", "`do`"},
		{"type", "type"},
		{"enum", "enum"},
		{"into", "into"},
		{"column", "`column`"},
		{"to", "`to`"},
		{"café", "`café`"},
	}
	for _, tc := range cases {
		got := ir.FormatIdent(tc.in)
		if got != tc.want {
			t.Errorf("FormatIdent(%q) = %q, want %q", tc.in, got, tc.want)
		}
		toks, err := syntax.TokenizeAll(got)
		if err != nil {
			t.Fatalf("TokenizeAll(%q) failed: %v", got, err)
		}
		if len(toks) != 1 || (toks[0].Type != token.TokenIdentifier && toks[0].Type != token.TokenQuotedIdent) ||
			toks[0].Literal != tc.in {
			t.Errorf("TokenizeAll(%q) = %#v, want single ident with Literal %q", got, toks, tc.in)
		}
	}
	if got := ir.FormatIdent(""); got != "``" {
		t.Errorf("FormatIdent(\"\") = %q, want ``", got)
	}
}

func TestFormatExprAllVariants(t *testing.T) {
	tests := []struct {
		name string
		expr ir.Expr
		want string
	}{
		{"int", &ir.Literal{Value: int64(42), Type: ir.TypeInt}, "42"},
		{"min_int64", &ir.Literal{Value: int64(math.MinInt64), Type: ir.TypeInt}, "-9223372036854775808"},
		{"float_whole", &ir.Literal{Value: float64(2), Type: ir.TypeFloat}, "2.0"},
		{"float_frac", &ir.Literal{Value: 3.25, Type: ir.TypeFloat}, "3.25"},
		{"bool_true", &ir.Literal{Value: true, Type: ir.TypeBool}, "true"},
		{"null", &ir.Literal{Value: nil, Type: ir.TypeNull}, "null"},
		{"text_escaped", &ir.Literal{Value: "a\"b\\c\n\x00", Type: ir.TypeText}, `"a\"b\\c\n\x00"`},
		{"date", &ir.Literal{Value: "2026-09-15", Type: ir.TypeDate}, "@2026-09-15"},
		{"time", &ir.Literal{Value: "12:30:00", Type: ir.TypeTime}, "@12:30:00"},
		{"timestamp_iso", &ir.Literal{Value: "2026-09-15T12:00:00Z", Type: ir.TypeTimestamp}, "@2026-09-15T12:00:00Z"},
		{
			"timestamp_space",
			&ir.Literal{Value: "2026-09-15 12:00:00Z", Type: ir.TypeTimestamp},
			`"2026-09-15 12:00:00Z"`,
		},
		{"blob", &ir.BlobLit{Data: []byte{0x00, 0xff, 0xab}, Hex: "00FFAB", Type: ir.TypeBlob}, `x"00ffab"`},
		{"col_plain", &ir.ColumnRef{Name: "age", Segments: []string{"age"}, Type: ir.TypeInt}, "age"},
		{"col_dot_name", &ir.ColumnRef{Name: "a.b", Segments: []string{"a.b"}, Type: ir.TypeText}, "`a.b`"},
		{
			"col_root_quoted",
			&ir.ColumnRef{Name: "date.day", Segments: []string{"date", "day"}, RootQuoted: true, Type: ir.TypeInt},
			"`date`.day",
		},
		{
			"excluded",
			&ir.ExcludedRef{Name: "qty", Segments: []string{"qty"}, Type: ir.TypeInt},
			"excluded.qty",
		},
		{
			"enum_ref",
			&ir.EnumRef{EnumID: 1, TypeName: "userrole", Member: "admin", Value: 0, Type: ir.TypeEnum},
			"userrole.admin",
		},
		{"param", &ir.Param{Name: "1", Index: 1, Type: ir.TypeInt}, "$1"},
		{
			"unary_neg_paren",
			&ir.Unary{Op: token.TokenMinus, Expr: &ir.Binary{
				Op:    token.TokenPlus,
				Left:  &ir.ColumnRef{Name: "a", Segments: []string{"a"}},
				Right: &ir.ColumnRef{Name: "b", Segments: []string{"b"}},
			}},
			"-(a + b)",
		},
		{
			"binary_prec",
			&ir.Binary{
				Op: token.TokenStar,
				Left: &ir.Binary{
					Op:    token.TokenPlus,
					Left:  &ir.ColumnRef{Name: "a", Segments: []string{"a"}},
					Right: &ir.ColumnRef{Name: "b", Segments: []string{"b"}},
				},
				Right: &ir.ColumnRef{Name: "c", Segments: []string{"c"}},
			},
			"(a + b) * c",
		},
		{
			"binary_pow_right_assoc",
			&ir.Binary{
				Op: token.TokenPow,
				Left: &ir.Binary{
					Op:    token.TokenPow,
					Left:  &ir.ColumnRef{Name: "a", Segments: []string{"a"}},
					Right: &ir.ColumnRef{Name: "b", Segments: []string{"b"}},
				},
				Right: &ir.ColumnRef{Name: "c", Segments: []string{"c"}},
			},
			"(a ** b) ** c",
		},
		{
			"binary_match_coalesce",
			&ir.Binary{
				Op: token.TokenTilde,
				Left: &ir.Binary{
					Op:    token.TokenCoalesce,
					Left:  &ir.ColumnRef{Name: "title", Segments: []string{"title"}},
					Right: &ir.Literal{Value: "", Type: ir.TypeText},
				},
				Right: &ir.Literal{Value: "go", Type: ir.TypeText},
			},
			`(title ?? "") ~ "go"`,
		},
		{
			"is_null",
			&ir.IsNull{Expr: &ir.ColumnRef{Name: "x", Segments: []string{"x"}}, Not: true},
			"x != null",
		},
		{
			"call_nested_and_neg",
			&ir.Call{
				Func: "std.math.abs",
				Args: []ir.CallArg{{Value: &ir.Literal{Value: int64(-5), Type: ir.TypeInt}}},
				Type: ir.TypeInt,
			},
			"math.abs (-5)",
		},
		{
			"call_in_binary",
			&ir.Binary{
				Op: token.TokenEq,
				Left: &ir.Call{
					Func: "std.text.lower",
					Args: []ir.CallArg{{Value: &ir.ColumnRef{Name: "email", Segments: []string{"email"}}}},
					Type: ir.TypeText,
				},
				Right: &ir.Literal{Value: "a@b.com", Type: ir.TypeText},
				Type:  ir.TypeBool,
			},
			`(text.lower email) == "a@b.com"`,
		},
		{
			"range",
			&ir.Range{
				Start: &ir.Literal{Value: int64(-5), Type: ir.TypeInt},
				End:   &ir.Literal{Value: int64(10), Type: ir.TypeInt},
				Type:  ir.TypeRange,
			},
			"(-5)..10",
		},
		{
			"array",
			&ir.Array{Items: []ir.Expr{
				&ir.Literal{Value: int64(1), Type: ir.TypeInt},
				&ir.Literal{Value: int64(2), Type: ir.TypeInt},
			}, Type: ir.TypeArray},
			"[1, 2]",
		},
		{
			"tuple",
			&ir.Tuple{Fields: []ir.TupleField{
				{Name: "a", Segments: []string{"a"}, Value: &ir.Literal{Value: int64(1), Type: ir.TypeInt}},
				{Value: &ir.ColumnRef{Name: "b", Segments: []string{"b"}}},
			}, Type: ir.TypeTuple},
			"{ a = 1, b }",
		},
		{
			"fstring",
			&ir.FString{Parts: []ir.FStringPart{
				{Text: "{hi} "},
				{Expr: &ir.ColumnRef{Name: "name", Segments: []string{"name"}}},
			}, Type: ir.TypeText},
			`f"{{hi}} {name}"`,
		},
		{
			"fstring_nonplain_col",
			&ir.FString{Parts: []ir.FStringPart{
				{Text: "hi "},
				{Expr: &ir.ColumnRef{Name: "UserName", Segments: []string{"UserName"}, Type: ir.TypeText}},
			}, Type: ir.TypeText},
			`f"hi {UserName}"`,
		},
		{
			"fstring_quoted_col",
			&ir.FString{Parts: []ir.FStringPart{
				{Text: "hi "},
				{Expr: &ir.ColumnRef{Name: "first name", Segments: []string{"first name"}, Type: ir.TypeText}},
			}, Type: ir.TypeText},
			"f\"hi {`first name`}\"",
		},
		{
			"fstring_complex_expr",
			&ir.FString{Parts: []ir.FStringPart{
				{Text: "v="},
				{Expr: &ir.Binary{
					Op:    token.TokenPlus,
					Left:  &ir.Literal{Value: int64(1), Type: ir.TypeInt},
					Right: &ir.Literal{Value: int64(2), Type: ir.TypeInt},
				}},
			}, Type: ir.TypeText},
			`f"v={1 + 2}"`,
		},
		{
			"fstring_nested_string_lit",
			&ir.FString{Parts: []ir.FStringPart{
				{Text: "x="},
				{Expr: &ir.Binary{
					Op:    token.TokenCoalesce,
					Left:  &ir.ColumnRef{Name: "a", Segments: []string{"a"}},
					Right: &ir.Literal{Value: "y", Type: ir.TypeText},
				}},
			}, Type: ir.TypeText},
			`f"x={a ?? \"y\"}"`,
		},
		{
			"fstring_tuple_interp",
			&ir.FString{Parts: []ir.FStringPart{
				{Expr: &ir.Tuple{Fields: []ir.TupleField{
					{Name: "a", Value: &ir.Literal{Value: int64(1), Type: ir.TypeInt}},
				}}},
				{Text: "}"},
			}, Type: ir.TypeText},
			`f"{ { a = 1 } }}}"`,
		},
		{
			"fstring_literal_keyword_cols",
			&ir.FString{Parts: []ir.FStringPart{
				{Expr: &ir.ColumnRef{Name: "true", Segments: []string{"true"}}},
				{Text: "/"},
				{Expr: &ir.ColumnRef{Name: "null", Segments: []string{"null"}}},
			}, Type: ir.TypeText},
			"f\"{`true`}/{`null`}\"",
		},
		{
			"row_ref",
			&ir.RowRef{Which: "this", Type: ir.TypeTuple},
			"this",
		},
		{
			"case",
			&ir.Case{Branches: []ir.CaseBranch{
				{
					Condition: &ir.Binary{
						Op:    token.TokenGt,
						Left:  &ir.ColumnRef{Name: "x", Segments: []string{"x"}},
						Right: &ir.Literal{Value: int64(0), Type: ir.TypeInt},
					},
					Value: &ir.Literal{Value: "pos", Type: ir.TypeText},
				},
				{
					Condition: &ir.Literal{Value: true, Type: ir.TypeBool},
					Value:     &ir.Literal{Value: "nonpos", Type: ir.TypeText},
				},
			}, Type: ir.TypeText},
			`case [ x > 0 => "pos", true => "nonpos" ]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ir.FormatExpr(tt.expr)
			if err != nil {
				t.Fatalf("FormatExpr: %v", err)
			}
			if got != tt.want {
				t.Errorf("FormatExpr = %q, want %q", got, tt.want)
			}
		})
	}

	if _, err := ir.FormatExpr(&ir.Literal{Value: math.NaN(), Type: ir.TypeFloat}); err == nil {
		t.Error("expected error for NaN float literal")
	}
	if _, err := ir.FormatExpr(nil); err == nil {
		t.Error("expected error for nil expr")
	}
}

func TestFormatCanonicalDDLErrorsAndFormats(t *testing.T) {
	for _, bad := range []ir.Statement{
		nil,
		&ir.ImportTableStmt{Name: "t"},
		&ir.AlterTableStmt{Table: "t", Drop: "c"},
		&ir.DropStmt{Kind: "table", Name: "t"},
		&ir.DropViewStmt{Name: "v"},
		&ir.VacuumStmt{},
		&ir.BeginStmt{},
		&ir.LetStmt{Name: "x"},
		&ir.PipelineStmt{Pipeline: &ir.Pipeline{Source: "t"}},
	} {
		if _, err := ir.FormatCanonicalDDL(bad); !errors.Is(err, ir.ErrNotDDL) {
			t.Errorf("FormatCanonicalDDL(%T) err = %v, want ErrNotDDL", bad, err)
		}
	}

	enumDDL, err := ir.FormatCanonicalDDL(&ir.CreateEnumStmt{
		Name: "UserRole",
		Members: []ir.EnumMember{
			{Name: "admin", Value: 0},
			{Name: "neg", Value: -1},
		},
	})
	if err != nil {
		t.Fatalf("CreateEnum: %v", err)
	}
	if !strings.Contains(enumDDL, "create enum `UserRole`") || !strings.Contains(enumDDL, "neg = -1") {
		t.Errorf("unexpected enum DDL: %q", enumDDL)
	}

	tblDDL, err := ir.FormatCanonicalDDL(&ir.CreateTableStmt{
		Name:        "orders",
		IfNotExists: true,
		Columns: []ir.ColumnDef{
			{Name: "tenant_id", Type: ir.TypeInt, TypeName: "int", NotNull: true, PrimaryKey: true},
			{Name: "order_id", Type: ir.TypeInt, TypeName: "int", PrimaryKey: true},
			{
				Name:       "user_id",
				Type:       ir.TypeInt,
				TypeName:   "int",
				Unique:     true,
				Default:    &ir.Literal{Value: int64(0), Type: ir.TypeInt},
				References: &ir.ForeignKey{Table: "users", Column: "id", OnDelete: "cascade"},
				CheckText:  "user_id > 0",
			},
		},
		PrimaryKeySegments: [][]string{{"tenant_id"}, {"order_id"}},
	})
	if err != nil {
		t.Fatalf("CreateTable: %v", err)
	}
	if strings.Contains(tblDDL, "if not exists") {
		t.Errorf("transient if not exists leaked into %q", tblDDL)
	}
	if !strings.Contains(tblDDL, "primary_key { tenant_id, order_id }") {
		t.Errorf("missing composite primary_key in %q", tblDDL)
	}
	if _, err := ir.FormatCanonicalDDL(&ir.CreateTableStmt{Name: "t"}); err == nil {
		t.Error("expected error for empty CreateTableStmt")
	}
	if _, err := ir.FormatCanonicalDDL(&ir.CreateEnumStmt{Name: "e"}); err == nil {
		t.Error("expected error for empty CreateEnumStmt")
	}
	if _, err := ir.FormatCanonicalDDL(&ir.CreateTypeStmt{Name: "ty"}); err == nil {
		t.Error("expected error for empty CreateTypeStmt")
	}
	if _, err := ir.FormatCanonicalDDL(&ir.CreateIndexStmt{Name: "i", Table: "t"}); err == nil {
		t.Error("expected error for empty CreateIndexStmt")
	}
	if _, err := ir.FormatCanonicalDDL(&ir.CreateViewStmt{Name: "v"}); err == nil {
		t.Error("expected error for empty CreateViewStmt")
	}
}

func TestFormatPipelineAllTransformsAndDepth(t *testing.T) {
	start := -2.0
	end := 1.0
	p := &ir.Pipeline{
		Explain: true,
		Analyze: true,
		Subquery: &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{{Name: "id", Type: ir.TypeInt}, {Name: "v", Type: ir.TypeFloat}},
				Rows: [][]ir.Expr{
					{
						&ir.Literal{Value: int64(1), Type: ir.TypeInt},
						&ir.Literal{Value: -1.5, Type: ir.TypeFloat},
					},
				},
			},
		},
		Transforms: []ir.Transform{
			&ir.Filter{Predicate: &ir.IsNull{Expr: &ir.ColumnRef{Name: "v", Segments: []string{"v"}}, Not: false}},
			&ir.Derive{Assignments: []ir.Assignment{{Name: "pos", Segments: []string{"pos"}, Value: &ir.Unary{
				Op:   token.TokenNot,
				Expr: &ir.Literal{Value: false, Type: ir.TypeBool},
			}}}},
			&ir.Sort{Fields: []ir.SortField{
				{Expr: &ir.ColumnRef{Name: "id", Segments: []string{"id"}}, Desc: true},
				{Expr: &ir.ColumnRef{Name: "v", Segments: []string{"v"}}, Desc: false},
			}},
			&ir.Window{
				Frame: &ir.WindowFrame{Kind: ir.FrameRange, Start: &start, End: &end},
				Assignments: []ir.Assignment{{Name: "s", Segments: []string{"s"}, Value: &ir.Call{
					Func: "std.sum",
					Args: []ir.CallArg{{Value: &ir.ColumnRef{Name: "v", Segments: []string{"v"}}}},
				}}},
			},
			&ir.Group{
				Keys: []ir.Assignment{
					{Name: "id", Segments: []string{"id"}, Value: &ir.ColumnRef{Name: "id", Segments: []string{"id"}}},
				},
				Body: &ir.Take{End: &ir.Literal{Value: int64(2), Type: ir.TypeInt}},
			},
			&ir.Join{
				Side:  ir.JoinLeft,
				Alias: "rhs",
				Relation: &ir.Pipeline{
					Source:         "information_schema.tables",
					SourceSegments: []string{"information_schema", "tables"},
				},
				On: &ir.Binary{
					Op:    token.TokenEq,
					Left:  &ir.RowRef{Which: "this"},
					Right: &ir.RowRef{Which: "that"},
				},
			},
			&ir.SetOp{Kind: "remove", Relation: &ir.Pipeline{Source: "other"}},
			&ir.SetOp{Kind: "intersect", Relation: &ir.Pipeline{Source: "other2"}},
			&ir.Take{Start: &ir.Literal{Value: int64(2), Type: ir.TypeInt}},
		},
	}
	got, err := ir.FormatPipeline(p)
	if err != nil {
		t.Fatalf("FormatPipeline: %v", err)
	}
	for _, wantSub := range []string{
		"explain analyze from (from [ { id = 1, v = -1.5 } ])",
		"filter v == null",
		"derive { pos = !false }",
		"sort { -id, v }",
		"window range:(-2)..1 (derive { s = sum v })",
		"group { id = id } (take 2)",
		"join side:left rhs = (from information_schema.tables) (this == that)",
		"remove (from other)",
		"intersect (from other2)",
		"take 2..",
	} {
		if !strings.Contains(got, wantSub) {
			t.Errorf("FormatPipeline missing %q in:\n%s", wantSub, got)
		}
	}

	// Depth guard prevents stack overflow on cyclic or excessively deep IR.
	var deep ir.Expr = &ir.Literal{Value: int64(1), Type: ir.TypeInt}
	for range 140 {
		deep = &ir.Unary{Op: token.TokenMinus, Expr: deep}
	}
	if _, err := ir.FormatExpr(deep); err == nil {
		t.Error("expected depth error for >128 nested Unary")
	}

	// Reject literal backtick inside identifiers in FormatExpr / FormatCanonicalDDL.
	if _, err := ir.FormatExpr(&ir.ColumnRef{Name: "a`b", Segments: []string{"a`b"}}); err == nil {
		t.Error("expected error for identifier containing backtick")
	}
	if _, err := ir.FormatCanonicalDDL(&ir.CreateTableStmt{
		Name:    "t`1",
		Columns: []ir.ColumnDef{{Name: "id", Type: ir.TypeInt, TypeName: "int"}},
	}); err == nil {
		t.Error("expected error for table name containing backtick")
	}

	// Multi-segment single primary_key { a.b } uses table-level primary_key clause.
	pkSegDDL, err := ir.FormatCanonicalDDL(&ir.CreateTableStmt{
		Name:               "t_pk",
		Columns:            []ir.ColumnDef{{Name: "a", Type: ir.TypeComposite, TypeName: "pair"}},
		PrimaryKeySegments: [][]string{{"a", "b"}},
	})
	if err != nil || !strings.Contains(pkSegDDL, "primary_key { a.b }") {
		t.Errorf("multi-segment PK DDL = %q, err=%v", pkSegDDL, err)
	}

	// Negative zero window bound formats as 0, not -0.
	negZero := math.Copysign(0, -1)
	winZero, err := ir.FormatPipeline(&ir.Pipeline{
		Source: "t",
		Transforms: []ir.Transform{
			&ir.Window{
				Frame:       &ir.WindowFrame{Kind: ir.FrameRows, Start: &negZero, End: &negZero},
				Assignments: []ir.Assignment{{Name: "s", Segments: []string{"s"}, Value: &ir.Call{Func: "std.count"}}},
			},
		},
	})
	if err != nil || strings.Contains(winZero, "-0") {
		t.Errorf("negative zero window bound = %q, err=%v", winZero, err)
	}

	// Preserve alias case when Select.Segments differs in case from ColumnRef.Segments.
	selCase, err := ir.FormatPipeline(&ir.Pipeline{
		Source: "t",
		Transforms: []ir.Transform{
			&ir.Select{
				Fields:   []ir.Expr{&ir.ColumnRef{Name: "id", Segments: []string{"id"}}},
				Names:    []string{"ID"},
				Segments: [][]string{{"ID"}},
			},
		},
	})
	if err != nil || selCase != "from t | select { `ID` = id }" {
		t.Errorf("select case = %q, err=%v", selCase, err)
	}

	// Cover CreateType, CreateIndex (expr/include/text), CreateView, Select, Search, and all binary ops.
	typeDDL, err := ir.FormatCanonicalDDL(&ir.CreateTypeStmt{
		Name:   "Addr",
		Fields: []ir.TypeField{{Name: "city", Type: ir.TypeText, TypeName: "text"}},
	})
	if err != nil || typeDDL != "create type `Addr` = { city = text }" {
		t.Fatalf("CreateType = %q, err=%v", typeDDL, err)
	}

	idxExprDDL, err := ir.FormatCanonicalDDL(&ir.CreateIndexStmt{
		Name:   "idx_expr",
		Table:  "users",
		Unique: true,
		Keys: []ir.IndexKey{
			{Expr: &ir.ColumnRef{Name: "id", Segments: []string{"id"}}},
			{Column: "name", Segments: []string{"name"}},
		},
		Include:         []string{"email"},
		IncludeSegments: [][]string{{"email"}},
	})
	if err != nil ||
		!strings.Contains(idxExprDDL, "create unique index idx_expr on users { (id), name } include { email }") {
		t.Fatalf("CreateIndex(expr) = %q, err=%v", idxExprDDL, err)
	}

	tidxDDL, err := ir.FormatCanonicalDDL(&ir.CreateIndexStmt{
		Name:      "tidx_docs",
		Table:     "docs",
		Keys:      []ir.IndexKey{{Column: "title", Segments: []string{"title"}}},
		IsText:    true,
		Tokenizer: "trigram",
	})
	if err != nil || tidxDDL != "create text index tidx_docs on docs { title } tokenizer:trigram" {
		t.Fatalf("CreateIndex(text) = %q, err=%v", tidxDDL, err)
	}

	viewDDL, err := ir.FormatCanonicalDDL(&ir.CreateViewStmt{
		Name:     "v1",
		Pipeline: &ir.Pipeline{Source: "users"},
	})
	if err != nil || viewDDL != "create view v1 = (from users)" {
		t.Fatalf("CreateView = %q, err=%v", viewDDL, err)
	}

	searchPipe, err := ir.FormatPipeline(&ir.Pipeline{
		Source: "docs",
		Transforms: []ir.Transform{
			&ir.Select{
				Fields: []ir.Expr{
					&ir.ColumnRef{Name: "docs.id", Segments: []string{"docs", "id"}},
					&ir.Literal{Value: int64(1), Type: ir.TypeInt},
				},
				Names: []string{"docs.id", "one"},
			},
			&ir.Join{
				Side:  ir.JoinAnti,
				Table: "users",
				On:    &ir.Literal{Value: true, Type: ir.TypeBool},
			},
			&ir.SearchTransform{
				Query:   &ir.Literal{Value: "go", Type: ir.TypeText},
				On:      []string{"title", "body"},
				Weights: []ir.SearchWeight{{Column: "title", Weight: 2}},
				Score:   "sc",
				Index:   "tidx_docs",
				Mode:    "strict",
			},
			&ir.Window{
				Frame: &ir.WindowFrame{Kind: ir.FrameRows, End: new(0.0)},
				Assignments: []ir.Assignment{
					{Name: "rn", Segments: []string{"rn"}, Value: &ir.Call{Func: "std.row_number"}},
				},
			},
			&ir.Window{
				Assignments: []ir.Assignment{{Name: "c", Segments: []string{"c"}, Value: &ir.Call{Func: "std.count"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("FormatPipeline(search/select/window): %v", err)
	}
	for _, sub := range []string{
		"select { `docs.id` = docs.id, one = 1 }",
		"join side:anti users (true)",
		`search "go" on:{title, body} weights:{title = 2} score:sc index:tidx_docs mode:strict`,
		"window expanding:true (derive { rn = row_number })",
		"derive { c = count }",
	} {
		if !strings.Contains(searchPipe, sub) {
			t.Errorf("missing %q in %q", sub, searchPipe)
		}
	}

	for _, op := range []token.Type{
		token.TokenOr, token.TokenAnd, token.TokenNeq, token.TokenLt,
		token.TokenLte, token.TokenGte, token.TokenRegex, token.TokenMinus,
		token.TokenSlash, token.TokenIntDiv, token.TokenPercent,
	} {
		if _, err := ir.FormatExpr(&ir.Binary{
			Op:    op,
			Left:  &ir.ColumnRef{Name: "a", Segments: []string{"a"}},
			Right: &ir.ColumnRef{Name: "b", Segments: []string{"b"}},
		}); err != nil {
			t.Errorf("FormatExpr(%s) err = %v", op, err)
		}
	}

	// FormatFString must not backslash-escape characters inside backtick identifiers.
	for _, colName := range []string{`a"b`, `a\b`} {
		got, err := ir.FormatExpr(&ir.FString{
			Parts: []ir.FStringPart{
				{Expr: &ir.Binary{
					Op:    token.TokenPlus,
					Left:  &ir.ColumnRef{Name: colName, Segments: []string{colName}, RootQuoted: true},
					Right: &ir.Literal{Value: int64(1), Type: ir.TypeInt},
				}},
			},
		})
		if err != nil {
			t.Fatalf("FormatExpr(FString backtick %q): %v", colName, err)
		}
		want := "f\"{`" + colName + "` + 1}\""
		if got != want {
			t.Errorf("FormatExpr(FString backtick %q) = %q, want %q", colName, got, want)
		}
	}

	// String literals containing backticks inside f-string interpolations must still escape `"` and `\`.
	for _, tc := range []struct {
		name string
		expr ir.Expr
		want string
	}{
		{
			name: "two_string_lits_with_backticks",
			expr: &ir.Call{
				Func: "std.coalesce",
				Args: []ir.CallArg{
					{Value: &ir.Literal{Value: "`", Type: ir.TypeText}},
					{Value: &ir.Literal{Value: "`", Type: ir.TypeText}},
				},
			},
			want: "f\"{coalesce \\\"`\\\" \\\"`\\\"}\"",
		},
		{
			name: "string_lit_with_backticks_and_quote",
			expr: &ir.Literal{Value: "`\"`", Type: ir.TypeText},
			want: "f\"{\\\"`\\\\\\\"`\\\"}\"",
		},
		{
			name: "string_lit_with_backticks_and_backslash",
			expr: &ir.Literal{Value: "`\\`", Type: ir.TypeText},
			want: "f\"{\\\"`\\\\\\\\`\\\"}\"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ir.FormatExpr(&ir.FString{
				Parts: []ir.FStringPart{{Expr: tc.expr}},
			})
			if err != nil {
				t.Fatalf("FormatExpr: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if _, lerr := syntax.TokenizeAll(got); lerr != nil {
				t.Errorf("TokenizeAll(%q) failed: %v", got, lerr)
			}
		})
	}
}

func TestFormatFStringKeywordsNestedQuotesAndBlobStreaming(t *testing.T) {
	t.Run("fstring_quotes_all_prql_keywords", func(t *testing.T) {
		for _, kw := range []string{"case", "delete", "let", "func", "create", "update", "begin"} {
			expr := &ir.FString{
				Parts: []ir.FStringPart{
					{Expr: &ir.ColumnRef{Segments: []string{kw}, RootQuoted: false}},
				},
			}
			got, err := ir.FormatExpr(expr)
			if err != nil {
				t.Fatalf("FormatExpr(%q): %v", kw, err)
			}
			want := "f\"{`" + kw + "`}\""
			if got != want {
				t.Errorf("FormatExpr keyword %q = %q, want %q", kw, got, want)
			}
			toks, err := syntax.TokenizeAll(got)
			if err != nil {
				t.Errorf("TokenizeAll(%q): %v", got, err)
				continue
			}
			if _, err := syntax.NewParser(toks).ParseExpression(token.PrecLowest); err != nil {
				t.Errorf("ParseExpression(%q): %v", got, err)
			}
		}
	})

	t.Run("nested_fstring_with_backtick_double_quote_roundtrips", func(t *testing.T) {
		cases := []struct {
			name string
			expr ir.Expr
		}{
			{
				name: "backtick_double_quote",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.ColumnRef{Segments: []string{`a"b`}, RootQuoted: true}},
					}}},
				}},
			},
			{
				name: "2deep_escaped_string_literal",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.Literal{Value: "a\"b\nc\\d", Type: ir.TypeText}},
					}}},
				}},
			},
			{
				name: "3deep_nested_fstring_with_literal",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.FString{Parts: []ir.FStringPart{
							{Expr: &ir.Literal{Value: "hi \"x\"\n\\y", Type: ir.TypeText}},
						}}},
					}}},
				}},
			},
			{
				name: "2deep_literal_with_single_quote",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.Literal{Value: "it's", Type: ir.TypeText}},
					}}},
				}},
			},
			{
				name: "2deep_backtick_with_single_quote",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.ColumnRef{Segments: []string{"a'b"}, RootQuoted: true}},
					}}},
				}},
			},
			{
				name: "3deep_inner_text_with_single_quote",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.FString{Parts: []ir.FStringPart{
							{Text: "it's"},
						}}},
					}}},
				}},
			},
			{
				name: "4deep_nested_fstring",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.FString{Parts: []ir.FStringPart{
							{Expr: &ir.FString{Parts: []ir.FStringPart{
								{Expr: &ir.ColumnRef{Segments: []string{"x"}}},
							}}},
						}}},
					}}},
				}},
			},
			{
				name: "fstring_triple_nested_backtick_double_quote",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.FString{Parts: []ir.FStringPart{
							{Expr: &ir.ColumnRef{Name: `a"b`, Segments: []string{`a"b`}}},
						}}},
					}}},
				}},
			},
			{
				name: "fstring_double_nested_backtick_both_quotes",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.FString{Parts: []ir.FStringPart{
						{Expr: &ir.ColumnRef{Name: `a"b'c`, Segments: []string{`a"b'c`}}},
					}}},
				}},
			},
			{
				name: "fstring_indirect_nested_backtick_double_quote",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.Call{
						Func: "coalesce",
						Args: []ir.CallArg{
							{Value: &ir.FString{Parts: []ir.FStringPart{
								{Expr: &ir.ColumnRef{Name: `a"b`, Segments: []string{`a"b`}}},
							}}},
							{Value: &ir.Literal{Value: "x", Type: ir.TypeText}},
						},
					}},
				}},
			},
			{
				name: "fstring_indirect_nested_single_quote_escaped_brace",
				expr: &ir.FString{Parts: []ir.FStringPart{
					{Expr: &ir.Call{
						Func: "coalesce",
						Args: []ir.CallArg{
							{Value: &ir.FString{Parts: []ir.FStringPart{
								{Expr: &ir.FString{Parts: []ir.FStringPart{
									{Text: "{"},
									{Expr: &ir.ColumnRef{Name: "x", Segments: []string{"x"}}},
									{Text: "}"},
								}}},
							}}},
							{Value: &ir.Literal{Value: "y", Type: ir.TypeText}},
						},
					}},
				}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := ir.FormatExpr(tc.expr)
				if err != nil {
					t.Fatalf("FormatExpr: %v", err)
				}
				toks, err := syntax.TokenizeAll(got)
				if err != nil {
					t.Fatalf("TokenizeAll(%q): %v", got, err)
				}
				if _, err := syntax.NewParser(toks).ParseExpression(token.PrecLowest); err != nil {
					t.Fatalf("ParseExpression(%q): %v", got, err)
				}
			})
		}
	})

	t.Run("format_blob_avoids_double_hex_alloc", func(t *testing.T) {
		data := make([]byte, 4096)
		for i := range data {
			data[i] = byte(i)
		}
		bl := &ir.BlobLit{Data: data, Type: ir.TypeBlob}
		allocs := testing.AllocsPerRun(5, func() {
			s, err := ir.FormatExpr(bl)
			if err != nil || len(s) != 2*len(data)+3 {
				t.Fatalf("FormatExpr(blob) len=%d err=%v", len(s), err)
			}
		})
		// Expect <= 2 allocs (strings.Builder backing buffer + optional string copy),
		// not 4+ from hex.EncodeToString + Builder growth.
		if allocs > 2 {
			t.Fatalf("FormatExpr(blob) allocs = %.1f, want <= 2", allocs)
		}
	})
}
