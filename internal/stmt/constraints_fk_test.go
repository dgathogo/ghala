package stmt_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
)

func newHarnessWithCache(t *testing.T, cacheBytes int64) *harness {
	t.Helper()
	ctx := t.Context()
	p, err := pager.Open(ctx, "stmt_fk.db", pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: cacheBytes,
	})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	mgr, err := catalog.Load(ctx, rtx)
	_ = rtx.Close()
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	return &harness{
		t:   t,
		p:   p,
		mgr: mgr,
		now: time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC),
	}
}

func (h *harness) execDMLInTx(
	t *testing.T,
	rw pager.PageReadWriter,
	wcat *catalog.WriteCatalog,
	src string,
	opts ...func(*stmt.StmtContext),
) (stmt.ExecResult, [][]record.Value, error) {
	t.Helper()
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
		return stmt.ExecResult{}, nil, err
	}
	if len(stmts) != 1 {
		return stmt.ExecResult{}, nil, fmt.Errorf("expected 1 statement, got %d", len(stmts))
	}
	op, res, err := stmt.ExecuteDML(t.Context(), sctx, stmts[0])
	if err != nil {
		return stmt.ExecResult{}, nil, err
	}
	if op == nil {
		return res, nil, nil
	}
	rows, err := drainOp(t.Context(), op)
	return res, rows, err
}

func (h *harness) execExpectErr(t *testing.T, src string, wantErr error, opts ...func(*stmt.StmtContext)) {
	t.Helper()
	var gotErr error
	txErr := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		_, _, gotErr = h.execDMLInTx(t, rw, wcat, src, opts...)
		return nil
	})
	if txErr != nil {
		t.Fatalf("execExpectErr(%q) txErr: %v", src, txErr)
	}
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("execExpectErr(%q) err = %v, want %v", src, gotErr, wantErr)
	}
}

func TestConstraintSentinelErrorsAndNotNull(t *testing.T) {
	// Verify sentinel error hierarchy via errors.Is.
	if !errors.Is(stmt.ErrNotNullViolation, stmt.ErrConstraintViolation) ||
		!errors.Is(stmt.ErrNotNullViolation, record.ErrNullConstraint) {
		t.Fatalf("ErrNotNullViolation hierarchy broken")
	}
	if !errors.Is(stmt.ErrCheckViolation, stmt.ErrConstraintViolation) ||
		errors.Is(stmt.ErrCheckViolation, stmt.ErrNotNullViolation) {
		t.Fatalf("ErrCheckViolation hierarchy broken")
	}
	if !errors.Is(stmt.ErrForeignKeyViolation, stmt.ErrConstraintViolation) ||
		errors.Is(stmt.ErrForeignKeyViolation, stmt.ErrCheckViolation) {
		t.Fatalf("ErrForeignKeyViolation hierarchy broken")
	}
	if !errors.Is(stmt.ErrUniqueViolation, stmt.ErrConstraintViolation) ||
		!errors.Is(stmt.ErrUniqueViolation, btree.ErrDuplicateKey) ||
		errors.Is(stmt.ErrUniqueViolation, stmt.ErrForeignKeyViolation) {
		t.Fatalf("ErrUniqueViolation hierarchy broken")
	}
	if stmt.MaxFKCascadeDepth != 32 {
		t.Fatalf("MaxFKCascadeDepth = %d, want 32", stmt.MaxFKCascadeDepth)
	}

	h := newHarness(t)
	h.execScript(`
		create table nn_src { id = int, name = text };
		create table nn_t {
			id = int primary_key,
			name = text not_null,
			tag = text not_null default "ok"
		};
		insert nn_src [ { id = 1, name = null } ];
		insert nn_t [ { id = 1, name = "alice" } ];
	`)

	// Direct INSERT explicit null and omitted NOT NULL without default.
	h.execExpectErr(t, `insert nn_t [ { id = 2, name = null } ]`, stmt.ErrNotNullViolation)
	h.execExpectErr(t, `insert nn_t [ { id = 2 } ]`, stmt.ErrNotNullViolation)
	// Pipeline INSERT with NULL into NOT NULL column.
	h.execExpectErr(t, `from nn_src | insert nn_t`, stmt.ErrNotNullViolation)
	// UPDATE setting NOT NULL column to NULL.
	h.execExpectErr(t, `from nn_t | filter id == 1 | update { name = null }`, stmt.ErrNotNullViolation)
	// ON CONFLICT DO UPDATE setting NOT NULL column to NULL.
	h.execExpectErr(
		t,
		`insert nn_t [ { id = 1, name = "x" } ] on conflict id do update { tag = null }`,
		stmt.ErrNotNullViolation,
	)
}

func TestOnDeleteSetNullTargetNotNullAndCheckRollback(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table p_sn { id = int primary_key };
		create table c_sn {
			id = int primary_key,
			pid = int references p_sn(id) on delete set null check ((pid ?? -1) > 0),
			note = text default "alive"
		};
		insert p_sn [ { id = 1 }, { id = 2 } ];
		insert c_sn [ { id = 10, pid = 1 }, { id = 20, pid = 2 } ];
	`)

	// Deleting p_sn(1) triggers ON DELETE SET NULL on c_sn(10), which violates check ((pid ?? -1) > 0).
	// Verify auto-savepoint rolls back p_sn(1) delete while keeping enclosing WriteTx intact!
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		if _, _, err := h.execDMLInTx(t, rw, wcat, `insert p_sn [ { id = 3 } ]`); err != nil {
			return err
		}
		_, _, delErr := h.execDMLInTx(t, rw, wcat, `from p_sn | filter id == 1 | delete`)
		if !errors.Is(delErr, stmt.ErrCheckViolation) {
			return fmt.Errorf("expected ErrCheckViolation on SET NULL check failure, got %w", delErr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tx failed: %v", err)
	}

	// p_sn should still have 1, 2, 3 and c_sn(10) should still have pid = 1!
	pRows := h.query(`from p_sn | sort id | select { id }`)
	if len(pRows) != 3 || pRows[0][0].Int64() != 1 || pRows[2][0].Int64() != 3 {
		t.Fatalf("p_sn after rolled-back delete = %v, want [1, 2, 3]", pRows)
	}
	cRows := h.query(`from c_sn | sort id | select { id, pid }`)
	if len(cRows) != 2 || cRows[0][1].Int64() != 1 {
		t.Fatalf("c_sn after rolled-back delete = %v, want pid=1 intact", cRows)
	}
}

func TestThreeValuedCheckConstraintsAcrossDMLAndInitialDefault(t *testing.T) {
	h := newHarness(t)
	bigOK := strings.Repeat("A", 2600)
	bigBad := "!" + strings.Repeat("A", 2600)

	h.execScript(`
		create table chk_src { id = int, age = int, lo = int, hi = int, bio = text };
		create table chk_t {
			id = int primary_key,
			age = int check (age >= 0),
			lo = int default 10,
			hi = int default 20 check (hi >= lo),
			bio = text check (text.starts_with "A" bio)
		};
		insert chk_src [
			{ id = 100, age = null, lo = 5, hi = 10, bio = "Alpha" },
			{ id = 101, age = -1, lo = 5, hi = 10, bio = "Alpha" }
		];
	`)

	// 1. TriTrue and TriUnknown (NULL) PASS!
	h.execScript(fmt.Sprintf(`
		insert chk_t [
			{ id = 1, age = 25, bio = %q },
			{ id = 2, age = null, lo = 5, hi = null, bio = null },
			{ id = 3 }
		];
	`, bigOK))

	// 2. TriFalse FAILS with ErrCheckViolation across INSERT, pipeline|insert, UPDATE, DO UPDATE.
	h.execExpectErr(t, `insert chk_t [ { id = 4, age = -1 } ]`, stmt.ErrCheckViolation)
	h.execExpectErr(t, `insert chk_t [ { id = 5, lo = 30 } ]`, stmt.ErrCheckViolation)
	h.execExpectErr(t, fmt.Sprintf(`insert chk_t [ { id = 6, bio = %q } ]`, bigBad), stmt.ErrCheckViolation)
	h.execExpectErr(t, `from chk_src | insert chk_t`, stmt.ErrCheckViolation)

	// pipeline|insert with TriUnknown passes when filtered to valid row.
	h.execScript(`from chk_src | filter id == 100 | insert chk_t`)

	// Cross-column CHECK triggered by updating `lo` when `hi` is untouched!
	h.execExpectErr(t, `from chk_t | filter id == 3 | update { lo = 25 }`, stmt.ErrCheckViolation)
	// Updating TOASTed bio to invalid prefix fails CHECK.
	h.execExpectErr(
		t,
		fmt.Sprintf(`from chk_t | filter id == 1 | update { bio = %q }`, bigBad),
		stmt.ErrCheckViolation,
	)
	// Updating age to NULL (TriUnknown) passes!
	h.execScript(`from chk_t | filter id == 1 | update { age = null }`)

	// ON CONFLICT DO UPDATE: valid passes, TriFalse fails.
	h.execScript(`insert chk_t [ { id = 1, age = 30 } ] on conflict id do update { age = excluded.age }`)
	h.execExpectErr(
		t,
		`insert chk_t [ { id = 1, age = 5 } ] on conflict id do update { age = -99 }`,
		stmt.ErrCheckViolation,
	)

	// AddColumn with InitialDefault + cross-column CHECK on pre-existing short rows!
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		_, err = wcat.AddColumn(t.Context(), "chk_t", &ir.ColumnDef{
			Name:      "ceiling",
			Type:      ir.TypeInt,
			CheckText: "ceiling >= lo",
		}, record.IntValue(50))
		return err
	})
	if err != nil {
		t.Fatalf("AddColumn failed: %v", err)
	}
	// Pre-existing row id=3 has short row on disk, InitialDefault ceiling=50.
	// Updating lo=60 violates ceiling >= lo -> ErrCheckViolation!
	h.execExpectErr(t, `from chk_t | filter id == 3 | update { lo = 60 }`, stmt.ErrCheckViolation)
	// Updating lo=15 satisfies ceiling(50) >= lo(15) and hi(20) >= lo(15) -> PASS!
	h.execScript(`from chk_t | filter id == 3 | update { lo = 15 }`)
}

func TestForeignKeyChildValidationAndSelfReferencing(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table depts {
			id = int primary_key,
			code = text unique,
			name = text
		};
		create table emps {
			id = int primary_key,
			dept_id = int references depts(id),
			dept_code = text references depts(code),
			mgr_id = int references emps(id),
			note = text
		};
		create table emp_src { id = int, dept_id = int, dept_code = text, mgr_id = int, note = text };
		insert depts [
			{ id = 1, code = "ENG", name = "Engineering" },
			{ id = 2, code = "OPS", name = "Operations" }
		];
		insert emp_src [ { id = 10, dept_id = 999, dept_code = null, mgr_id = null, note = null } ];
	`)

	// NULL FK allowed (MATCH SIMPLE), self-referencing { id = 1, mgr_id = 1 } succeeds,
	// and earlier row in same batch works as parent!
	h.execScript(`
		insert emps [
			{ id = 1, dept_id = 1, dept_code = "ENG", mgr_id = 1 },
			{ id = 2, dept_id = null, dept_code = "OPS", mgr_id = 1 }
		];
	`)

	// Missing parent via INSERT, pipeline|insert, UPDATE, and ON CONFLICT DO UPDATE -> ErrForeignKeyViolation.
	h.execExpectErr(t, `insert emps [ { id = 3, dept_id = 99 } ]`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(t, `insert emps [ { id = 3, dept_code = "NOPE" } ]`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(t, `insert emps [ { id = 3, mgr_id = 99 } ]`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(t, `from emp_src | insert emps`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(t, `from emps | filter id == 2 | update { dept_id = 77 }`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(
		t,
		`insert emps [ { id = 2, dept_id = 1 } ] on conflict id do update { mgr_id = 888 }`,
		stmt.ErrForeignKeyViolation,
	)

	// ON CONFLICT DO NOTHING skips conflicting row even if excluded FK wouldn't match.
	h.execScript(`insert emps [ { id = 2, dept_id = 999 } ] on conflict id do nothing`)
	// ON CONFLICT DO UPDATE to valid parent works.
	h.execScript(`insert emps [ { id = 2, dept_id = 2 } ] on conflict id do update { dept_id = excluded.dept_id }`)

	// TOASTed text PK/FK works (1600-byte code + 1000-byte pad triggers TOAST on code while <1900 index limit).
	bigCode := strings.Repeat("K", 1600)
	padText := strings.Repeat("P", 1000)
	h.execScript(fmt.Sprintf(`
		insert depts [ { id = 3, code = %q, name = %q } ];
		insert emps [ { id = 3, dept_id = 3, dept_code = %q, note = %q } ];
		from emps | filter id == 3 | update { mgr_id = 1 };
	`, bigCode, padText, bigCode, padText))

	// ClusteredPK child FK (1:1 extension table) + unique child FK + TOASTed parent unique key delete/update.
	h.execScript(`
		create table t_par { id = int primary_key, code = text unique, pad = text };
		create table t_ext_pk { pid = int primary_key references t_par(id) on delete cascade, v = text };
		create table t_ext_uniq { id = int primary_key, pid = int unique references t_par(id) on delete set null };
		create table t_ext_toast { id = int primary_key, pcode = text references t_par(code) on delete cascade, pad = text };
	`)
	h.execScript(fmt.Sprintf(`
		insert t_par [ { id = 1, code = %q, pad = %q }, { id = 2, code = "C2", pad = "p" } ];
		insert t_ext_pk [ { pid = 1, v = "one" }, { pid = 2, v = "two" } ];
		insert t_ext_uniq [ { id = 10, pid = 1 }, { id = 20, pid = 2 } ];
		insert t_ext_toast [ { id = 100, pcode = %q, pad = %q } ];
	`, bigCode, padText, bigCode, padText))
	h.execExpectErr(
		t,
		`from t_par | filter id == 1 | update { code = "NEW" }`,
		stmt.ErrForeignKeyViolation,
	)
	h.execScript(`from t_par | filter id == 1 | delete`)
	if len(h.query(`from t_ext_pk | select { pid }`)) != 1 ||
		len(h.query(`from t_ext_toast | select { id }`)) != 0 {
		t.Fatalf("1:1 / TOASTed parent cascade delete did not clean up children")
	}
	uRows := h.query(`from t_ext_uniq | sort id | select { id, pid }`)
	if len(uRows) != 2 || !uRows[0][1].IsNull() || uRows[1][1].Int64() != 2 {
		t.Fatalf("unique child FK ON DELETE SET NULL mismatch: %v", uRows)
	}

	// Verify failed batch rolls back earlier rows in the same statement via auto-savepoint!
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		_, _, badErr := h.execDMLInTx(t, rw, wcat, `
			insert emps [ { id = 50, dept_id = 1 }, { id = 51, dept_id = 999 } ]
		`)
		if !errors.Is(badErr, stmt.ErrForeignKeyViolation) {
			return fmt.Errorf("expected ErrForeignKeyViolation, got %w", badErr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("batch rollback check failed: %v", err)
	}
	rows := h.query(`from emps | filter id >= 50 | select { id }`)
	if len(rows) != 0 {
		t.Fatalf("expected row 50 rolled back with row 51, got %v", rows)
	}
}

func TestForeignKeyDeleteActionsAndParentKeyUpdateRestrict(t *testing.T) {
	h := newHarness(t)
	bigText := strings.Repeat("T", 2600)

	h.execScript(`
		create table p_res { id = int primary_key, code = text unique };
		create table c_res { id = int primary_key, pid = int references p_res(id) on delete restrict };
		create table c_noact { id = int primary_key, pcode = text references p_res(code) on delete no action };

		create table p_setnull { id = int primary_key };
		create table c_setnull { id = int primary_key, pid = int references p_setnull(id) on delete set null, tag = text };
		create index idx_csn_pid on c_setnull { pid };

		create table p_cas { id = int primary_key };
		create table c_cas { id = int primary_key, pid = int references p_cas(id) on delete cascade, payload = text, tag = text };
		create index idx_ccas_pid on c_cas { pid };
		create text index fts_ccas on c_cas { tag } tokenizer:words;

		create table self_res { id = int primary_key, mgr_id = int references self_res(id) on delete restrict };

		insert p_res [ { id = 1, code = "C1" }, { id = 2, code = "C2" }, { id = 3, code = null } ];
		insert c_res [ { id = 10, pid = 1 } ];
		insert c_noact [ { id = 20, pcode = "C2" } ];

		insert p_setnull [ { id = 1 }, { id = 2 } ];
		insert c_setnull [ { id = 100, pid = 1, tag = "a" }, { id = 101, pid = 1, tag = "b" }, { id = 102, pid = 2, tag = "c" } ];

		insert p_cas [ { id = 1 }, { id = 2 } ];
		insert self_res [ { id = 1, mgr_id = 1 }, { id = 2, mgr_id = 2 }, { id = 3, mgr_id = 2 } ];
	`)

	h.execScript(fmt.Sprintf(`
		insert c_cas [
			{ id = 200, pid = 1, payload = %q, tag = "t1" },
			{ id = 201, pid = 1, payload = %q, tag = "t2" },
			{ id = 202, pid = 2, payload = "small", tag = "t3" }
		];
	`, bigText, bigText))

	// RESTRICT / NO ACTION block delete when children exist.
	h.execExpectErr(t, `from p_res | filter id == 1 | delete`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(t, `from p_res | filter id == 2 | delete`, stmt.ErrForeignKeyViolation)
	// Row 3 has no children -> deletes without error.
	h.execScript(`from p_res | filter id == 3 | delete`)

	// Parent-key UPDATE RESTRICT:
	h.execExpectErr(t, `from p_res | filter id == 1 | update { id = 11 }`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(t, `from p_res | filter id == 2 | update { code = "C2_NEW" }`, stmt.ErrForeignKeyViolation)
	h.execExpectErr(
		t,
		`insert p_res [ { id = 1, code = "C1" } ] on conflict id do update { id = 11 }`,
		stmt.ErrForeignKeyViolation,
	)
	// Unchanged PK / unique value passes.
	h.execScript(`from p_res | filter id == 1 | update { id = 1 }`)
	// Updating unreferenced unique column on row 1 (no c_noact points to "C1") passes!
	h.execScript(`from p_res | filter id == 1 | update { code = "C1_NEW" }`)

	// Self-referencing RESTRICT:
	// Row 1 only references itself -> deleting row 1 succeeds!
	h.execScript(`from self_res | filter id == 1 | delete`)
	// Row 2 is referenced by row 3 -> deleting row 2 fails!
	h.execExpectErr(t, `from self_res | filter id == 2 | delete`, stmt.ErrForeignKeyViolation)
	// Row 2 updating id=20 without updating mgr_id (or while row 3 references 2) fails!
	h.execExpectErr(t, `from self_res | filter id == 2 | update { id = 20 }`, stmt.ErrForeignKeyViolation)
	// Delete row 3 first, then row 2 can update id=20 & mgr_id=20!
	h.execScript(`
		from self_res | filter id == 3 | delete;
		from self_res | filter id == 2 | update { id = 20, mgr_id = 20 };
	`)

	// ON DELETE SET NULL updates child FK + secondary index.
	resSN, retSN := h.execScript(`from p_setnull | filter id == 1 | delete | returning { id }`)
	if len(resSN) != 1 || resSN[0].RowsAffected != 1 || len(retSN[0]) != 1 {
		t.Fatalf("SET NULL primary delete RowsAffected = %+v, want 1", resSN)
	}
	snRows := h.query(`from c_setnull | sort id | select { id, pid, tag }`)
	if len(snRows) != 3 || !snRows[0][1].IsNull() || !snRows[1][1].IsNull() || snRows[2][1].Int64() != 2 {
		t.Fatalf("c_setnull after SET NULL = %v", snRows)
	}
	// Index on c_setnull.pid should reflect nullification.
	idxSN := h.query(`from c_setnull | filter pid == 1 | select { id }`)
	if len(idxSN) != 0 {
		t.Fatalf("expected 0 rows for pid == 1 after SET NULL, got %v", idxSN)
	}

	// ON DELETE CASCADE deletes children, frees TOAST, cleans indexes, and updates FTS.
	resCas, _ := h.execScript(`from p_cas | filter id == 1 | delete`)
	if len(resCas) != 1 || resCas[0].RowsAffected != 1 {
		t.Fatalf("CASCADE primary delete RowsAffected = %+v, want 1", resCas)
	}
	ftsCas, _, ok := h.mgr.Latest().TextIndex("fts_ccas")
	if !ok {
		t.Fatal("fts_ccas not registered")
	}
	if rtx, rerr := h.p.BeginRead(); rerr != nil {
		t.Fatalf("BeginRead(fts_ccas): %v", rerr)
	} else {
		if _, _, verr := ftsindex.Verify(t.Context(), rtx, ftsCas.RootPageID); verr != nil {
			_ = rtx.Close()
			t.Fatalf("ftsindex.Verify(fts_ccas): %v", verr)
		}
		if h1 := collectFTSRowKeys(t, rtx, ftsCas.RootPageID, "t1"); len(h1) != 0 {
			_ = rtx.Close()
			t.Fatalf("cascaded t1 still indexed: %v", h1)
		}
		if h2 := collectFTSRowKeys(t, rtx, ftsCas.RootPageID, "t2"); len(h2) != 0 {
			_ = rtx.Close()
			t.Fatalf("cascaded t2 still indexed: %v", h2)
		}
		if h3 := collectFTSRowKeys(t, rtx, ftsCas.RootPageID, "t3"); len(h3) != 1 || h3[0] != 202 {
			_ = rtx.Close()
			t.Fatalf("surviving t3 FTS hits = %v, want [202]", h3)
		}
		_ = rtx.Close()
	}
	casRows := h.query(`from c_cas | select { id }`)
	if len(casRows) != 1 || casRows[0][0].Int64() != 202 {
		t.Fatalf("c_cas remaining = %v, want [202]", casRows)
	}

	// Verify 100% zero leaked pages after cascaded TOAST deletions.
	rtx, err := h.p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	if _, err := h.p.VerifyFreeList(t.Context(), rtx); err != nil {
		t.Fatalf("VerifyFreeList after cascade TOAST free: %v", err)
	}
}

func TestForeignKeyCascadeDepthLimitAndCycles(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table chain { id = int primary_key, pid = int references chain(id) on delete cascade };
		create table cyc_a { id = int primary_key, bid = int };
		create table cyc_b { id = int primary_key, aid = int references cyc_a(id) on delete cascade };
	`)

	// Build chain of depth 32 (root 0 -> 1 -> 2 -> ... -> 32): 33 nodes, 32 cascade hops!
	var b strings.Builder
	b.WriteString("insert chain [ { id = 0, pid = null }")
	for i := 1; i <= 32; i++ {
		fmt.Fprintf(&b, ", { id = %d, pid = %d }", i, i-1)
	}
	b.WriteString(" ]")
	h.execScript(b.String())

	// Deleting root 0 triggers 32 cascade hops -> MUST SUCCEED!
	h.execScript(`from chain | filter id == 0 | delete`)
	rem := h.query(`from chain | select { id }`)
	if len(rem) != 0 {
		t.Fatalf("depth-32 cascade left %d rows, want 0", len(rem))
	}

	// Now build chain of depth 33 (root 0 -> 1 -> ... -> 33): 34 nodes, 33 cascade hops!
	b.Reset()
	b.WriteString("insert chain [ { id = 0, pid = null }")
	for i := 1; i <= 33; i++ {
		fmt.Fprintf(&b, ", { id = %d, pid = %d }", i, i-1)
	}
	b.WriteString(" ]")
	h.execScript(b.String())

	// Deleting root 0 triggers 33 cascade hops -> MUST FAIL with ErrForeignKeyViolation
	// AND auto-savepoint MUST roll back ALL 34 rows intact!
	h.execExpectErr(t, `from chain | filter id == 0 | delete`, stmt.ErrForeignKeyViolation)
	rem34 := h.query(`from chain | select { id }`)
	if len(rem34) != 34 {
		t.Fatalf("depth-33 rollback left %d rows, want all 34 intact", len(rem34))
	}

	// Mutual 2-node cycle A <-> B with ON DELETE CASCADE (via catalog.Builder adding circular FK on cyc_a.bid -> cyc_b.id).
	err := h.p.Update(t.Context(), func(rw pager.PageReadWriter) error {
		wcat, err := h.mgr.BeginWrite(t.Context(), rw)
		if err != nil {
			return err
		}
		_, err = wcat.AddColumn(t.Context(), "cyc_a", &ir.ColumnDef{
			Name: "b_ref",
			Type: ir.TypeInt,
			References: &ir.ForeignKey{
				Table:    "cyc_b",
				Column:   "id",
				OnDelete: "cascade",
			},
		}, record.NullValue())
		return err
	})
	if err != nil {
		t.Fatalf("AddColumn mutual FK failed: %v", err)
	}
	h.execScript(`
		insert cyc_a [ { id = 1, bid = 1, b_ref = null } ];
		insert cyc_b [ { id = 1, aid = 1 } ];
		from cyc_a | filter id == 1 | update { b_ref = 1 };
		from cyc_a | filter id == 1 | delete;
	`)
	if len(h.query(`from cyc_a | select { id }`)) != 0 || len(h.query(`from cyc_b | select { id }`)) != 0 {
		t.Fatalf("mutual cycle cascade did not clean up both tables")
	}
}

func TestForeignKeyCascadeWorkMemPinSafetyAndMVCCRace(t *testing.T) {
	// 16-frame buffer pool (16 * 8192) to verify zero pin deadlocks on indexed/unindexed cascades!
	h := newHarnessWithCache(t, 16*8192)
	h.execScript(`
		create table wm_p { id = int primary_key };
		create table wm_c_idx { id = int primary_key, pid = int references wm_p(id) on delete cascade };
		create table wm_c_noidx { id = int primary_key, pid = int references wm_p(id) on delete cascade };
		create index idx_wmc on wm_c_idx { pid };
		insert wm_p [ { id = 1 }, { id = 2 } ];
	`)

	var b1, b2 strings.Builder
	b1.WriteString("insert wm_c_idx [ ")
	b2.WriteString("insert wm_c_noidx [ ")
	for i := 1; i <= 150; i++ {
		if i > 1 {
			b1.WriteString(", ")
			b2.WriteString(", ")
		}
		pid := 1
		if i > 120 {
			pid = 2
		}
		fmt.Fprintf(&b1, "{ id = %d, pid = %d }", i, pid)
		fmt.Fprintf(&b2, "{ id = %d, pid = %d }", i, pid)
	}
	b1.WriteString(" ]")
	b2.WriteString(" ]")
	h.execScript(b1.String())
	h.execScript(b2.String())

	// Tight WorkMem cap on large child FK cascade spooling MUST fail with ErrMemoryLimitExceeded and roll back!
	tightMem := eval.NewMemoryAccount(128, nil)
	h.execExpectErr(
		t,
		`from wm_p | filter id == 1 | delete`,
		exec.ErrMemoryLimitExceeded,
		func(s *stmt.StmtContext) { s.Mem = tightMem },
	)
	if len(h.query(`from wm_p | filter id == 1 | select { id }`)) != 1 {
		t.Fatalf("parent row 1 should be rolled back on WorkMem overflow")
	}
	if len(h.query(`from wm_c_idx | filter pid == 1 | select { id }`)) != 120 {
		t.Fatalf("indexed child rows should be rolled back on WorkMem overflow")
	}

	// Concurrent MVCC readers during cascading deletes on 16-frame pool under -race!
	var wg sync.WaitGroup
	stop := make(chan struct{})
	readerErr := make(chan error, 4)
	for range 2 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				rtx, err := h.p.BeginRead()
				if err != nil {
					readerErr <- err
					return
				}
				cat, err := h.mgr.CatalogForReadTx(t.Context(), rtx)
				if err != nil {
					_ = rtx.Close()
					readerErr <- err
					return
				}
				rows := h.queryWithReader(t.Context(), rtx, cat, `from wm_c_idx | select { id, pid }`)
				_ = rtx.Close()
				if len(rows) != 150 && len(rows) != 30 {
					readerErr <- fmt.Errorf("MVCC snapshot observed torn cascade count %d", len(rows))
					return
				}
			}
		})
	}

	h.execScript(`from wm_p | filter id == 1 | delete`)
	close(stop)
	wg.Wait()
	close(readerErr)
	for err := range readerErr {
		if err != nil {
			t.Fatalf("MVCC reader error: %v", err)
		}
	}

	if len(h.query(`from wm_c_idx | select { id }`)) != 30 ||
		len(h.query(`from wm_c_noidx | select { id }`)) != 30 {
		t.Fatalf("cascade under 16-frame pool left wrong child counts")
	}
	rtx, err := h.p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()
	if _, err := h.p.VerifyFreeList(t.Context(), rtx); err != nil {
		t.Fatalf("VerifyFreeList: %v", err)
	}
}

func TestSetNullMultipleFKsAndDiamondCascade(t *testing.T) {
	h := newHarness(t)
	h.execScript(`
		create table users_sn { id = int primary_key, name = text };
		create table orders_sn {
			id = int primary_key,
			buyer_id = int references users_sn(id) on delete set null,
			seller_id = int references users_sn(id) on delete set null
		};
		create table mixed_orders {
			id = int primary_key,
			buyer_id = int references users_sn(id) on delete set null,
			reviewer_id = int references users_sn(id) on delete cascade
		};
		insert users_sn [ { id = 1, name = "u1" }, { id = 2, name = "u2" } ];
		insert orders_sn [
			{ id = 10, buyer_id = 1, seller_id = 1 },
			{ id = 11, buyer_id = 1, seller_id = 2 }
		];
		insert mixed_orders [
			{ id = 20, buyer_id = 1, reviewer_id = 1 },
			{ id = 21, buyer_id = 1, reviewer_id = 2 }
		];

		from users_sn | filter id == 1 | delete;
	`)

	ordRows := h.query(`from orders_sn | sort id | select { id, buyer_id, seller_id }`)
	if len(ordRows) != 2 ||
		!ordRows[0][1].IsNull() || !ordRows[0][2].IsNull() ||
		!ordRows[1][1].IsNull() || ordRows[1][2].Int64() != 2 {
		t.Fatalf("orders_sn after multi-FK SET NULL = %v", ordRows)
	}
	mixRows := h.query(`from mixed_orders | sort id | select { id, buyer_id, reviewer_id }`)
	if len(mixRows) != 1 || mixRows[0][0].Int64() != 21 ||
		!mixRows[0][1].IsNull() || mixRows[0][2].Int64() != 2 {
		t.Fatalf("mixed_orders after SET NULL + CASCADE = %v", mixRows)
	}

	// Diamond cascade + SET NULL: p(1) -> c(10) cascade -> gc(100, cid set null, pid set null).
	h.execScript(`
		create table dp { id = int primary_key };
		create table dc { id = int primary_key, pid = int references dp(id) on delete cascade };
		create table dgc {
			id = int primary_key,
			cid = int references dc(id) on delete set null,
			pid = int references dp(id) on delete set null
		};
		insert dp [ { id = 1 }, { id = 2 } ];
		insert dc [ { id = 10, pid = 1 }, { id = 20, pid = 2 } ];
		insert dgc [ { id = 100, cid = 10, pid = 1 }, { id = 101, cid = 20, pid = 2 } ];

		from dp | filter id == 1 | delete;
	`)

	dgcRows := h.query(`from dgc | sort id | select { id, cid, pid }`)
	if len(dgcRows) != 2 ||
		!dgcRows[0][1].IsNull() || !dgcRows[0][2].IsNull() ||
		dgcRows[1][1].Int64() != 20 || dgcRows[1][2].Int64() != 2 {
		t.Fatalf("dgc after diamond cascade + SET NULL = %v", dgcRows)
	}
}

func TestFKInsertOrderingAndEdgeCases(t *testing.T) {
	h := newHarness(t)

	h.execScript(`
		create table fk_par { id = int primary_key, code = text unique };
		create table fk_ch {
			id = int primary_key,
			pid = int references fk_par(id),
			pcode = text references fk_par(code),
			name = text not_null check (name != "")
		};
		create text index fts_fk_ch on fk_ch { name } tokenizer:words;
		create table self_cas {
			id = int primary_key,
			mgr_id = int references self_cas(id) on delete cascade
		};
		insert fk_par [ { id = 1, code = "ok" } ];
		insert fk_ch [ { id = 1, pid = 1, pcode = "ok", name = "valid" } ];
		insert self_cas [
			{ id = 1, mgr_id = null },
			{ id = 2, mgr_id = 1 },
			{ id = 3, mgr_id = 2 },
			{ id = 4, mgr_id = null }
		];
	`)

	// Failed FK insert must NOT leave FTS entries behind.
	h.execExpectErr(
		t,
		`insert fk_ch [ { id = 2, pid = 999, name = "bad_fk" } ]`,
		stmt.ErrForeignKeyViolation,
	)
	ftsCh, _, ok := h.mgr.Latest().TextIndex("fts_fk_ch")
	if !ok {
		t.Fatal("fts_fk_ch not registered")
	}
	if rtx, rerr := h.p.BeginRead(); rerr != nil {
		t.Fatalf("BeginRead(fts_fk_ch): %v", rerr)
	} else {
		if hits := collectFTSRowKeys(t, rtx, ftsCh.RootPageID, "bad_fk"); len(hits) != 0 {
			_ = rtx.Close()
			t.Fatalf("failed FK insert indexed in FTS: %v", hits)
		}
		_ = rtx.Close()
	}

	// Oversized > 1900 B child FK text value against indexed parent returns ErrForeignKeyViolation.
	oversize := strings.Repeat("X", 2100)
	h.execExpectErr(
		t,
		fmt.Sprintf(`insert fk_ch [ { id = 3, pid = 1, pcode = %q, name = "big_fk" } ]`, oversize),
		stmt.ErrForeignKeyViolation,
	)

	// ON CONFLICT DO NOTHING still fails on NOT NULL and CHECK violations.
	h.execExpectErr(
		t,
		`insert fk_ch [ { id = 1, pid = 1, name = null } ] on conflict id do nothing`,
		stmt.ErrNotNullViolation,
	)
	h.execExpectErr(
		t,
		`insert fk_ch [ { id = 1, pid = 1, name = "" } ] on conflict id do nothing`,
		stmt.ErrCheckViolation,
	)

	// Multi-row outer DELETE overlapping with self-referencing ON DELETE CASCADE.
	h.execScript(`from self_cas | delete`)
	if rem := h.query(`from self_cas | select { id }`); len(rem) != 0 {
		t.Fatalf("self_cas multi-row delete left %v, want 0 rows", rem)
	}
}
