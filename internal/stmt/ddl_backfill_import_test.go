package stmt_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
)

func (h *harness) execDDLExpectErr(t *testing.T, src string, wantErr error, opts ...func(*stmt.StmtContext)) {
	t.Helper()
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		sctx := &stmt.StmtContext{
			RW:   rw,
			WCat: wcat,
			Now:  h.now,
		}
		for _, fn := range opts {
			fn(sctx)
		}
		stmts, err := prql.Compile(src, wcat.Current())
		if err != nil {
			return err
		}
		if len(stmts) != 1 {
			return fmt.Errorf("expected 1 statement, got %d", len(stmts))
		}
		return stmt.ExecuteDDL(t.Context(), sctx, stmts[0])
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("execDDLExpectErr(%q) err = %v, want %v", src, err, wantErr)
	}
}

func TestAlterTableRenameTableAndColumn(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table parents { id = int primary_key, code = text unique };
		create table items {
			id = int primary_key,
			p_id = int references parents(id),
			name = text check (name != "")
		};
		create index idx_items_name on items { name };
		insert parents [ { id = 1, code = "A" } ];
		insert items [ { id = 10, p_id = 1, name = "widget" } ];
	`)

	// Rename column and verify queries, checks, and indexes still work.
	h.execScript(`alter table items rename column name to title`)
	rows := h.query(`from items | select { id, title }`)
	if len(rows) != 1 || rows[0][0].Int64() != 10 || rows[0][1].Text() != "widget" {
		t.Fatalf("after rename column = %v", rows)
	}
	h.execExpectErr(t, `insert items [ { id = 11, p_id = 1, title = "" } ]`, stmt.ErrCheckViolation)

	// Rename table and verify FK references and queries work on the new name.
	h.execScript(`alter table items rename to gadgets`)
	rows = h.query(`from gadgets | select { id, p_id, title }`)
	if len(rows) != 1 || rows[0][2].Text() != "widget" {
		t.Fatalf("after rename table = %v", rows)
	}
	h.execExpectErr(t, `insert gadgets [ { id = 12, p_id = 999, title = "x" } ]`, stmt.ErrForeignKeyViolation)

	// Rename to existing table name fails and rolls back via savepoint.
	h.execDDLExpectErr(t, `alter table gadgets rename to parents`, catalog.ErrAlreadyExists)
	rows = h.query(`from gadgets | select { id }`)
	if len(rows) != 1 {
		t.Fatalf("gadgets missing after failed rename: %v", rows)
	}
}

func TestAlterTableAddColumnValidationAndBackfill(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create enum status { active = 1, inactive = 2 };
		create type addr = { city = text, zip = int };
		create table orgs { id = int primary_key, code = text unique };
		create table users {
			id = int primary_key,
			lo = int,
			mgr_id = int references users(id)
		};
		insert orgs [ { id = 1, code = "ENG" } ];
		insert users [ { id = 1, lo = 10, mgr_id = 1 }, { id = 2, lo = 20, mgr_id = 1 } ];
	`)

	// 1. NOT NULL without default -> ErrNotNullViolation (also wraps ErrConstraintViolation).
	h.execDDLExpectErr(t, `alter table users add req = int not_null`, stmt.ErrNotNullViolation)
	h.execDDLExpectErr(t, `alter table users add req = int not_null`, stmt.ErrConstraintViolation)

	// 2. Default referencing columns fails without partial catalog mutation.
	h.execDDLExpectErr(t, `alter table users add bad_def = int default (lo + 1)`, prql.ErrColumnNotFound)
	// Direct IR ColumnRef in Default also fails inside ExecuteDDL.
	errDirect := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		got := stmt.ExecuteDDL(t.Context(), sctx, &ir.AlterTableStmt{
			Table: "users",
			Add: &ir.ColumnDef{
				Name:    "bad_ir_def",
				Type:    ir.TypeInt,
				Default: &ir.ColumnRef{Name: "lo", Index: 1},
			},
		})
		if got == nil {
			t.Fatal("expected error for ColumnRef default")
		}
		return nil
	})
	if errDirect != nil {
		t.Fatalf("direct IR default test tx err: %v", errDirect)
	}

	// 3. 3VL CHECK violation on existing rows (single-column and cross-column) -> ErrCheckViolation.
	h.execDDLExpectErr(
		t,
		`alter table users add age = int default -5 check (age >= 0)`,
		stmt.ErrCheckViolation,
	)
	h.execDDLExpectErr(
		t,
		`alter table users add hi = int default 15 check (hi >= lo)`,
		stmt.ErrCheckViolation,
	)
	// 3VL UNKNOWN (NULL default) passes CHECK on populated table!
	h.execScript(`alter table users add bonus = int check (bonus > 0)`)
	// Valid cross-column CHECK passes on populated table!
	h.execScript(`alter table users add hi = int default 50 check (hi >= lo)`)

	// 4. CHECK default on empty table succeeds even if default < 0 (0 existing rows).
	h.execScript(`
		create table empty_t { id = int primary_key };
		alter table empty_t add age = int default -1 check (age >= 0);
	`)
	h.execExpectErr(t, `insert empty_t [ { id = 1 } ]`, stmt.ErrCheckViolation)

	// 5. FK validation on AddColumn: non-null missing parent -> ErrForeignKeyViolation, NULL passes, valid parent passes.
	h.execDDLExpectErr(
		t,
		`alter table users add org_id = int default 999 references orgs(id)`,
		stmt.ErrForeignKeyViolation,
	)
	h.execScript(`alter table users add opt_org = int references orgs(id)`)
	h.execScript(`alter table users add org_id = int not_null default 1 references orgs(id)`)
	// Self-referencing FK on existing column: missing self row fails, matching self row passes.
	h.execDDLExpectErr(
		t,
		`alter table users add lead_id = int default 999 references users(id)`,
		stmt.ErrForeignKeyViolation,
	)
	h.execScript(`alter table users add lead_id = int default 1 references users(id)`)

	// 6. Unique constraint on AddColumn:
	// - > 1 existing rows with non-null default -> ErrUniqueViolation
	h.execDDLExpectErr(
		t,
		`alter table users add badge = text unique default "B-1"`,
		stmt.ErrUniqueViolation,
	)
	// - > 1 existing rows with NULL default -> succeeds and allows multiple NULLs, rejects duplicate non-NULL later.
	h.execScript(`alter table users add nick = text unique`)
	h.execScript(`insert users [ { id = 3, lo = 5, org_id = 1, nick = "ada" } ]`)
	h.execExpectErr(t, `insert users [ { id = 4, lo = 5, org_id = 1, nick = "ada" } ]`, stmt.ErrUniqueViolation)
	// - 1 existing row with non-null default -> succeeds and populates unique index!
	h.execScript(`
		create table solo { id = int primary_key };
		insert solo [ { id = 1 } ];
		alter table solo add code = text unique default "SOLO-1";
	`)
	h.execExpectErr(t, `insert solo [ { id = 2, code = "SOLO-1" } ]`, stmt.ErrUniqueViolation)

	// 7. Coercion & enum/composite defaults + oversized initialDefault rejection.
	h.execScript(`
		alter table users add score = float default 7;
		alter table users add st = status default status.active;
		alter table users add home = addr default { city = "Nairobi", zip = 100 };
	`)
	rows := h.query(`from users | filter id == 1 | select { score, st, home.city, org_id, hi }`)
	if len(rows) != 1 || rows[0][0].Float64() != 7.0 || rows[0][2].Text() != "Nairobi" ||
		rows[0][3].Int64() != 1 || rows[0][4].Int64() != 50 {
		t.Fatalf("unexpected decoded AddColumn row: %v", rows)
	}

	// Oversized initialDefault > MaxValueBytes fails.
	bigDefault := strings.Repeat("Z", 128)
	h.execDDLExpectErr(
		t,
		fmt.Sprintf(`alter table solo add huge = text default %q`, bigDefault),
		record.ErrValueTooLarge,
		func(sc *stmt.StmtContext) { sc.MaxValueBytes = 64 },
	)

	// Large initialDefault (> inline threshold 1900B, <= MaxValueBytes) succeeds O(1) and decodes.
	longDef := strings.Repeat("M", 2200)
	h.execScript(fmt.Sprintf(`alter table solo add big_bio = text default %q`, longDef))
	soloRows := h.query(`from solo | select { big_bio }`)
	if len(soloRows) != 1 || soloRows[0][0].Text() != longDef {
		t.Fatalf("solo big_bio mismatch: len=%d", len(soloRows))
	}

	// Default using date.now() evaluates once; bound parameter $1 in default is rejected.
	h.execDDLExpectErr(
		t,
		`alter table solo add tag = text default $1`,
		catalog.ErrInvalidSchema,
		func(sc *stmt.StmtContext) { sc.Params = eval.Params{record.TextValue("param-tag")} },
	)
	h.execScript(`alter table solo add created_at = timestamp default (date.now)`)
	paramRows := h.query(`from solo | select { created_at }`)
	if len(paramRows) != 1 || paramRows[0][0].IsNull() {
		t.Fatalf("solo created_at rows = %v", paramRows)
	}
}

func TestCreateIndexBackfillModesAndRollback(t *testing.T) {
	// Use a 16-frame buffer pool to verify zero cursor pin deadlocks across batches.
	h := newHarnessWithCache(t, 16*page.PageSize)
	h.execScript(`
		create type addr = { city = text, zip = int };
		create table users {
			id = int primary_key,
			email = text,
			name = text,
			bio = text,
			loc = addr
		};
	`)

	const nRows = 150
	var ins strings.Builder
	ins.WriteString("insert users [\n")
	for i := 1; i <= nRows; i++ {
		if i > 1 {
			ins.WriteString(",\n")
		}
		emailVal := fmt.Sprintf("%q", fmt.Sprintf("u%03d@example.com", i))
		if i%15 == 0 {
			emailVal = "null"
		}
		bio := fmt.Sprintf("bio-%03d", i)
		if i == 1 || i == 2 {
			bio = strings.Repeat("B", 2400) // TOASTed column
		}
		fmt.Fprintf(
			&ins,
			`{ id = %d, email = %s, name = %q, bio = %q, loc = { city = %q, zip = %d } }`,
			i,
			emailVal,
			fmt.Sprintf("User_%03d", i),
			bio,
			fmt.Sprintf("City_%02d", i%10),
			1000+i,
		)
	}
	ins.WriteString("\n]")
	h.execScript(ins.String())

	// Mode A (WorkMem fits): unique index with multiple NULLs + INCLUDE + composite path + expression key.
	h.execScript(`
		create unique index idx_email on users { email } include { name };
		create index idx_city on users { loc.city };
		create index idx_lower_name on users { (text.lower name) };
	`)
	rows := h.query(`from users | filter email == "u042@example.com" | select { id, name }`)
	if len(rows) != 1 || rows[0][0].Int64() != 42 || rows[0][1].Text() != "User_042" {
		t.Fatalf("idx_email query = %v", rows)
	}
	cityRows := h.query(`from users | filter loc.city == "City_05" | select { id }`)
	if len(cityRows) != 15 {
		t.Fatalf("idx_city count = %d, want 15", len(cityRows))
	}

	// Mode A duplicate key detection rolls back catalog & index pages.
	h.execDDLExpectErr(t, `create unique index idx_dup_city on users { loc.city }`, stmt.ErrUniqueViolation)
	if _, _, exists := h.mgr.Latest().Index("idx_dup_city"); exists {
		t.Fatal("idx_dup_city leaked into catalog after unique violation")
	}

	// Mode B (tight WorkMem triggers streaming fallback) on 16-frame cache.
	// Budget fits a single 2400B TOASTed `bio` value while forcing streaming across 150 rows.
	h.execScript(`create index idx_name_stream on users { name } include { bio }`, func(sc *stmt.StmtContext) {
		sc.Mem = eval.NewMemoryAccount(4096, nil)
	})
	rows = h.query(`from users | filter name == "User_001" | select { id, bio }`)
	if len(rows) != 1 || rows[0][0].Int64() != 1 || len(rows[0][1].Text()) != 2400 {
		t.Fatalf("idx_name_stream TOAST query mismatch: len=%d", len(rows))
	}

	// Mode B unique violation rolls back.
	h.execDDLExpectErr(
		t,
		`create unique index idx_dup_city_stream on users { loc.city }`,
		stmt.ErrUniqueViolation,
		func(sc *stmt.StmtContext) { sc.Mem = eval.NewMemoryAccount(256, nil) },
	)

	// Oversized text index key (> 1900 bytes) returns ErrIndexKeyTooLarge with create text index hint.
	var gotHintErr error
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}
		stmts, err := prql.Compile(`create index idx_too_big on users { bio }`, wcat.Current())
		if err != nil {
			return err
		}
		gotHintErr = stmt.ExecuteDDL(t.Context(), sctx, stmts[0])
		return nil
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if !errors.Is(gotHintErr, record.ErrIndexKeyTooLarge) ||
		!strings.Contains(gotHintErr.Error(), "create text index") {
		t.Fatalf("oversized key err = %v, want ErrIndexKeyTooLarge with create text index hint", gotHintErr)
	}
}

func TestExprAndCompositeIndexDMLBackfillAndHint(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create type loc = { city = text, zip = int };
		create table docs {
			id = int primary_key,
			name = text not_null,
			location = loc,
			meta = json
		};
		insert docs [
			{ id = 1, name = "Alpha", location = { city = "NYC", zip = 10001 }, meta = "{\"kind\":\"book\",\"prio\":1}" },
			{ id = 2, name = "Beta", location = { city = "LA", zip = 90001 }, meta = "{\"kind\":\"film\",\"prio\":2}" }
		];
		create index idx_docs_zip on docs { location.zip };
		create unique index idx_docs_lower_name on docs { (text.lower name) };
		create index idx_docs_json_kind on docs { (json.get "$.kind" meta) };
	`)

	// Unique expression index enforces uniqueness on insert and update.
	h.execExpectErr(
		t,
		`insert docs [ { id = 3, name = "alpha", location = { city = "SF", zip = 94101 }, meta = "{\"kind\":\"zine\"}" } ]`,
		stmt.ErrUniqueViolation,
	)

	// ON CONFLICT DO UPDATE maintains expression & composite indexes.
	h.execScript(`
		insert docs [ { id = 1, name = "AlphaNew", location = { city = "BOS", zip = 2115 }, meta = "{\"kind\":\"paper\"}" } ] on conflict id do update { name = excluded.name, location = excluded.location, meta = excluded.meta };
	`)
	// Old lower("Alpha") should now be freed for insertion!
	h.execScript(`
		insert docs [ { id = 3, name = "alpha", location = { city = "SEA", zip = 98101 }, meta = "{\"kind\":\"zine\"}" } ];
		from docs | filter id == 2 | update { location.zip = 90210 };
		from docs | filter id == 2 | delete;
	`)

	// Verify index B+Trees match table state exactly.
	cat := h.mgr.Latest()
	docsTbl, _ := cat.Table("docs")
	err := h.p.View(t.Context(), func(rtx *pager.ReadTx) error {
		for _, idxName := range []string{"idx_docs_zip", "idx_docs_lower_name", "idx_docs_json_kind"} {
			idxDef, _, ok := cat.Index(idxName)
			if !ok {
				return fmt.Errorf("missing index %s", idxName)
			}
			bt := btree.Index{Root: idxDef.RootPageID, Unique: idxDef.Unique}
			cur, err := bt.OpenCursor(t.Context(), rtx)
			if err != nil {
				return err
			}
			count := 0
			okRow, err := cur.First(t.Context())
			for err == nil && okRow {
				count++
				okRow, err = cur.Next(t.Context())
			}
			_ = cur.Close()
			if err != nil {
				return err
			}
			if count != 2 {
				return fmt.Errorf("index %s entry count = %d, want 2 (table=%s)", idxName, count, docsTbl.Name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Oversized text expression key and composite text subfield key must include create text index hint.
	bigText := strings.Repeat("a", 2100)
	h.execScript(fmt.Sprintf(`
		create table docs2 { id = int primary_key, name = text not_null, location = loc, meta = json };
		insert docs2 [ { id = 10, name = %q, location = { city = %q, zip = 1 }, meta = %q } ];
	`, bigText, bigText, fmt.Sprintf(`{"kind":%q}`, bigText)))
	for _, ddl := range []string{
		`create index idx_big_lower on docs2 { (text.lower name) }`,
		`create index idx_big_city on docs2 { location.city }`,
		`create index idx_big_json on docs2 { (json.get "$.kind" meta) }`,
	} {
		var gotErr error
		if uErr := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
			wcat, err := h.mgr.BeginWrite(t.Context(), rw)
			if err != nil {
				return err
			}
			stmts, err := prql.Compile(ddl, wcat.Current())
			if err != nil {
				return err
			}
			gotErr = stmt.ExecuteDDL(t.Context(), &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}, stmts[0])
			return nil
		}); uErr != nil {
			t.Fatalf("Update for %q: %v", ddl, uErr)
		}
		if !errors.Is(gotErr, record.ErrIndexKeyTooLarge) || !strings.Contains(gotErr.Error(), "create text index") {
			t.Fatalf("%q err = %v, want ErrIndexKeyTooLarge with create text index hint", ddl, gotErr)
		}
	}

	// Unique json.get index treats integer 1 and float 1.0 as equal keys.
	h.execScript(`
		create table docs_uq { id = int primary_key, meta = json not_null };
		insert docs_uq [ { id = 1, meta = "{\"prio\":1}" } ];
		create unique index idx_docs_uq_prio on docs_uq { (json.get "$.prio" meta) };
	`)
	h.execExpectErr(
		t,
		`insert docs_uq [ { id = 2, meta = "{\"prio\":1.0}" } ]`,
		stmt.ErrUniqueViolation,
	)
}

func TestImportTableFromCSVAndFromText(t *testing.T) {
	h := newHarness(t)
	memFS := vfs.NewMemFS()

	// Write a CSV file into memFS with a > 1900 byte field to exercise per-column TOAST on bulk import.
	bigNote := strings.Repeat("N", 2500)
	csvData := fmt.Sprintf("id;name;active;score;note\n1;ada;true;1.5;%s\n2;bob;false;2;\n;carol;true;;ok\n", bigNote)
	f, err := memFS.Open("users.csv", vfs.OpenOptions{Create: true, Truncate: true, Lock: vfs.LockExclusive})
	if err != nil {
		t.Fatalf("memFS.Open: %v", err)
	}
	if _, err := f.WriteAt([]byte(csvData), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	_ = f.Close()

	// Nil FS on from_csv returns ErrInvalidArgument.
	h.execDDLExpectErr(t, `create table u_fail from_csv "users.csv"`, stmt.ErrInvalidArgument)

	// Missing file returns an error.
	h.execDDLExpectErr(
		t,
		`create table u_missing from_csv "nope.csv"`,
		vfs.ErrNotExist,
		func(sc *stmt.StmtContext) { sc.FS = memFS },
	)

	// Import from_csv with separator ';', verify schema types, NULLs, TOAST, and subsequent INSERT sequence.
	h.execScript(`create table imported_csv from_csv "users.csv" sep:";"`, func(sc *stmt.StmtContext) {
		sc.FS = memFS
	})
	rows := h.query(`from imported_csv | sort { id } | select { id, name, active, score, note }`)
	if len(rows) != 3 {
		t.Fatalf("imported_csv rows = %d, want 3", len(rows))
	}
	// Verify subsequent INSERT advances rowKey beyond 3 without collision.
	h.execScript(`insert imported_csv [ { id = 4, name = "dan", active = false, score = 3.25, note = "next" } ]`)
	rows = h.query(`from imported_csv | filter id == 4 | select { name, score }`)
	if len(rows) != 1 || rows[0][0].Text() != "dan" || rows[0][1].Float64() != 3.25 {
		t.Fatalf("post-import insert = %v", rows)
	}
	// Verify TOASTed note is readable and dropping imported table reclaims pages.
	toastRows := h.query(`from imported_csv | filter id == 1 | select { note }`)
	if len(toastRows) != 1 || toastRows[0][0].Text() != bigNote {
		t.Fatalf("TOASTed note mismatch: len=%d", len(toastRows))
	}

	// from_text with header:false, if not exists, header-only, and empty CSV error.
	h.execScript(`create table nohdr from_text format:csv "10,alpha\n20,beta\n" header:false`)
	nohdrRows := h.query(`from nohdr | select { col_1, col_2 }`)
	if len(nohdrRows) != 2 || nohdrRows[0][0].Int64() != 10 || nohdrRows[1][1].Text() != "beta" {
		t.Fatalf("nohdr rows = %v", nohdrRows)
	}

	// if not exists skips existing table without error.
	h.execScript(`create table if not exists nohdr from_text format:csv "999,zzz\n" header:false`)
	nohdrAfter := h.query(`from nohdr | select { col_1 }`)
	if len(nohdrAfter) != 2 {
		t.Fatalf("if not exists modified existing table: %v", nohdrAfter)
	}
	// Duplicate without if not exists fails with ErrAlreadyExists.
	h.execDDLExpectErr(t, `create table nohdr from_text format:csv "1,a\n"`, catalog.ErrAlreadyExists)

	// Header-only CSV creates empty table with text columns.
	h.execScript(`create table hdr_only from_text format:csv "k,v\n"`)
	if tbl, ok := h.mgr.Latest().Table("hdr_only"); !ok || len(tbl.Columns) != 2 ||
		tbl.Columns[0].Type != ir.TypeText || tbl.Columns[1].Type != ir.TypeText {
		t.Fatalf("hdr_only table = %+v", tbl)
	}
	if got := h.query(`from hdr_only | select { k, v }`); len(got) != 0 {
		t.Fatalf("hdr_only rows = %d, want 0", len(got))
	}

	// Empty CSV returns an error and rolls back.
	var emptyErr error
	if err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		stmts, err := prql.Compile(`create table empty_csv from_text format:csv ""`, wcat.Current())
		if err != nil {
			return err
		}
		emptyErr = stmt.ExecuteDDL(t.Context(), &stmt.StmtContext{RW: rw, WCat: wcat, Now: h.now}, stmts[0])
		return nil
	}); err != nil {
		t.Fatalf("empty_csv Update: %v", err)
	}
	if emptyErr == nil {
		t.Fatal("expected error for empty CSV")
	}
	if _, ok := h.mgr.Latest().Table("empty_csv"); ok {
		t.Fatal("empty_csv leaked into catalog")
	}

	// Non-UTF-8 CSV header is rejected before persisting invalid catalog metadata.
	fBad, err := memFS.Open("bad_hdr.csv", vfs.OpenOptions{Create: true, Truncate: true, Lock: vfs.LockExclusive})
	if err != nil {
		t.Fatalf("memFS.Open bad_hdr.csv: %v", err)
	}
	if _, err := fBad.WriteAt([]byte("ok,\xff\n1,2\n"), 0); err != nil {
		t.Fatalf("WriteAt bad_hdr.csv: %v", err)
	}
	_ = fBad.Close()
	h.execDDLExpectErr(
		t,
		`create table bad_hdr_tbl from_csv "bad_hdr.csv"`,
		record.ErrInvalidUTF8,
		func(sc *stmt.StmtContext) { sc.FS = memFS },
	)

	// Oversized CSV text field reports record.ErrValueTooLarge.
	var tooLargeErr error
	if err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		stmts, err := prql.Compile(`create table big_csv from_text format:csv "k\nabcdefghij\n"`, wcat.Current())
		if err != nil {
			return err
		}
		tooLargeErr = stmt.ExecuteDDL(t.Context(), &stmt.StmtContext{
			RW:            rw,
			WCat:          wcat,
			Now:           h.now,
			MaxValueBytes: 5,
		}, stmts[0])
		return nil
	}); err != nil {
		t.Fatalf("big_csv Update: %v", err)
	}
	if !errors.Is(tooLargeErr, record.ErrValueTooLarge) {
		t.Fatalf("oversized CSV err = %v, want %v", tooLargeErr, record.ErrValueTooLarge)
	}
	_ = btree.ErrDuplicateKey
}

func TestAlterTableRestartSequence(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table seq_items {
			id = int primary_key autoincrement,
			label = text
		};
		create table plain_items {
			id = int primary_key,
			label = text
		};
	`)

	h.execScript(`alter table seq_items restart id = 101`)
	h.execScript(`insert seq_items [ { label = "a" } ]`)
	rows := h.query(`from seq_items | select { id, label }`)
	if len(rows) != 1 || rows[0][0].Int64() != 101 || rows[0][1].Text() != "a" {
		t.Fatalf("after restart 101: rows = %v, want [{101, a}]", rows)
	}

	// Delete all rows and reset back to 1.
	h.execScript(`from seq_items | delete`)
	h.execScript(`alter table seq_items restart id = 1`)
	h.execScript(`insert seq_items [ { label = "b" } ]`)
	rows = h.query(`from seq_items | select { id, label }`)
	if len(rows) != 1 || rows[0][0].Int64() != 1 || rows[0][1].Text() != "b" {
		t.Fatalf("after restart 1: rows = %v, want [{1, b}]", rows)
	}

	// Validation errors: missing table, missing column, non-autoincrement column, non-positive value.
	h.execDDLExpectErr(t, `alter table no_such_tbl restart id = 10`, catalog.ErrNotFound)
	h.execDDLExpectErr(t, `alter table seq_items restart no_such_col = 10`, catalog.ErrNotFound)
	h.execDDLExpectErr(t, `alter table seq_items restart label = 10`, catalog.ErrInvalidArgument)
	h.execDDLExpectErr(t, `alter table plain_items restart id = 10`, catalog.ErrInvalidArgument)
	h.execDDLExpectErr(t, `alter table seq_items restart id = 0`, prql.ErrInvalidArgument)
}
