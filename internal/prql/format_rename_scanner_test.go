package prql_test

import (
	"errors"
	"io"
	"strings"
	"testing"

	"ghala.dev/internal/prql"
)

type roundTripSchema struct {
	tables map[string][]prql.Column
	enums  map[string]prql.EnumType
	comps  map[string][]prql.Column
}

func (s *roundTripSchema) Schema(name string) ([]prql.Column, error) {
	if cols, ok := s.tables[name]; ok {
		return cols, nil
	}
	return nil, errors.New("table not found: " + name)
}

func (s *roundTripSchema) UniqueConstraints(string) ([][]string, bool) { return nil, false }

func (s *roundTripSchema) Enum(name string) (prql.EnumType, bool) {
	e, ok := s.enums[strings.ToLower(name)]
	return e, ok
}

func (s *roundTripSchema) Composite(name string) ([]prql.Column, bool) {
	c, ok := s.comps[strings.ToLower(name)]
	return c, ok
}

func TestCanonicalDDLIdempotenceAndRootQuotedCollision(t *testing.T) {
	addrFields := []prql.Column{
		{Name: "city", Type: prql.TypeText, FieldID: 1},
		{Name: "zip", Type: prql.TypeInt, FieldID: 2},
	}
	dateFields := []prql.Column{
		{Name: "day", Type: prql.TypeInt, FieldID: 1},
		{Name: "now", Type: prql.TypeInt, FieldID: 2},
	}
	schema := &roundTripSchema{
		tables: map[string][]prql.Column{
			"users": {
				{Name: "id", Type: prql.TypeInt, PrimaryKey: true},
				{Name: "email", Type: prql.TypeText, Unique: true},
				{Name: "title", Type: prql.TypeText},
				{Name: "body", Type: prql.TypeText},
				{Name: "addr", Type: prql.TypeComposite, TypeName: "address", Fields: addrFields},
				{Name: "date", Type: prql.TypeComposite, TypeName: "datebox", Fields: dateFields},
				{Name: "UserName", Type: prql.TypeText},
				{Name: "UserID", Type: prql.TypeInt},
				{Name: "first name", Type: prql.TypeText},
			},
			"docs": {
				{Name: "id", Type: prql.TypeInt, PrimaryKey: true},
				{Name: "title", Type: prql.TypeText},
			},
		},
		enums: map[string]prql.EnumType{
			"userrole":   {ID: 1, Members: []prql.EnumMember{{Name: "admin", Value: 0}}},
			"quotedenum": {ID: 2, Members: []prql.EnumMember{{Name: "active", Value: 0}, {Name: "inactive", Value: 1}}},
		},
		comps: map[string][]prql.Column{
			"address": addrFields,
			"datebox": dateFields,
		},
	}

	ddls := []string{
		`create enum ` + "`Role`" + ` { admin = 0, guest = -1 }`,
		`create type ` + "`Address`" + ` = { street = text, zip = int }`,
		`create table if not exists ` + "`Users`" + ` {
			id = int autoincrement primary_key not_null,
			` + "`create`" + ` = text unique default ("x") check (` + "`create`" + ` != ""),
			parent_id = int references users(id) on delete set null,
			` + "`date`" + ` = datebox check (` + "`date`" + `.now > 0)
		}`,
		`create table if not exists items { a = int, b = int, primary_key { a, b } }`,
		`create unique index if not exists on users { (text.lower email), addr.zip } include { title }`,
		`create text index if not exists idx_docs on users { title, body } tokenizer:trigram`,
		`create or replace view v_summary = (
			from users
			| join side:semi docs (==id)
			| filter ` + "`date`" + `.day > 0 && title ~ "go"
			| derive { lower_email = (text.lower email) }
			| sort { -id }
			| take 1..10
		)`,
		`create view v_join_qualifiers = (
			from users
			| join docs (this.email == that.title)
			| join u2 = users (this.id == u2.id)
			| select { users.id, docs.title, u2_email = u2.email }
		)`,
		`create view v_from_alias = (
			from u = users
			| select { u.id, u.email }
		)`,
		`create view v_select_dot_alias = (
			from users
			| join docs (==id)
			| select { ` + "`docs.title`" + ` = docs.title }
			| select { ` + "`docs.title`" + ` }
		)`,
		`create enum ` + "`QuotedEnum`" + ` { active = 0, inactive = 1 }`,
		`create view v_quoted_enum = (
			from users
			| filter id > 0
			| derive { e = ` + "`QuotedEnum`" + `.active }
		)`,
		`create view v_fstrings_and_alias = (
			from users
			| filter f"{UserID}" == "1"
			| select { ` + "`ID`" + ` = id, s1 = f"hi {UserName}", s2 = f"hi {` + "`first name`" + `}", s3 = f"v={1 + 2}" }
		)`,
		`create view v_win_agg = (
			from users
			| sort { id }
			| window expanding:true (derive { running = sum id })
			| group { addr.city } (aggregate { cnt = count, avg_id = (sum id) / count })
		)`,
		`create view v_search_setop = (
			from users
			| search "hello" on:{title, body} weights:{title = 2.0, body = 1.0} score:s index:idx_docs mode:strict
			| select { id, s }
			| append by:name (from docs | select { id, title })
		)`,
	}

	for i, src := range ddls {
		t.Run(strings.Fields(src)[0]+"_"+string(rune('a'+i)), func(t *testing.T) {
			stmts, err := prql.ParseStatements(src)
			if err != nil {
				t.Fatalf("ParseStatements(%q): %v", src, err)
			}
			lowered1, err := prql.Lower(stmts[0], schema)
			if err != nil {
				t.Fatalf("Lower1(%q): %v", src, err)
			}
			canon1, err := prql.FormatCanonicalDDL(lowered1)
			if err != nil {
				t.Fatalf("FormatCanonicalDDL1(%q): %v", src, err)
			}

			stmts2, err := prql.ParseStatements(canon1)
			if err != nil {
				t.Fatalf("ParseStatements(canon1=%q): %v", canon1, err)
			}
			lowered2, err := prql.Lower(stmts2[0], schema)
			if err != nil {
				t.Fatalf("Lower2(%q): %v", canon1, err)
			}
			canon2, err := prql.FormatCanonicalDDL(lowered2)
			if err != nil {
				t.Fatalf("FormatCanonicalDDL2(%q): %v", canon1, err)
			}
			if canon1 != canon2 {
				t.Errorf("non-idempotent canonical DDL:\ncanon1: %s\ncanon2: %s", canon1, canon2)
			}
			if cv1, ok := lowered1.(*prql.CreateViewStmt); ok {
				cv2 := lowered2.(*prql.CreateViewStmt)
				for ti, tr := range cv1.Pipeline.Transforms {
					j1, ok := tr.(*prql.Join)
					if !ok {
						continue
					}
					j2 := cv2.Pipeline.Transforms[ti].(*prql.Join)
					b1, ok1 := j1.On.(*prql.Binary)
					b2, ok2 := j2.On.(*prql.Binary)
					if ok1 && ok2 {
						l1, lok1 := b1.Left.(*prql.ColumnRef)
						l2, lok2 := b2.Left.(*prql.ColumnRef)
						r1, rok1 := b1.Right.(*prql.ColumnRef)
						r2, rok2 := b2.Right.(*prql.ColumnRef)
						if lok1 && lok2 && l1.Index != l2.Index {
							t.Errorf("join[%d] left Index mismatch: %d vs %d", ti, l1.Index, l2.Index)
						}
						if rok1 && rok2 && r1.Index != r2.Index {
							t.Errorf("join[%d] right Index mismatch: %d vs %d", ti, r1.Index, r2.Index)
						}
					}
				}
			}
		})
	}

	// Verify let-bound relation in `from` and `join` preserves qualifier on canonical reload.
	comp := prql.NewCompiler()
	for _, s := range []string{
		`let active_docs = (from docs | select { id, title })`,
		`create view v_let_join_alias = (from active_docs | join active_docs (this.id == active_docs.id) | select { active_docs.title })`,
	} {
		ps, err := prql.ParseStatements(s)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		st, err := comp.Lower(ps[0], schema)
		if err != nil {
			t.Fatalf("lower %q: %v", s, err)
		}
		if cv, ok := st.(*prql.CreateViewStmt); ok {
			canon, err := prql.FormatCanonicalDDL(cv)
			if err != nil {
				t.Fatalf("FormatCanonicalDDL: %v", err)
			}
			stmts2, err := prql.ParseStatements(canon)
			if err != nil {
				t.Fatalf("reparse %q: %v", canon, err)
			}
			st2, err := prql.Lower(stmts2[0], schema)
			if err != nil {
				t.Fatalf("relower %q: %v", canon, err)
			}
			canon2, err := prql.FormatCanonicalDDL(st2)
			if err != nil {
				t.Fatalf("reformat: %v", err)
			}
			if canon != canon2 {
				t.Errorf("let-relation view non-idempotent:\ncanon1: %s\ncanon2: %s", canon, canon2)
			}
		}
	}

	// Simulate a schema reload where a new `create enum` collides with an
	// existing composite column name (`addr`), verifying both quoted-root
	// preservation and safe re-lowering of prior unquoted views.
	reloaded := &roundTripSchema{
		tables: schema.tables,
		enums: map[string]prql.EnumType{
			"userrole": schema.enums["userrole"],
			"addr":     {ID: 99, Members: []prql.EnumMember{{Name: "zip", Value: 1}}},
		},
		comps: schema.comps,
	}
	for _, viewSrc := range []string{
		"create view v_quoted_addr = (from users | select { `addr`.zip })",
		"create view v_unquoted_addr = (from users | select { addr.city })",
	} {
		ps1, err := prql.ParseStatements(viewSrc)
		if err != nil {
			t.Fatalf("parse %q: %v", viewSrc, err)
		}
		l1, err := prql.Lower(ps1[0], schema)
		if err != nil {
			t.Fatalf("lower1 %q: %v", viewSrc, err)
		}
		c1, err := prql.FormatCanonicalDDL(l1)
		if err != nil {
			t.Fatalf("format1 %q: %v", viewSrc, err)
		}
		ps2, err := prql.ParseStatements(c1)
		if err != nil {
			t.Fatalf("parse2 %q: %v", c1, err)
		}
		l2, err := prql.Lower(ps2[0], reloaded)
		if err != nil {
			t.Fatalf("lower2 against reloaded %q: %v", c1, err)
		}
		c2, err := prql.FormatCanonicalDDL(l2)
		if err != nil {
			t.Fatalf("format2 %q: %v", c1, err)
		}
		ps3, err := prql.ParseStatements(c2)
		if err != nil {
			t.Fatalf("parse3 %q: %v", c2, err)
		}
		l3, err := prql.Lower(ps3[0], reloaded)
		if err != nil {
			t.Fatalf("lower3 %q: %v", c2, err)
		}
		c3, err := prql.FormatCanonicalDDL(l3)
		if err != nil {
			t.Fatalf("format3 %q: %v", c2, err)
		}
		if c2 != c3 {
			t.Errorf("non-idempotent after enum addition: c2=%q c3=%q", c2, c3)
		}
	}

	// Verify let-inlined view produces self-contained CanonicalQuery.
	c := prql.NewCompiler()
	for _, s := range []string{
		`let min_id = 5`,
		`let active = (from users | filter id >= min_id | select { id, email })`,
		`create view v_inlined = (from active | take 3)`,
	} {
		ps, err := prql.ParseStatements(s)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		st, err := c.Lower(ps[0], schema)
		if err != nil {
			t.Fatalf("lower %q: %v", s, err)
		}
		if cv, ok := st.(*prql.CreateViewStmt); ok {
			if cv.CanonicalQuery == "" || strings.Contains(cv.CanonicalQuery, "min_id") ||
				strings.Contains(cv.CanonicalQuery, "from active |") {
				t.Errorf("CanonicalQuery not self-contained: %q", cv.CanonicalQuery)
			}
			canon, err := prql.FormatCanonicalDDL(cv)
			if err != nil {
				t.Fatalf("FormatCanonicalDDL(view): %v", err)
			}
			// Must compile in a fresh Compiler without any let bindings.
			if _, err := prql.Compile(canon, schema); err != nil {
				t.Errorf("fresh Compile(%q) failed: %v", canon, err)
			}
		}
	}
}

func TestRenameColumnInExprASTSafe(t *testing.T) {
	tests := []struct {
		name   string
		expr   string
		oldCol string
		newCol string
		want   string
	}{
		{"composite_root", "oldCol.zip == 10001", "oldCol", "newCol", "`newCol`.zip == 10001"},
		{"composite_root_lower", "oldcol.zip == 10001", "oldcol", "newcol", "newcol.zip == 10001"},
		{"composite_subfield_untouched", "other.oldcol == 1", "oldcol", "newcol", "other.oldcol == 1"},
		{"enum_member_untouched", "myenum.oldcol == status", "oldcol", "newcol", "myenum.oldcol == status"},
		{"tuple_key_untouched", "{ oldcol = 1, a = oldcol }", "oldcol", "newcol", "{ oldcol = 1, a = newcol }"},
		{"named_arg_untouched", "search_fn score:oldcol", "oldcol", "newcol", "search_fn score:newcol"},
		{"string_untouched", `oldcol == "oldcol"`, "oldcol", "newcol", `newcol == "oldcol"`},
		{"keyword_quoting", "oldcol > 0", "oldcol", "create", "`create` > 0"},
		{"builtin_prefix_root_quoted", "oldcol.now > 0", "oldcol", "date", "`date`.now > 0"},
		{"nullary_math_pi_untouched", "math > math.pi", "math", "score", "score > math.pi"},
		{"this_qualified", "this.oldcol > 0", "oldcol", "newcol", "this.newcol > 0"},
		{"excluded_qualified", "excluded.oldcol > oldcol", "oldcol", "newcol", "excluded.newcol > newcol"},
		{"fstring_interp", `f"v={oldcol}"`, "oldcol", "newcol", `f"v={newcol}"`},
		{"fstring_trailing_comment", `f"v={oldcol}" # {oldcol}`, "oldcol", "newcol", `f"v={newcol}" # {oldcol}`},
		{"fstring_keyword_ident", `f"v={oldcol}"`, "oldcol", "create", `f"v={create}"`},
		{"fstring_nonplain_ident", `f"v={oldcol}"`, "oldcol", "first name", "f\"v={`first name`}\""},
		{"fstring_complex_expr", `f"v={oldcol + 1}"`, "oldcol", "newcol", `f"v={newcol + 1}"`},
		{"fstring_complex_quoted_target", `f"v={oldcol + 1}"`, "oldcol", "first name", "f\"v={`first name` + 1}\""},
		{
			"fstring_escaped_nested_quotes",
			`f"{coalesce oldcol \"anon\"}"`,
			"oldcol",
			"newcol",
			`f"{coalesce newcol \"anon\"}"`,
		},
		{
			"fstring_unescaped_nested_quotes",
			`f"{coalesce oldcol "anon"}"`,
			"oldcol",
			"newcol",
			`f"{coalesce newcol "anon"}"`,
		},
		{"fstring_literal_kw_rename", `f"v={oldcol}"`, "oldcol", "true", "f\"v={`true`}\""},
		{"fstring_comment_brace", "f\"{oldcol # }\n + 1}\"", "oldcol", "newcol", "f\"{newcol # }\n + 1}\""},
		{"fstring_literal_unicode_escape", `f"\u{1F600} {oldcol}"`, "oldcol", "newcol", `f"\u{1F600} {newcol}"`},
		{"fstring_literal_unicode_escape_match", `f"\u{CAFE}"`, "cafe", "tea", `f"\u{CAFE}"`},
		{
			"fstring_outer_esc_with_comment_and_raw",
			"f\"{coalesce oldcol \\\"anon\\\" + r'a\\b' # }\n + 1}\"",
			"oldcol",
			"newcol",
			"f\"{coalesce newcol \\\"anon\\\" + r'a\\b' # }\n + 1}\"",
		},
		{
			"fstring_cross_quote_outer_esc_1",
			`f"{coalesce oldcol \'anon\'}"`,
			"oldcol",
			"newcol",
			`f"{coalesce newcol \'anon\'}"`,
		},
		{
			"fstring_cross_quote_outer_esc_2",
			`f'{coalesce oldcol \"anon\"}'`,
			"oldcol",
			"newcol",
			`f'{coalesce newcol \"anon\"}'`,
		},
		{
			"fstring_utf8_after_backslash_and_hex",
			`f"{coalesce oldcol \"\x41é\"}"`,
			"oldcol",
			"newcol",
			`f"{coalesce newcol \"\x41é\"}"`,
		},
		{
			"fstring_rename_backtick_quote_complex",
			`f"v={oldcol + 1}"`,
			"oldcol",
			`a"b`,
			"f\"v={`a\"b` + 1}\"",
		},
		{
			"fstring_rename_backtick_backslash_complex",
			`f"v={oldcol + 1}"`,
			"oldcol",
			`a\b`,
			"f\"v={`a\\b` + 1}\"",
		},
		{
			"fstring_outer_hex_braces_preserved",
			`f"\x7boldcol\x7d {oldcol}"`,
			"oldcol",
			"newcol",
			`f"\x7boldcol\x7d {newcol}"`,
		},
		{"unicode_kelvin_ident", "Kelvin > 0", "kelvin", "temp", "temp > 0"},
		{
			"array_tuple_case_range_lambda",
			"case [ (in (1..10) oldcol) => [oldcol, (oldcol -> oldcol + 1)] ]",
			"oldcol",
			"newcol",
			"case [ (in (1..10) newcol) => [newcol, (oldcol -> oldcol + 1)] ]",
		},
		{`date_diff_unit_preserved`, `date.diff "day" oldcol other`, "day", "d2", `date.diff "day" oldcol other`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := prql.RenameColumnInExpr(tt.expr, tt.oldCol, tt.newCol)
			if err != nil {
				t.Fatalf("RenameColumnInExpr(%q): %v", tt.expr, err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}

	if _, err := prql.RenameColumnInExpr("a > 0", "", "b"); err == nil {
		t.Error("expected error for empty oldCol")
	}
	if _, err := prql.RenameColumnInExpr("1 > 0", "age", "a`b"); err == nil {
		t.Error("expected error for newCol containing backtick even when unmatched")
	}
	if _, err := prql.RenameColumnInExpr("invalid ===", "a", "b"); err == nil {
		t.Error("expected error for invalid expression")
	}
	s, err := prql.FormatExpr(&prql.Literal{Value: int64(7), Type: prql.TypeInt})
	if err != nil || s != "7" {
		t.Errorf("prql.FormatExpr = %q, err=%v", s, err)
	}
	ce, err := prql.CompileExpr("age > 0", []prql.Column{{Name: "age", Type: prql.TypeInt}})
	if err != nil || ce == nil {
		t.Errorf("prql.CompileExpr err=%v", err)
	}
}

type byteChunkReader struct {
	data  string
	chunk int
}

func (r *byteChunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.chunk, len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func TestStatementScannerStreamingAndEdgeCases(t *testing.T) {
	script := `
# leading comment; should not split
create table t {
  id = int primary_key,
  note = text
};
insert t [ { id = 1, note = "a;b\n#notacomment" }, { id = 2, note = 'c;d' } ]
| returning { id }
insert t [ { id = 3, note = """line1
line2;still string""" } ]
from t
| filter note ~ "x"
| select { id }
create view v = (
  from t
  filter id > 0
)
insert t [ { id = 4, ` + "`a;b`" + ` = x"00ff" } ]
`
	sc := prql.NewStatementScanner(&byteChunkReader{data: script, chunk: 7}, 0)
	var got []string
	for sc.Scan() {
		got = append(got, sc.Text())
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("Scan err = %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("got %d statements, want 6:\n%q", len(got), got)
	}
	for i, stmt := range got {
		if _, err := prql.ParseStatements(stmt); err != nil {
			t.Errorf("stmt[%d] %q failed to parse: %v", i, stmt, err)
		}
	}

	// Enforce maxStmtBytes limit.
	tooBig := `insert t [ { b = x"` + strings.Repeat("aa", 1024) + `" } ]`
	scSmall := prql.NewStatementScanner(strings.NewReader(tooBig), 512)
	if scSmall.Scan() {
		t.Fatal("expected Scan() false when statement exceeds maxStmtBytes")
	}
	if scSmall.Err() == nil {
		t.Fatal("expected error when statement exceeds maxStmtBytes")
	}

	// Large statement accepted when maxStmtBytes accommodates it.
	scLarge := prql.NewStatementScanner(strings.NewReader(tooBig), 4096)
	if !scLarge.Scan() || scLarge.Err() != nil {
		t.Fatalf("large Scan failed: err=%v", scLarge.Err())
	}

	// Reject invalid UTF-8, unterminated strings, and unclosed brackets.
	for _, bad := range []string{
		"insert t [ { a = \"\xff\" } ]",
		"insert t [ { a = \"unterminated } ]",
		"insert t [ { a = r\"line1\nline2\" } ]",
		"insert t [ { a = x\"0\" } ]",
		"insert t [ { a = s\"sql\" } ]",
		"insert t [ { `` = 1 } ]",
		"create table t { id = int",
		"create table t }",
	} {
		badSc := prql.NewStatementScanner(strings.NewReader(bad), 0)
		for badSc.Scan() {
		}
		if badSc.Err() == nil {
			t.Errorf("expected error for malformed input %q", bad)
		}
	}

	// Line continuation `\` and multiline pipeline/comments inside statements.
	cont := "create table t {\n\\ id = int\n}\nexplain analyze from t # comment\nfilter id > 0\nbegin\n"
	scCont := prql.NewStatementScanner(strings.NewReader(cont), 0)
	var contStmts []string
	for scCont.Scan() {
		contStmts = append(contStmts, scCont.Text())
	}
	if scCont.Err() != nil || len(contStmts) != 3 {
		t.Fatalf("line continuation scan: len=%d err=%v stmts=%q", len(contStmts), scCont.Err(), contStmts)
	}

	// End-to-end FString with unescaped nested string literal & semicolon across StatementScanner -> Compile -> Format.
	nestedInput := `from users | select { s = f"{coalesce name "a;b"}" };` + "\n"
	scNested := prql.NewStatementScanner(strings.NewReader(nestedInput), 0)
	var nestedStmts []string
	for scNested.Scan() {
		nestedStmts = append(nestedStmts, scNested.Text())
	}
	wantNested := `from users | select { s = f"{coalesce name "a;b"}" }`
	if scNested.Err() != nil || len(nestedStmts) != 1 || nestedStmts[0] != wantNested {
		t.Fatalf("nested fstring scan = (%q, %v)", nestedStmts, scNested.Err())
	}
	cat := &roundTripSchema{
		tables: map[string][]prql.Column{
			"users": {{Name: "name", Type: prql.TypeText}},
		},
	}
	if _, err := prql.CompileQuery(nestedStmts[0], cat); err != nil {
		t.Fatalf("CompileQuery(%q): %v", nestedStmts[0], err)
	}

	// StatementScanner must decode \xhh / \u{...} escapes inside f-string depth > 0.
	hexEscInput := `from users | select { s = f"{coalesce name \"\x22}" };` + "\n" +
		`from users | select { s = f"{coalesce name \"\u{22}}" };` + "\n" +
		`from users | select { s = f"{coalesce name \"\x5c\"\"}" };` + "\n" +
		`from users | select { s = f"{coalesce name \x22};x\x22}" };` + "\n"
	scHex := prql.NewStatementScanner(strings.NewReader(hexEscInput), 0)
	var hexStmts []string
	for scHex.Scan() {
		hexStmts = append(hexStmts, scHex.Text())
	}
	if scHex.Err() != nil || len(hexStmts) != 4 {
		t.Fatalf("fstring hex/unicode escape scan = (%d stmts, err=%v): %q", len(hexStmts), scHex.Err(), hexStmts)
	}

	// Nil reader returns an explicit error without panicking.
	nilSc := prql.NewStatementScanner(nil, 0)
	if nilSc.Scan() || nilSc.Err() == nil {
		t.Fatal("expected error for nil reader")
	}

	// Pipeline lines beginning with non-statement words stay part of one pipeline statement.
	for _, word := range []string{"prql", "module", "import", "internal", "flush", "into"} {
		src := "from items\n" + word + " { id }\n"
		sc := prql.NewStatementScanner(strings.NewReader(src), 0)
		var got []string
		for sc.Scan() {
			got = append(got, sc.Text())
		}
		if sc.Err() != nil || len(got) != 1 {
			t.Fatalf("scanner split pipeline on %q: stmts=%q err=%v", word, got, sc.Err())
		}
	}
}

func TestFormatAndRenameConcurrencyRace(t *testing.T) {
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			for range 20 {
				if id := prql.FormatIdent("UserRole"); id != "`UserRole`" {
					errs <- errors.New("unexpected FormatIdent: " + id)
					return
				}
				got, err := prql.RenameColumnInExpr("old.zip + old", "old", "new")
				if err != nil || got != "new.zip + new" {
					errs <- errors.New("unexpected RenameColumnInExpr")
					return
				}
			}
			errs <- nil
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}
