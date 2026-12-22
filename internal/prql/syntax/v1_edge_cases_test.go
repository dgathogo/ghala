package syntax

import (
	"errors"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/prql/token"
)

func TestV1CallNameIterativeAndDepth(t *testing.T) {
	// 1. callName must be iterative with O(1) string builder allocations, not O(N^2) recursive concats.
	var expr Expr = &IdentExpr{Name: "a"}
	for range 500 {
		expr = &FieldAccessExpr{Parent: expr, Field: "a"}
	}
	allocs := testing.AllocsPerRun(10, func() {
		name, segs, ok := callName(expr)
		if !ok || len(segs) != 501 || len(name) != 1001 {
			t.Fatalf("callName unexpected result ok=%v len(segs)=%d len(name)=%d", ok, len(segs), len(name))
		}
	})
	if allocs > 10 {
		t.Fatalf("callName allocated %.0f times for 501 segments; want iterative O(1) allocations", allocs)
	}

	// 2. Dotted field-access chains exceeding MaxASTDepth must be rejected rather than overflowing stack.
	deepChain := strings.Repeat("a.", MaxASTDepth+10) + "a"
	if _, err := ParseExpr(deepChain + " x"); err == nil {
		t.Error("expected MaxASTDepth error for deep dotted call expression")
	}
	if _, err := ParsePipeline("1 | " + deepChain); err == nil {
		t.Error("expected MaxASTDepth error for deep dotted pipe target")
	}
}

func TestV1StatementEndEnforcement(t *testing.T) {
	badMulti := []string{
		`begin readonly`,
		`rollback sp1`,
		`alter table t add c = int not null`,
		`create text index on docs { title } include { body }`,
		`create index on t { a } tokenizer:words`,
		`begin commit`,
		`create table a { id = int } create table b { id = int }`,
		`create enum E { a = 0 } extra`,
		`create type T = { a = int } extra`,
		`create table t { a = int } extra`,
		`alter table t drop column c extra`,
		`alter table t rename to t2 extra`,
		`alter table t rename column c to c2 extra`,
		`drop table t extra`,
		`drop view v extra`,
		`drop index idx extra`,
		`drop type T extra`,
		`drop enum E extra`,
		`let x = 1 extra`,
		`checkpoint extra`,
		`vacuum extra`,
		`commit extra`,
		`savepoint s1 extra`,
		`release savepoint s1 extra`,
		`backup to "a.db" extra`,
	}
	for _, q := range badMulti {
		if _, err := ParseStatements(q); err == nil {
			t.Errorf("ParseStatements(%q) succeeded, want parse error", q)
		}
		if _, err := ParseStatement(q); err == nil {
			t.Errorf("ParseStatement(%q) succeeded, want parse error", q)
		}
	}

	// Single-statement entry points must also reject multiple separated statements.
	if _, err := ParseDDL(`create table a { id = int }; create table b { id = int }`); err == nil {
		t.Error("ParseDDL accepted multiple statements")
	}
	if _, err := ParseStatement("from a\nfrom b"); err == nil {
		t.Error("ParseStatement accepted multiple statements")
	}
	if _, err := ParseDML("insert a [ { id = 1 } ]; insert b [ { id = 2 } ]"); err == nil {
		t.Error("ParseDML accepted multiple statements")
	}
}

func TestV1MultilineReturning(t *testing.T) {
	queries := []string{
		"from users\n| filter id == 1\n| update { name = \"x\" }\n| returning { id }",
		"insert users [ { id = 1 } ]\n| returning { id }",
		"from src | insert dst\n| returning { id }",
		"from users | delete\n| returning { id }",
	}
	for _, q := range queries {
		stmts, err := ParseStatements(q)
		if err != nil {
			t.Fatalf("ParseStatements(%q) err = %v", q, err)
		}
		if len(stmts) != 1 {
			t.Fatalf("ParseStatements(%q) got %d statements, want 1", q, len(stmts))
		}
		if !stmts[0].ReturnsRows() {
			t.Errorf("ParseStatements(%q) stmt.ReturnsRows() = false, want true", q)
		}
	}

	// Semicolon separates statements rather than attaching returning.
	stmts, err := ParseStatements("insert users [ { id = 1 } ]; returning { id }")
	if err != nil {
		t.Fatalf("ParseStatements(semicolon) err = %v", err)
	}
	if len(stmts) != 2 || stmts[0].ReturnsRows() {
		t.Fatalf("expected 2 statements with ReturnsRows()==false on insert, got len=%d returnsRows=%v",
			len(stmts), stmts[0].ReturnsRows())
	}
}

func TestV1MultilineParenPipelines(t *testing.T) {
	for _, expr := range []string{
		"(from users\n filter a == 1 | take 5)",
		"(from users\n | filter a == 1 | take 5)",
	} {
		if _, err := ParseExpr(expr); err != nil {
			t.Errorf("ParseExpr(%q) err = %v", expr, err)
		}
	}

	for _, script := range []string{
		"create view v = (\n from users\n filter a == 1 | take 5\n)",
		"let v = (\n from users\n | filter a == 1 | take 5\n)",
	} {
		stmts, err := ParseStatements(script)
		if err != nil || len(stmts) != 1 {
			t.Errorf("ParseStatements(%q) err=%v len=%d", script, err, len(stmts))
		}
	}
}

func TestV1PoolCapAfterLargeDump(t *testing.T) {
	// A huge multi-statement script that grows the token slice past MaxQueryBytes/4+14
	// must not park that oversized slice in tokenBufPool.
	maxCap := MaxQueryBytes/4 + 14
	huge := strings.Repeat("begin;", maxCap+1000)
	stmts, err := ParseStatementsWithLimit(huge, len(huge)+1024)
	if err != nil || len(stmts) != maxCap+1000 {
		t.Fatalf("ParseStatementsWithLimit err=%v len=%d", err, len(stmts))
	}
	toks, bufp, err := acquireTokens("begin")
	if err != nil {
		t.Fatal(err)
	}
	gotCap := cap(toks)
	tokenBufPool.Put(bufp)
	if gotCap > maxCap {
		t.Fatalf("acquired pooled slice with cap=%d > maxPooledTokens=%d", gotCap, maxCap)
	}
}

func TestV1CaseLinearTime(t *testing.T) {
	var b strings.Builder
	b.WriteString("case [")
	for range 40000 {
		b.WriteString("a => 1, ")
	}
	b.WriteString("true => 0]")

	start := time.Now()
	expr, err := ParseExpr(b.String())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ParseExpr(40k case) err = %v", err)
	}
	ce, ok := expr.(*CaseExpr)
	if !ok || len(ce.Branches) != 40001 {
		t.Fatalf("unexpected CaseExpr: %T len=%d", expr, len(ce.Branches))
	}
	if elapsed > 15*time.Second {
		t.Fatalf("ParseExpr(40k case) took %v, expected linear O(N) < 15s", elapsed)
	}
}

func TestV1ParserEdgeCases(t *testing.T) {
	// TokenMinus and TokenEq in multiline paren continuation.
	for _, expr := range []string{"(a\n - b)", "(a\n == b)"} {
		if _, err := ParseExpr(expr); err != nil {
			t.Errorf("ParseExpr(%q) err = %v", expr, err)
		}
	}

	// Multiline check (...) in column definition.
	stmt, err := ParseDDL("create table t { age = int check (\n age >= 0\n && age <= 150\n) }")
	if err != nil {
		t.Fatalf("multiline check err = %v", err)
	}
	if tbl := stmt.(*CreateTableStmt); tbl.Columns[0].Check == nil {
		t.Fatal("expected parsed Check AST on multiline check")
	}

	// Quoted contextual keywords (`column`, `do`).
	s1, err := ParseDDL("alter table t drop column `column`")
	if err != nil {
		t.Fatalf("alter drop column `column` err = %v", err)
	}
	if alt := s1.(*AlterTableStmt); alt.Drop != "column" || !alt.DropQuoted {
		t.Fatalf("alt = %#v, want Drop=column DropQuoted=true", alt)
	}
	s2, err := ParseDDL("alter table t rename column `column` to c2")
	if err != nil {
		t.Fatalf("alter rename column `column` err = %v", err)
	}
	if alt := s2.(*AlterTableStmt); alt.Rename == nil || alt.Rename.Column != "column" || !alt.Rename.ColumnQuoted {
		t.Fatalf("alt = %#v, want Rename.Column=column Rename.ColumnQuoted=true", alt)
	}
	if sRel, err := ParseStatement("release savepoint `savepoint`"); err != nil {
		t.Fatalf("release savepoint `savepoint` err = %v", err)
	} else if rel := sRel.(*ReleaseStmt); rel.Name != "savepoint" || !rel.Quoted {
		t.Fatalf("rel = %#v, want Name=savepoint Quoted=true", rel)
	}
	if _, err := ParseDDL("alter table t drop COLUMN c"); err != nil {
		t.Fatalf("uppercase COLUMN in drop err = %v", err)
	}
	if _, err := ParseStatement("release SAVEPOINT sp1"); err != nil {
		t.Fatalf("uppercase SAVEPOINT in release err = %v", err)
	}
	for _, bad := range []string{
		"alter table t drop `column`",
		"alter table t rename `column` to c2",
		"alter table t rename `to` to c2",
		"release `savepoint`",
	} {
		if _, err := ParseStatement(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
	s3, err := ParseStatement("insert t [ { `do` = 1 } ] on conflict `do` do nothing")
	if err != nil {
		t.Fatalf("on conflict `do` err = %v", err)
	}
	if ins := s3.(*InsertStmt); ins.Conflict == nil || len(ins.Conflict.Targets) != 1 ||
		len(ins.Conflict.Targets[0]) != 1 || ins.Conflict.Targets[0][0].Name != "do" ||
		!ins.Conflict.Targets[0][0].Quoted {
		t.Fatalf("conflict = %#v, want quoted target 'do'", ins.Conflict)
	}

	// `create index on on { id }` disambiguation.
	idx1, err := ParseDDL("create index on on { id }")
	if err != nil {
		t.Fatalf("create index on on err = %v", err)
	}
	if ci := idx1.(*CreateIndexStmt); ci.Name != "" || ci.Table != "on" {
		t.Fatalf("got Name=%q Table=%q, want Name=\"\" Table=\"on\"", ci.Name, ci.Table)
	}
	idx2, err := ParseDDL("create index `on` on on { id }")
	if err != nil {
		t.Fatalf("create index `on` on on err = %v", err)
	}
	if ci := idx2.(*CreateIndexStmt); ci.Name != "on" || !ci.NameQuoted || ci.Table != "on" {
		t.Fatalf("got %#v, want Name=on NameQuoted=true Table=on", ci)
	}
	idx3, err := ParseDDL("create index on on t { id }")
	if err != nil {
		t.Fatalf("create index on on t err = %v", err)
	}
	if ci := idx3.(*CreateIndexStmt); ci.Name != "on" || ci.Table != "t" {
		t.Fatalf("got Name=%q Table=%q, want Name=on Table=t", ci.Name, ci.Table)
	}

	// Reject duplicate `primary_key { ... }` in `create table`.
	if _, err := ParseDDL("create table t { a = int, b = int, primary_key { a }, primary_key { b } }"); err == nil {
		t.Error("expected error for duplicate primary_key { ... } clause")
	}

	// `create type` depth limit & non-empty enum/type/table bodies.
	deepType := "create type T = " + strings.Repeat("{ a = ", MaxASTDepth) + "int" + strings.Repeat(" }", MaxASTDepth)
	if _, err := ParseDDL(deepType); err == nil {
		t.Error("expected MaxASTDepth error for 128-deep create type")
	}
	for _, empty := range []string{
		"create enum E {}",
		"create type T = {}",
		"create table t {}",
		"create table t { primary_key { id } }",
	} {
		if _, err := ParseDDL(empty); err == nil {
			t.Errorf("ParseDDL(%q) succeeded, want non-empty body error", empty)
		}
	}

	// Ensure token import is used even if above uses only ast.
	_ = token.TokenEOF
}

func TestFStringInterpValidationDepthAndTokenPoolClearing(t *testing.T) {
	t.Run("plain_interp_lowercases_ident", func(t *testing.T) {
		toks, err := TokenizeAll(`f"{UserName}"`)
		if err != nil {
			t.Fatalf("TokenizeAll: %v", err)
		}
		expr, err := NewParser(toks).ParseExpression(token.PrecLowest)
		if err != nil {
			t.Fatalf("ParseExpression: %v", err)
		}
		fs := expr.(*FStringExpr)
		id, ok := fs.Parts[0].Expr.(*IdentExpr)
		if !ok || id.Name != "username" {
			t.Fatalf("f-string IdentExpr = %+v, want lowercase 'username'", fs.Parts[0].Expr)
		}
	})

	t.Run("plain_interp_rejects_oversized_and_keywords", func(t *testing.T) {
		over := strings.Repeat("a", MaxIdentBytes+1)
		if IsPlainInterpIdent(over) {
			t.Fatalf("IsPlainInterpIdent(%d bytes) = true, want false", len(over))
		}
		if _, err := ParsePipeline(`from t | derive { x = f"{` + over + `}" }`); !errors.Is(err, ErrIdentTooLong) {
			t.Fatalf("oversized f-string ident err = %v, want ErrIdentTooLong", err)
		}
		for _, kw := range []string{"case", "delete", "let", "func", "create", "update", "begin"} {
			if IsPlainInterpIdent(kw) {
				t.Errorf("IsPlainInterpIdent(%q) = true, want false", kw)
			}
		}
		if _, err := ParsePipeline(`from t | derive { x = f"{case}" }`); err == nil {
			t.Fatalf("expected error for bare keyword inside f-string interpolation")
		}
	})

	t.Run("nested_fstring_depth_bounded", func(t *testing.T) {
		// Build 20 levels of descending odd-quote nested f-strings (outermost=41, innermost=3).
		var prefix, suffix strings.Builder
		for lvl := range 20 {
			prefix.WriteString("f" + strings.Repeat(`"`, 41-2*lvl) + "{")
			suffix.WriteString("}" + strings.Repeat(`"`, 3+2*lvl))
		}
		query := "from t | derive { x = " + prefix.String() + "1" + suffix.String() + " }"
		_, err := ParsePipeline(query)
		if err == nil || !strings.Contains(err.Error(), "nesting depth") {
			t.Fatalf("expected f-string nesting depth error, got %v", err)
		}
	})

	t.Run("release_tokens_and_tokenize_error_clear_slots", func(t *testing.T) {
		secret := "super_secret_token_literal"
		toks, bufp, err := acquireTokens(`from t | filter x == "` + secret + `"`)
		if err != nil {
			t.Fatalf("acquireTokens: %v", err)
		}
		n := len(toks)
		if n == 0 {
			t.Fatalf("expected tokens")
		}
		releaseTokens(bufp)
		full := (*bufp)[:cap(*bufp)]
		if len(*bufp) != 0 {
			t.Fatalf("len(*bufp) after releaseTokens = %d, want 0", len(*bufp))
		}
		for i := range n {
			if full[i].Literal != "" {
				t.Fatalf("slot %d still retains literal %q after releaseTokens", i, full[i].Literal)
			}
		}

		// Lex error must also clear partial tokens written into a reused caller dst buffer.
		badInput := `from t "` + secret
		hint := len(badInput)/4 + 14
		dst := make([]token.Token, 0, hint)
		if _, err := TokenizeIntoWithLimit(dst, badInput, MaxQueryBytes); err == nil {
			t.Fatalf("expected lex error for unterminated string")
		}
		fullDst := dst[:cap(dst)]
		for i := range fullDst {
			if fullDst[i].Literal != "" {
				t.Fatalf("dst[%d] retains literal %q after lex error", i, fullDst[i].Literal)
			}
		}
	})
}
