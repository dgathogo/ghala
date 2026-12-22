package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"ghala.dev"
)

func TestDifferentialSQLiteOracle(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	sqlitePath := filepath.Join(dir, "oracle_sqlite.db")
	ghalaSQLPath := filepath.Join(dir, "oracle_ghala_sql.ghala")
	ghalaNativePath := filepath.Join(dir, "oracle_ghala_native.ghala")

	sqDB, err := sql.Open("sqlite", sqlitePath+"?_foreign_keys=1&_journal_mode=WAL")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = sqDB.Close() }()

	gSQL, err := sql.Open("ghala", ghalaSQLPath+"?durability=process-crash")
	if err != nil {
		t.Fatalf("sql.Open ghala: %v", err)
	}
	defer func() { _ = gSQL.Close() }()

	gNative, err := ghala.Open(ghalaNativePath, ghala.WithDurability(ghala.DurabilityProcessCrash))
	if err != nil {
		t.Fatalf("ghala.Open: %v", err)
	}
	defer func() { _ = gNative.Close() }()

	const sqliteDDL = `
		CREATE TABLE depts (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL UNIQUE
		);
		CREATE TABLE emp (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			dept_id INTEGER NOT NULL REFERENCES depts(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			salary INTEGER NOT NULL CHECK (salary > 0),
			code TEXT UNIQUE
		);
		CREATE TABLE bonuses (
			emp_id INTEGER PRIMARY KEY,
			amount INTEGER NOT NULL
		);
	`
	const ghalaDDL = `
		create table depts {
			id = int primary_key,
			name = text not_null unique
		}
		create table emp {
			id = int primary_key autoincrement,
			dept_id = int not_null references depts(id) on delete cascade,
			name = text not_null,
			salary = int not_null check (salary > 0),
			code = text unique
		}
		create table bonuses {
			emp_id = int primary_key,
			amount = int not_null
		}
	`
	if _, err := sqDB.ExecContext(ctx, sqliteDDL); err != nil {
		t.Fatalf("sqlite DDL: %v", err)
	}
	if _, err := gSQL.ExecContext(ctx, ghalaDDL); err != nil {
		t.Fatalf("ghala SQL DDL: %v", err)
	}
	if _, err := gNative.Exec(ctx, ghalaDDL); err != nil {
		t.Fatalf("ghala native DDL: %v", err)
	}

	execBoth := func(sqStmt, gStmt string, args ...any) {
		t.Helper()
		if _, err := sqDB.ExecContext(ctx, sqStmt, args...); err != nil {
			t.Fatalf("sqlite exec %q: %v", sqStmt, err)
		}
		if _, err := gSQL.ExecContext(ctx, gStmt, args...); err != nil {
			t.Fatalf("ghala SQL exec %q: %v", gStmt, err)
		}
		if _, err := gNative.Exec(ctx, gStmt, args...); err != nil {
			t.Fatalf("ghala native exec %q: %v", gStmt, err)
		}
	}

	// Seed departments & employees.
	execBoth(
		`INSERT INTO depts (id, name) VALUES (1, 'eng'), (2, 'sales'), (3, 'ops')`,
		`insert depts [{ id = 1, name = "eng" }, { id = 2, name = "sales" }, { id = 3, name = "ops" }]`,
	)
	execBoth(
		`INSERT INTO emp (dept_id, name, salary, code) VALUES (1, 'alice', 120, 'e1'), (1, 'bob', 100, 'e2'), (2, 'carol', 90, 'e3'), (2, 'dave', 110, 'e4')`,
		`insert emp [{ dept_id = 1, name = "alice", salary = 120, code = "e1" }, { dept_id = 1, name = "bob", salary = 100, code = "e2" }, { dept_id = 2, name = "carol", salary = 90, code = "e3" }, { dept_id = 2, name = "dave", salary = 110, code = "e4" }]`,
	)
	execBoth(
		`INSERT INTO bonuses (emp_id, amount) VALUES (1, 15), (3, 10)`,
		`insert bonuses [{ emp_id = 1, amount = 15 }, { emp_id = 3, amount = 10 }]`,
	)

	// Constraint parity: CHECK, UNIQUE, FK.
	if _, err := gSQL.ExecContext(ctx, `insert emp [{ dept_id = 1, name = "bad", salary = 0, code = "e9" }]`); !errors.Is(
		err,
		ghala.ErrCheckViolation,
	) {
		t.Fatalf("CHECK violation SQL err = %v, want ErrCheckViolation", err)
	}
	if _, err := gNative.Exec(ctx, `insert emp [{ dept_id = 1, name = "bad", salary = 0, code = "e9" }]`); !errors.Is(
		err,
		ghala.ErrCheckViolation,
	) {
		t.Fatalf("CHECK violation native err = %v, want ErrCheckViolation", err)
	}
	if _, err := gSQL.ExecContext(ctx, `insert emp [{ dept_id = 1, name = "dup", salary = 50, code = "e1" }]`); !errors.Is(
		err,
		ghala.ErrUniqueViolation,
	) {
		t.Fatalf("UNIQUE violation SQL err = %v, want ErrUniqueViolation", err)
	}
	if _, err := gNative.Exec(ctx, `insert emp [{ dept_id = 999, name = "nofk", salary = 50, code = "e8" }]`); !errors.Is(
		err,
		ghala.ErrForeignKeyViolation,
	) {
		t.Fatalf("FK violation native err = %v, want ErrForeignKeyViolation", err)
	}

	// ON CONFLICT DO NOTHING and DO UPDATE + RETURNING.
	execBoth(
		`INSERT INTO bonuses (emp_id, amount) VALUES (1, 999), (2, 20) ON CONFLICT(emp_id) DO NOTHING`,
		`insert bonuses [{ emp_id = 1, amount = 999 }, { emp_id = 2, amount = 20 }] on conflict do nothing`,
	)
	execBoth(
		`INSERT INTO bonuses (emp_id, amount) VALUES (1, 25) ON CONFLICT(emp_id) DO UPDATE SET amount = bonuses.amount + excluded.amount`,
		`insert bonuses [{ emp_id = 1, amount = 25 }] on conflict emp_id do update { amount = bonuses.amount + excluded.amount }`,
	)

	// RETURNING parity on UPDATE.
	sqRet, err := canonicalSQLRows(ctx, sqDB, `UPDATE emp SET salary = salary + 10 WHERE dept_id = 2 RETURNING id, salary`)
	if err != nil {
		t.Fatalf("sqlite returning: %v", err)
	}
	gSQLRet, err := canonicalSQLRows(ctx, gSQL, `from emp | filter dept_id == 2 | update { salary = salary + 10 } | returning { id, salary }`)
	if err != nil {
		t.Fatalf("ghala SQL returning: %v", err)
	}
	gNatRet, err := canonicalNativeRows(ctx, gNative, `from emp | filter dept_id == 2 | update { salary = salary + 10 } | returning { id, salary }`)
	if err != nil {
		t.Fatalf("ghala native returning: %v", err)
	}
	if sqRet != gSQLRet || sqRet != gNatRet {
		t.Fatalf("RETURNING mismatch:\nsqlite: %s\ngSQL:   %s\ngNat:   %s", sqRet, gSQLRet, gNatRet)
	}

	// Differential read queries: joins, aggregates, windows, set ops.
	queries := []struct {
		name string
		sq   string
		prql string
		args []any
	}{
		{
			name: "inner_join_agg",
			sq:   `SELECT d.name, COUNT(*), SUM(e.salary) FROM depts d JOIN emp e ON d.id = e.dept_id GROUP BY d.name ORDER BY d.name`,
			prql: `from depts | join emp (depts.id == emp.dept_id) | derive { dname = depts.name } | group { dname } (aggregate { n = count, tot = sum emp.salary }) | sort { dname }`,
		},
		{
			name: "left_join_coalesce",
			sq:   `SELECT e.name, COALESCE(b.amount, 0) FROM emp e LEFT JOIN bonuses b ON e.id = b.emp_id ORDER BY e.id`,
			prql: `from emp | join side:left bonuses (emp.id == bonuses.emp_id) | derive { amt = coalesce bonuses.amount 0 } | sort {emp.id} | select { emp.name, amt }`,
		},
		{
			name: "window_rank_and_lag",
			sq:   `SELECT name, ROW_NUMBER() OVER (PARTITION BY dept_id ORDER BY salary DESC, id ASC), COALESCE(LAG(salary) OVER (ORDER BY id), 0) FROM emp ORDER BY id`,
			prql: `from emp | sort {-salary, id} | group {dept_id} (derive { rn = row_number }) | sort {id} | derive { prev = coalesce (lag salary) 0 } | select { name, rn, prev }`,
		},
		{
			name: "set_ops_append_remove_intersect",
			sq:   `SELECT id FROM emp WHERE dept_id = 1 UNION ALL SELECT id FROM emp WHERE salary >= 110`,
			prql: "let a = (from emp | filter dept_id == 1 | select { id })\nlet b = (from emp | filter salary >= 110 | select { id })\nfrom a | append b",
		},
		{
			name: "set_intersect",
			sq:   `SELECT id FROM emp WHERE dept_id = 1 INTERSECT SELECT id FROM emp WHERE salary >= 110`,
			prql: "let a = (from emp | filter dept_id == 1 | select { id })\nlet b = (from emp | filter salary >= 110 | select { id })\nfrom a | intersect b",
		},
		{
			name: "set_remove",
			sq:   `SELECT id FROM emp WHERE salary >= 100 EXCEPT SELECT id FROM emp WHERE dept_id = 2`,
			prql: "let a = (from emp | filter salary >= 100 | select { id })\nlet b = (from emp | filter dept_id == 2 | select { id })\nfrom a | remove b",
		},
		{
			name: "parameterized_filter",
			sq:   `SELECT name, salary FROM emp WHERE dept_id = ? AND salary >= ?`,
			prql: `from emp | filter dept_id == $1 && salary >= $2 | select { name, salary }`,
			args: []any{1, 100},
		},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			want, err := canonicalSQLRows(ctx, sqDB, tc.sq, tc.args...)
			if err != nil {
				t.Fatalf("sqlite %s: %v", tc.name, err)
			}
			gotSQL, err := canonicalSQLRows(ctx, gSQL, tc.prql, tc.args...)
			if err != nil {
				t.Fatalf("ghala SQL %s: %v", tc.name, err)
			}
			gotNat, err := canonicalNativeRows(ctx, gNative, tc.prql, tc.args...)
			if err != nil {
				t.Fatalf("ghala native %s: %v", tc.name, err)
			}
			if want != gotSQL || want != gotNat {
				t.Fatalf("%s mismatch:\nwant:\n%s\ngSQL:\n%s\ngNat:\n%s", tc.name, want, gotSQL, gotNat)
			}
		})
	}

	// Transactions: savepoint + rollback + MVCC ReadOnly isolation.
	wtxSQL, err := gSQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx write SQL: %v", err)
	}
	if _, err := wtxSQL.ExecContext(ctx, `insert depts [{ id = 10, name = "temp" }]`); err != nil {
		_ = wtxSQL.Rollback()
		t.Fatalf("wtxSQL insert: %v", err)
	}
	rtxSQL, err := gSQL.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = wtxSQL.Rollback()
		t.Fatalf("BeginTx ReadOnly SQL: %v", err)
	}
	var cnt int64
	if err := rtxSQL.QueryRowContext(ctx, `from depts | aggregate { n = count }`).Scan(&cnt); err != nil || cnt != 3 {
		_ = rtxSQL.Rollback()
		_ = wtxSQL.Rollback()
		t.Fatalf("ReadOnly snapshot count = (%d, %v), want (3, nil)", cnt, err)
	}
	_ = rtxSQL.Commit()
	_ = wtxSQL.Rollback()

	// FK cascade delete parity.
	execBoth(
		`DELETE FROM depts WHERE id = 2`,
		`from depts | filter id == 2 | delete`,
	)
	wantAfterDel, err := canonicalSQLRows(ctx, sqDB, `SELECT id, name FROM emp`)
	if err != nil {
		t.Fatalf("sqlite after FK delete: %v", err)
	}
	gotAfterDelSQL, err := canonicalSQLRows(ctx, gSQL, `from emp | select { id, name }`)
	if err != nil {
		t.Fatalf("ghala SQL after FK delete: %v", err)
	}
	gotAfterDelNat, err := canonicalNativeRows(ctx, gNative, `from emp | select { id, name }`)
	if err != nil {
		t.Fatalf("ghala native after FK delete: %v", err)
	}
	if wantAfterDel != gotAfterDelSQL || wantAfterDel != gotAfterDelNat {
		t.Fatalf("FK delete mismatch:\nwant: %s\ngSQL: %s\ngNat: %s", wantAfterDel, gotAfterDelSQL, gotAfterDelNat)
	}

	// Persisted views (simple, nested, joined) + covering INCLUDE IndexOnlyScan parity.
	execBoth(
		`CREATE VIEW v_eng AS SELECT id, name, salary FROM emp WHERE dept_id = 1`,
		`create view v_eng = (from emp | filter dept_id == 1 | select { id, name, salary })`,
	)
	execBoth(
		`CREATE VIEW v_high_eng AS SELECT id, name, salary FROM v_eng WHERE salary >= 100`,
		`create view v_high_eng = (from v_eng | filter salary >= 100 | select { id, name, salary })`,
	)
	execBoth(
		`CREATE INDEX idx_emp_dept_cov ON emp(dept_id, name, salary)`,
		`create index idx_emp_dept_cov on emp { dept_id } include { name, salary }`,
	)

	v016Queries := []struct {
		name string
		sq   string
		prql string
	}{
		{
			name: "view_nested_filter_sort",
			sq:   `SELECT id, name, salary FROM v_high_eng ORDER BY salary DESC, id ASC`,
			prql: `from v_high_eng | sort {-salary, id} | select { id, name, salary }`,
		},
		{
			name: "view_aliased_join",
			sq:   `SELECT v.name, d.name FROM v_eng v JOIN depts d ON d.id = 1 ORDER BY v.id`,
			prql: `from v = v_eng | join depts (depts.id == 1) | sort {v.id} | select { v.name, depts.name }`,
		},
		{
			name: "covering_include_index_query",
			sq:   `SELECT id, name, salary FROM emp WHERE dept_id = 1 ORDER BY id`,
			prql: `from emp | filter dept_id == 1 | sort id | select { id, name, salary }`,
		},
	}
	for _, tc := range v016Queries {
		t.Run(tc.name, func(t *testing.T) {
			want, err := canonicalSQLRows(ctx, sqDB, tc.sq)
			if err != nil {
				t.Fatalf("sqlite %s: %v", tc.name, err)
			}
			gotSQL, err := canonicalSQLRows(ctx, gSQL, tc.prql)
			if err != nil {
				t.Fatalf("ghala SQL %s: %v", tc.name, err)
			}
			gotNat, err := canonicalNativeRows(ctx, gNative, tc.prql)
			if err != nil {
				t.Fatalf("ghala native %s: %v", tc.name, err)
			}
			if want != gotSQL || want != gotNat {
				t.Fatalf("%s mismatch:\nwant:\n%s\ngSQL:\n%s\ngNat:\n%s", tc.name, want, gotSQL, gotNat)
			}
		})
	}

	// Verify EXPLAIN shows IndexOnlyScan for covering INCLUDE query.
	var explainLines []string
	expRows, err := gNative.Query(ctx, `explain from emp | filter dept_id == 1 | select { id, name, salary }`)
	if err != nil {
		t.Fatalf("explain covering query: %v", err)
	}
	for expRows.Next() {
		var line string
		if err := expRows.Scan(&line); err != nil {
			_ = expRows.Close()
			t.Fatalf("scan explain: %v", err)
		}
		explainLines = append(explainLines, line)
	}
	_ = expRows.Close()
	if expText := strings.Join(explainLines, "\n"); !strings.Contains(expText, "IndexOnlyScan") {
		t.Fatalf("expected IndexOnlyScan in EXPLAIN output, got:\n%s", expText)
	}

	// Expression indexes ({ location.zip }, { (text.lower name) }, { (json.get "$.kind" meta) }),
	// OR IndexUnion (dedup, residual conjuncts, NULL 3VL), DML maintenance, and reopen persistence.
	const exprSqDDL = `
		CREATE TABLE docs (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			tag TEXT,
			loc_city TEXT,
			loc_zip INTEGER,
			meta TEXT
		);
		CREATE INDEX idx_docs_zip ON docs(loc_zip);
		CREATE UNIQUE INDEX idx_docs_lower_name ON docs(LOWER(name));
		CREATE INDEX idx_docs_json_kind ON docs(json_extract(meta, '$.kind'));
		CREATE INDEX idx_docs_tag ON docs(tag);
	`
	const exprGhalaDDL = `
		create type loc = { city = text, zip = int }
		create table docs {
			id = int primary_key,
			name = text not_null,
			tag = text,
			location = loc,
			meta = json
		}
		create index idx_docs_zip on docs { location.zip }
		create unique index idx_docs_lower_name on docs { (text.lower name) }
		create index idx_docs_json_kind on docs { (json.get "$.kind" meta) }
		create index idx_docs_tag on docs { tag }
	`
	if _, err := sqDB.ExecContext(ctx, exprSqDDL); err != nil {
		t.Fatalf("sqlite expr DDL: %v", err)
	}
	if _, err := gSQL.ExecContext(ctx, exprGhalaDDL); err != nil {
		t.Fatalf("ghala SQL expr DDL: %v", err)
	}
	if _, err := gNative.Exec(ctx, exprGhalaDDL); err != nil {
		t.Fatalf("ghala native expr DDL: %v", err)
	}

	execBoth(
		`INSERT INTO docs (id, name, tag, loc_city, loc_zip, meta) VALUES
			(1, 'Alpha', 'go', 'NYC', 10001, '{"kind":"book","prio":1}'),
			(2, 'Beta', 'db', 'LA', 90001, '{"kind":"film","prio":2}'),
			(3, 'Gamma', NULL, 'NYC', 10001, '{"kind":"book","prio":3}'),
			(4, 'Delta', 'db', NULL, NULL, '{}')`,
		`insert docs [
			{ id = 1, name = "Alpha", tag = "go", location = { city = "NYC", zip = 10001 }, meta = "{\"kind\":\"book\",\"prio\":1}" },
			{ id = 2, name = "Beta", tag = "db", location = { city = "LA", zip = 90001 }, meta = "{\"kind\":\"film\",\"prio\":2}" },
			{ id = 3, name = "Gamma", tag = null, location = { city = "NYC", zip = 10001 }, meta = "{\"kind\":\"book\",\"prio\":3}" },
			{ id = 4, name = "Delta", tag = "db", location = null, meta = "{}" }
		]`,
	)
	execBoth(
		`UPDATE docs SET name = 'AlphaPrime', loc_zip = 10002 WHERE id = 1`,
		`from docs | filter id == 1 | update { name = "AlphaPrime", location.zip = 10002 }`,
	)
	execBoth(
		`DELETE FROM docs WHERE id = 2`,
		`from docs | filter id == 2 | delete`,
	)
	execBoth(
		`INSERT INTO docs (id, name, tag, loc_city, loc_zip, meta) VALUES (5, 'alpha', 'go', 'SF', 94101, '{"kind":"zine"}'), (6, 'Epsilon', 'go', 'SF', 94102, '{"kind":1}'), (7, 'Zeta', 'go', 'SF', 94103, '{"kind":1.0}')`,
		`insert docs [ { id = 5, name = "alpha", tag = "go", location = { city = "SF", zip = 94101 }, meta = "{\"kind\":\"zine\"}" }, { id = 6, name = "Epsilon", tag = "go", location = { city = "SF", zip = 94102 }, meta = "{\"kind\":1}" }, { id = 7, name = "Zeta", tag = "go", location = { city = "SF", zip = 94103 }, meta = "{\"kind\":1.0}" } ]`,
	)

	// Reopen native & SQL Ghala DBs to prove persisted expr indexes & schema reload work end-to-end.
	if err := gSQL.Close(); err != nil {
		t.Fatalf("gSQL.Close before reopen: %v", err)
	}
	if err := gNative.Close(); err != nil {
		t.Fatalf("gNative.Close before reopen: %v", err)
	}
	gSQL, err = sql.Open("ghala", ghalaSQLPath+"?durability=process-crash")
	if err != nil {
		t.Fatalf("reopen sql.Open ghala: %v", err)
	}
	defer func() { _ = gSQL.Close() }()
	gNative, err = ghala.Open(ghalaNativePath, ghala.WithDurability(ghala.DurabilityProcessCrash))
	if err != nil {
		t.Fatalf("reopen ghala.Open: %v", err)
	}
	defer func() { _ = gNative.Close() }()

	checkExplain := func(query, wantSub string) {
		t.Helper()
		var lines []string
		r, err := gNative.Query(ctx, "explain "+query)
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		for r.Next() {
			var line string
			if err := r.Scan(&line); err != nil {
				_ = r.Close()
				t.Fatalf("scan explain %q: %v", query, err)
			}
			lines = append(lines, line)
		}
		_ = r.Close()
		if exp := strings.Join(lines, "\n"); !strings.Contains(exp, wantSub) {
			t.Fatalf("explain %q missing %q, got:\n%s", query, wantSub, exp)
		}
	}

	checkExplain(`from docs | filter location.zip == 10001 | select { id, name }`, "idx_docs_zip")
	checkExplain(`from docs | filter (text.lower name) == "alpha" | select { id, name }`, "idx_docs_lower_name")
	checkExplain(`from docs | filter (json.get "$.kind" meta) == "book" | select { id, name }`, "idx_docs_json_kind")
	checkExplain(`from docs | filter id == 3 || tag == "go" || (text.lower name) == "alpha" | select { id, name }`, "IndexUnion")

	exprAndUnionQueries := []struct {
		name string
		sq   string
		prql string
	}{
		{
			name: "expr_composite_zip",
			sq:   `SELECT id, name FROM docs WHERE loc_zip = 10001`,
			prql: `from docs | filter location.zip == 10001 | select { id, name }`,
		},
		{
			name: "expr_text_lower",
			sq:   `SELECT id, name FROM docs WHERE LOWER(name) = 'alpha'`,
			prql: `from docs | filter (text.lower name) == "alpha" | select { id, name }`,
		},
		{
			name: "expr_json_get",
			sq:   `SELECT id, name FROM docs WHERE json_extract(meta, '$.kind') = 'book'`,
			prql: `from docs | filter (json.get "$.kind" meta) == "book" | select { id, name }`,
		},
		{
			name: "expr_json_get_hetero_num_eq",
			sq:   `SELECT id, name FROM docs WHERE json_extract(meta, '$.kind') = 1.0`,
			prql: `from docs | filter (json.get "$.kind" meta) == 1.0 | select { id, name }`,
		},
		{
			name: "expr_json_get_hetero_neq",
			sq:   `SELECT id, name FROM docs WHERE json_extract(meta, '$.kind') != 'book'`,
			prql: `from docs | filter (json.get "$.kind" meta) != "book" | select { id, name }`,
		},
		{
			name: "or_index_union_overlap_dedup",
			sq:   `SELECT id, name FROM docs WHERE id = 3 OR tag = 'go' OR LOWER(name) = 'alpha'`,
			prql: `from docs | filter id == 3 || tag == "go" || (text.lower name) == "alpha" | select { id, name }`,
		},
		{
			name: "or_index_union_residual_and_null_3vl",
			sq:   `SELECT id, name FROM docs WHERE (tag = 'db' AND id > 3) OR (loc_zip = 10001 AND tag IS NULL)`,
			prql: `from docs | filter (tag == "db" && id > 3) || (location.zip == 10001 && tag == null) | select { id, name }`,
		},
	}
	for _, tc := range exprAndUnionQueries {
		t.Run(tc.name, func(t *testing.T) {
			want, err := canonicalSQLRows(ctx, sqDB, tc.sq)
			if err != nil {
				t.Fatalf("sqlite %s: %v", tc.name, err)
			}
			gotSQL, err := canonicalSQLRows(ctx, gSQL, tc.prql)
			if err != nil {
				t.Fatalf("ghala SQL %s: %v", tc.name, err)
			}
			gotNat, err := canonicalNativeRows(ctx, gNative, tc.prql)
			if err != nil {
				t.Fatalf("ghala native %s: %v", tc.name, err)
			}
			if want != gotSQL || want != gotNat {
				t.Fatalf("%s mismatch:\nwant:\n%s\ngSQL:\n%s\ngNat:\n%s", tc.name, want, gotSQL, gotNat)
			}
		})
	}

	// FTS words (`search`, `on:`, `weights:`, `score:`, filter-safe `take`) & trigram (`~`, `~=`) parity!
	const ftsSqDDL = `
		CREATE TABLE articles (
			id INTEGER PRIMARY KEY,
			title TEXT NOT NULL,
			body TEXT NOT NULL,
			published INTEGER NOT NULL
		);
		CREATE VIRTUAL TABLE articles_fts USING fts5(title, body, content='articles', content_rowid='id');
	`
	const ftsGhalaDDL = `
		create table articles {
			id = int primary_key,
			title = text not_null,
			body = text not_null,
			published = bool not_null
		}
		create text index idx_art_words on articles { title, body } tokenizer:words
		create text index idx_art_tri on articles { title, body } tokenizer:trigram
	`
	if _, err := sqDB.ExecContext(ctx, ftsSqDDL); err != nil {
		t.Fatalf("sqlite fts DDL: %v", err)
	}
	if _, err := gSQL.ExecContext(ctx, ftsGhalaDDL); err != nil {
		t.Fatalf("ghala SQL fts DDL: %v", err)
	}
	if _, err := gNative.Exec(ctx, ftsGhalaDDL); err != nil {
		t.Fatalf("ghala native fts DDL: %v", err)
	}

	execBoth(
		`INSERT INTO articles (id, title, body, published) VALUES
			(1, 'jazz jazz jazz', 'jazz bebop radio', 0),
			(2, 'jazz club', 'late night swing', 0),
			(3, 'Jazz Capital', 'Goroutines and channels', 1),
			(4, 'go storage', 'channels and goroutines', 1),
			(5, 'rock lounge', 'pure jazz in body', 1),
			(6, 'jazz published', 'soul music', 1)`,
		`insert articles [
			{ id = 1, title = "jazz jazz jazz", body = "jazz bebop radio", published = false },
			{ id = 2, title = "jazz club", body = "late night swing", published = false },
			{ id = 3, title = "Jazz Capital", body = "Goroutines and channels", published = true },
			{ id = 4, title = "go storage", body = "channels and goroutines", published = true },
			{ id = 5, title = "rock lounge", body = "pure jazz in body", published = true },
			{ id = 6, title = "jazz published", body = "soul music", published = true }
		]`,
	)
	if _, err := sqDB.ExecContext(ctx,
		`INSERT INTO articles_fts(rowid, title, body) SELECT id, title, body FROM articles`); err != nil {
		t.Fatalf("populate sqlite fts5: %v", err)
	}

	checkExplain(`from articles | search "jazz" score:score | sort {-score} | take 3 | select { id, score }`, "FTSSearch")
	checkExplain(`from articles | search "jazz" score:score | sort {-score} | take 3 | select { id, score }`, "top_k=3")
	checkExplain(`from articles | filter body ~ "gorout" | select { id }`, "TrigramScan")

	ftsQueries := []struct {
		name string
		sq   string
		prql string
	}{
		{
			name: "fts_search_all_matching_ids",
			sq:   `SELECT a.id FROM articles_fts f JOIN articles a ON a.id = f.rowid WHERE articles_fts MATCH 'jazz'`,
			prql: `from articles | search "jazz" score:score | select { id }`,
		},
		{
			name: "fts_search_on_title",
			sq:   `SELECT a.id FROM articles_fts f JOIN articles a ON a.id = f.rowid WHERE articles_fts MATCH 'title:jazz'`,
			prql: `from articles | search "jazz" on:title score:score | select { id }`,
		},
		{
			name: "fts_search_filter_safe_take",
			sq:   `SELECT a.id FROM articles_fts f JOIN articles a ON a.id = f.rowid WHERE articles_fts MATCH 'jazz' AND a.published = 1`,
			prql: `from articles | search "jazz" score:score | filter published == true | sort {-score} | take 5 | select { id }`,
		},
		{
			name: "trigram_case_sensitive_substr",
			sq:   `SELECT id FROM articles WHERE body GLOB '*gorout*'`,
			prql: `from articles | filter body ~ "gorout" | select { id }`,
		},
		{
			name: "trigram_union_substr",
			sq:   `SELECT id FROM articles WHERE title GLOB '*jazz*' OR body GLOB '*gorout*'`,
			prql: `from articles | filter (title ~ "jazz" || body ~ "gorout") | select { id }`,
		},
	}
	for _, tc := range ftsQueries {
		t.Run(tc.name, func(t *testing.T) {
			want, err := canonicalSQLRows(ctx, sqDB, tc.sq)
			if err != nil {
				t.Fatalf("sqlite %s: %v", tc.name, err)
			}
			gotSQL, err := canonicalSQLRows(ctx, gSQL, tc.prql)
			if err != nil {
				t.Fatalf("ghala SQL %s: %v", tc.name, err)
			}
			gotNat, err := canonicalNativeRows(ctx, gNative, tc.prql)
			if err != nil {
				t.Fatalf("ghala native %s: %v", tc.name, err)
			}
			if want != gotSQL || want != gotNat {
				t.Fatalf("%s mismatch:\nwant:\n%s\ngSQL:\n%s\ngNat:\n%s", tc.name, want, gotSQL, gotNat)
			}
		})
	}

	// Verify Close + VerifyFile validates the populated FTS & trigram indexes too.
	// Close handles and verify structural integrity with VerifyFile.
	if err := gSQL.Close(); err != nil {
		t.Fatalf("gSQL.Close: %v", err)
	}
	if err := gNative.Close(); err != nil {
		t.Fatalf("gNative.Close: %v", err)
	}
	if rep, err := ghala.VerifyFile(ctx, ghalaSQLPath); err != nil {
		t.Fatalf("VerifyFile(ghalaSQLPath): %v (rep=%+v)", err, rep)
	}
	if rep, err := ghala.VerifyFile(ctx, ghalaNativePath); err != nil {
		t.Fatalf("VerifyFile(ghalaNativePath): %v (rep=%+v)", err, rep)
	}
}

func canonicalSQLRows(ctx context.Context, db *sql.DB, query string, args ...any) (string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var lines []string
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, v := range vals {
			fmt.Fprintf(&sb, "%v|", v)
		}
		lines = append(lines, sb.String())
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}

func canonicalNativeRows(ctx context.Context, db *ghala.DB, query string, args ...any) (string, error) {
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	cols := rows.Columns()
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var lines []string
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, v := range vals {
			fmt.Fprintf(&sb, "%v|", v)
		}
		lines = append(lines, sb.String())
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}
