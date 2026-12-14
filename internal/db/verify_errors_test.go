package db_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/db"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func TestNormalizeError_CanonicalSentinelsAndDiagnostics(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want error
	}{
		{"vfs locked", vfs.ErrLocked, db.ErrLocked},
		{"vfs read only", vfs.ErrReadOnly, db.ErrReadOnly},
		{"pager read only", pager.ErrReadOnly, db.ErrReadOnly},
		{"pager closed", pager.ErrClosed, db.ErrClosed},
		{"vfs closed", vfs.ErrClosed, db.ErrClosed},
		{"btree cursor closed", btree.ErrCursorClosed, db.ErrClosed},
		{"page invalid key", page.ErrInvalidKey, db.ErrInvalidKey},
		{"page key rotation", page.ErrKeyRotationRequired, db.ErrKeyRotationRequired},
		{"page corrupt", page.ErrCorruptPage, db.ErrCorrupt},
		{"pager corrupt wal", pager.ErrCorruptWAL, db.ErrCorrupt},
		{"pager corrupt freelist", pager.ErrCorruptFreeList, db.ErrCorrupt},
		{"pager broken", pager.ErrPagerBroken, db.ErrCorrupt},
		{"record corrupt", record.ErrCorruptRecord, db.ErrCorrupt},
		{"record corrupt toast", record.ErrCorruptToast, db.ErrCorrupt},
		{"btree corrupt", btree.ErrCorruptTree, db.ErrCorrupt},
		{"catalog corrupt", catalog.ErrCorruptCatalog, db.ErrCorrupt},
		{"stmt unique", stmt.ErrUniqueViolation, db.ErrUniqueViolation},
		{"btree dup", btree.ErrDuplicateKey, db.ErrUniqueViolation},
		{"stmt fk", stmt.ErrForeignKeyViolation, db.ErrForeignKeyViolation},
		{"stmt check", stmt.ErrCheckViolation, db.ErrCheckViolation},
		{"stmt not null", stmt.ErrNotNullViolation, db.ErrNotNullViolation},
		{"record null", record.ErrNullConstraint, db.ErrNotNullViolation},
		{"exec mem", exec.ErrMemoryLimitExceeded, db.ErrMemoryLimitExceeded},
		{"pager pool exhausted", pager.ErrBufferPoolExhausted, db.ErrBufferPoolExhausted},
		{"page unsupported format", page.ErrUnsupportedFormat, db.ErrUnsupportedFormat},
		{"page unsupported wal", page.ErrUnsupportedWAL, db.ErrUnsupportedFormat},
		{"record unsupported ver", record.ErrUnsupportedRecordVersion, db.ErrUnsupportedFormat},
		{"prql unimplemented", prql.ErrUnimplemented, db.ErrUnimplemented},
		{"stmt unimplemented", stmt.ErrUnimplemented, db.ErrUnimplemented},
		{"exec unimplemented", exec.ErrUnimplemented, db.ErrUnimplemented},
		{"page invalid reserve", page.ErrInvalidReserve, db.ErrInvalidArgument},
		{
			"corrupt record wrapping null",
			fmt.Errorf("%w: %w", record.ErrCorruptRecord, record.ErrNullConstraint),
			db.ErrCorrupt,
		},
		{
			"corrupt record wrapping struct",
			fmt.Errorf("%w: %w", record.ErrCorruptRecord, record.ErrStructTooLarge),
			db.ErrCorrupt,
		},
		{
			"corrupt catalog wrapping not found",
			fmt.Errorf("%w: %w", catalog.ErrCorruptCatalog, catalog.ErrNotFound),
			db.ErrCorrupt,
		},
		{
			"corrupt catalog wrapping dup",
			fmt.Errorf("%w: %w", catalog.ErrCorruptCatalog, prql.ErrDuplicateName),
			db.ErrCorrupt,
		},
		{
			"corrupt tree wrapping dup",
			fmt.Errorf("%w: %w", btree.ErrCorruptTree, btree.ErrDuplicateKey),
			db.ErrCorrupt,
		},
		{"pager wal limit", pager.ErrWALSizeLimitExceeded, db.ErrWALSizeLimitExceeded},
		{"record key too large", record.ErrIndexKeyTooLarge, db.ErrIndexKeyTooLarge},
		{"record val too large", record.ErrValueTooLarge, db.ErrValueTooLarge},
		{"record struct too large", record.ErrStructTooLarge, db.ErrValueTooLarge},
		{"btree val too large", btree.ErrValueTooLarge, db.ErrValueTooLarge},
		{"catalog not found", catalog.ErrNotFound, db.ErrNotFound},
		{"plan not found", plan.ErrNotFound, db.ErrNotFound},
		{"vfs not exist", vfs.ErrNotExist, db.ErrNotFound},
		{"catalog exists", catalog.ErrAlreadyExists, db.ErrAlreadyExists},
		{"prql dup name", prql.ErrDuplicateName, db.ErrAlreadyExists},
		{"jsonb invalid", jsonb.ErrInvalidJSON, db.ErrInvalidArgument},
		{"pager tx closed", pager.ErrTxClosed, db.ErrTxState},
		{"pager tx active", pager.ErrTxActive, db.ErrTxState},
		{"pager savepoint", pager.ErrNoSuchSavepoint, db.ErrTxState},
		{"pager pinned", pager.ErrPinnedPages, db.ErrTxState},
		{"vfs short read", vfs.ErrShortRead, db.ErrCorrupt},
		{"vfs short write", vfs.ErrShortWrite, db.ErrCorrupt},
		{"vfs no space", vfs.ErrNoSpace, db.ErrInvalidArgument},
		{"vfs is dir", vfs.ErrIsDir, db.ErrInvalidArgument},
		{"vfs not dir", vfs.ErrNotDir, db.ErrInvalidArgument},
		{"stmt stale plan", stmt.ErrStalePlan, db.ErrTxState},
		{"stmt no records", stmt.ErrNoRecords, db.ErrInvalidArgument},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("op failed: %w", tc.in)
			got := db.NormalizeError(wrapped)
			if !errors.Is(got, tc.want) {
				t.Fatalf("NormalizeError(%v) = %v, want errors.Is(..., %v)", wrapped, got, tc.want)
			}
			if !errors.Is(got, tc.in) {
				t.Fatalf("NormalizeError(%v) lost underlying cause %v", got, tc.in)
			}
			// Idempotency.
			if again := db.NormalizeError(got); !errors.Is(again, tc.want) {
				t.Fatalf("NormalizeError idempotency failed: %v", again)
			}
		})
	}

	// Actionable ErrLocked message.
	locked := db.NormalizeError(vfs.ErrLocked)
	if !strings.Contains(strings.ToLower(locked.Error()), "retry") {
		t.Fatalf("ErrLocked message %q should give actionable retry guidance", locked.Error())
	}
	if !strings.Contains(locked.Error(), "--read-only") || !strings.Contains(locked.Error(), "Backup") {
		t.Fatalf("vfs.ErrLocked message %q should mention --read-only and Backup", locked.Error())
	}

	// Engine.Update lock busy diagnostics (NoBusyTimeout omits "0s", timed BusyTimeout reports duration & gate_busy).
	for _, tc := range []struct {
		name     string
		noWait   bool
		timeout  time.Duration
		wantSub  string
		forbid   string
		wantBusy int64
	}{
		{name: "no_busy_timeout", noWait: true, timeout: 0, wantSub: "busy timeout disabled", forbid: "0s", wantBusy: 1},
		{name: "timed_busy_timeout", noWait: false, timeout: 20 * time.Millisecond, wantSub: "20ms", wantBusy: 1},
	} {
		t.Run("update_lock_"+tc.name, func(t *testing.T) {
			eng, err := db.Open(t.Context(), ":memory:", db.Options{
				BusyTimeout:   tc.timeout,
				NoBusyTimeout: tc.noWait,
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = eng.Close() }()

			wtx, err := eng.BeginWrite(t.Context())
			if err != nil {
				t.Fatalf("BeginWrite: %v", err)
			}
			defer func() { _ = wtx.Rollback() }()

			err = eng.Update(t.Context(), func(*db.WriteTx) error { return nil })
			if !errors.Is(err, db.ErrLocked) {
				t.Fatalf("Update err = %v, want db.ErrLocked", err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Update err = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if tc.forbid != "" && strings.Contains(err.Error(), tc.forbid) {
				t.Fatalf("Update err = %q, must not contain %q", err.Error(), tc.forbid)
			}
			var busyVal int64
			for _, m := range eng.Stats().Telemetry {
				if m.Name == "gate_busy_total" {
					busyVal = m.Value
				}
			}
			if busyVal < tc.wantBusy {
				t.Fatalf("gate_busy_total = %d, want >= %d", busyVal, tc.wantBusy)
			}
		})
	}

	// Context cancellation passes through unmodified.
	if got := db.NormalizeError(context.Canceled); !errors.Is(got, context.Canceled) {
		t.Fatalf("context.Canceled = %v", got)
	}
	if db.NormalizeError(nil) != nil {
		t.Fatalf("NormalizeError(nil) != nil")
	}

	// Real PRQL syntax error -> *db.SyntaxError with line/column/source.
	badSyntax := "from users |\n  filter (a =="
	_, perr := prql.ParseStatements(badSyntax)
	if perr == nil {
		t.Fatal("expected syntax error")
	}
	normSyntax := db.NormalizeQueryError(perr, badSyntax)
	var synErr *db.SyntaxError
	if !errors.As(normSyntax, &synErr) {
		t.Fatalf("expected *db.SyntaxError, got %T (%v)", normSyntax, normSyntax)
	}
	if synErr.Line != 2 || synErr.Column <= 0 || synErr.Source != badSyntax || synErr.Message == "" {
		t.Fatalf("unexpected SyntaxError fields: %+v", synErr)
	}
	if !strings.Contains(synErr.Error(), "syntax error at line 2") || !errors.Is(synErr, db.ErrInvalidArgument) {
		t.Fatalf("unexpected SyntaxError Error/Unwrap: %q", synErr.Error())
	}
	if got := db.NormalizeError(perr); !errors.Is(got, db.ErrInvalidArgument) {
		t.Fatalf("NormalizeError(perr) = %v", got)
	}
	if got := db.NormalizeQueryError(normSyntax, badSyntax); !errors.Is(got, db.ErrInvalidArgument) {
		t.Fatalf("NormalizeQueryError idempotency failed: %v", got)
	}

	// Lexer syntax error -> *db.SyntaxError.
	badLex := `from users | filter name == "unterminated`
	_, lerr := prql.ParseStatements(badLex)
	if lerr == nil {
		t.Fatal("expected lexer error")
	}
	normLex := db.NormalizeQueryError(lerr, badLex)
	var lexSynErr *db.SyntaxError
	if !errors.As(normLex, &lexSynErr) {
		t.Fatalf("expected *db.SyntaxError for lexer error, got %T (%v)", normLex, normLex)
	}
	if lexSynErr.Source != badLex || lexSynErr.Message == "" {
		t.Fatalf("unexpected lexer SyntaxError: %+v", lexSynErr)
	}

	// Real PRQL semantic error -> *db.SemanticError + canonical sentinel.
	cat := catalog.NewEmptyCatalog(0, 0)
	badSem := "from missing_tbl | select { id }"
	_, serr := prql.CompileQuery(badSem, cat)
	if serr == nil {
		t.Fatal("expected semantic error")
	}
	normSem := db.NormalizeQueryError(serr, badSem)
	var semErr *db.SemanticError
	if !errors.As(normSem, &semErr) {
		t.Fatalf("expected *db.SemanticError, got %T (%v)", normSem, normSem)
	}
	if semErr.Source != badSem || !errors.Is(normSem, db.ErrNotFound) || semErr.Error() == "" {
		t.Fatalf("unexpected SemanticError: %+v (err=%v)", semErr, normSem)
	}
	if got := db.NormalizeQueryError(normSem, badSem); !errors.Is(got, db.ErrNotFound) {
		t.Fatalf("NormalizeQueryError(SemanticError) idempotency failed: %v", got)
	}
	if got := db.NormalizeError(prql.ErrColumnNotFound); !errors.Is(got, db.ErrInvalidArgument) {
		t.Fatalf("NormalizeError(prql.ErrColumnNotFound) = %v", got)
	}
	semaErr := errors.New(`sema: unknown function "nope"`)
	normSema := db.NormalizeQueryError(semaErr, "from t | derive { x = nope 1 }")
	var singleSem *db.SemanticError
	if !errors.As(normSema, &singleSem) {
		t.Fatalf("expected *db.SemanticError, got %T (%v)", normSema, normSema)
	}
	if singleSem.Source != "from t | derive { x = nope 1 }" {
		t.Fatalf("SemanticError.Source = %q", singleSem.Source)
	}
	if nestedSem, ok := errors.AsType[*db.SemanticError](singleSem.Unwrap()); ok {
		t.Fatalf("SemanticError double-wrapped: %v", nestedSem)
	}
	// All 7 newly aliased sema sentinels classify as *db.SemanticError + ErrInvalidArgument even without "sema: " text.
	for _, sErr := range []error{
		prql.ErrUnknownFunction,
		prql.ErrNotTransform,
		prql.ErrTransformAsValue,
		prql.ErrPipelineSource,
		prql.ErrInvalidPipeline,
		prql.ErrInvalidRelation,
		prql.ErrInvalidQualifier,
	} {
		customWrapped := fmt.Errorf("custom wrapper: %w", sErr)
		gotS := db.NormalizeQueryError(customWrapped, "from t")
		var gotSem *db.SemanticError
		if !errors.As(gotS, &gotSem) || !errors.Is(gotS, db.ErrInvalidArgument) {
			t.Fatalf("NormalizeQueryError(%v) = %T (%v), want *SemanticError + ErrInvalidArgument", sErr, gotS, gotS)
		}
	}
	if got := db.NormalizeQueryError(nil, ""); got != nil {
		t.Fatalf("NormalizeQueryError(nil) = %v", got)
	}
	if got := db.NormalizeQueryError(context.Canceled, ""); !errors.Is(got, context.Canceled) {
		t.Fatalf("NormalizeQueryError(context.Canceled) = %v", got)
	}
	if (&db.SyntaxError{Message: "bad"}).Error() != "syntax error: bad" ||
		(&db.SyntaxError{}).Error() != "syntax error" ||
		(&db.SemanticError{}).Error() != "semantic error" {
		t.Fatalf("unexpected fallback Error() strings")
	}
}

func openTestPager(t *testing.T, fsys vfs.FS, name string) *pager.Pager {
	t.Helper()
	p, err := pager.Open(t.Context(), name, pager.Options{FS: fsys})
	if err != nil {
		t.Fatalf("pager.Open(%s): %v", name, err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func execStmtPRQL(
	t *testing.T,
	ctx context.Context,
	p *pager.Pager,
	mgr *catalog.Manager,
	prqlSrc string,
) {
	t.Helper()
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		parsed, err := prql.ParseStatements(prqlSrc)
		if err != nil {
			return err
		}
		compiler := prql.NewCompiler()
		sctx := &stmt.StmtContext{RW: rw, WCat: wcat}
		for _, ps := range parsed {
			s, err := compiler.Lower(ps, wcat.Current())
			if err != nil {
				return err
			}
			switch s.(type) {
			case *ir.CreateTypeStmt, *ir.CreateEnumStmt, *ir.CreateTableStmt,
				*ir.CreateViewStmt, *ir.CreateIndexStmt, *ir.AlterTableStmt,
				*ir.DropStmt, *ir.DropViewStmt:
				if err := stmt.ExecuteDDL(ctx, sctx, s); err != nil {
					return err
				}
			default:
				op, _, err := stmt.ExecuteDML(ctx, sctx, s)
				if err != nil {
					return err
				}
				if op != nil {
					_ = op.Close()
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("execStmtPRQL(%s): %v", prqlSrc, err)
	}
}

func TestVerifyDatabase_AccountingAndCorruption(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openTestPager(t, fsys, "verify.db")

	// 1. Empty database: Page 0 only.
	repEmpty, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyDatabase(empty): %v", err)
	}
	if repEmpty.TotalPages != 1 || repEmpty.FreePages != 0 || repEmpty.TablePages != 0 {
		t.Fatalf("empty VerifyReport = %+v, want TotalPages=1", repEmpty)
	}

	// 2. Populate tables (clustered + non-clustered PK), secondary index, TOAST rows, and freelist churn.
	var mgr *catalog.Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var loadErr error
		mgr, loadErr = catalog.Load(ctx, rtx)
		return loadErr
	}); err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}

	execStmtPRQL(t, ctx, p, mgr, `
create table docs { id = int primary_key, tag = text, body = text }
create index idx_docs_tag on docs { tag }
create table kv { k = text primary_key, v = blob }
`)

	bigText := strings.Repeat("ghala-toast-payload-", 600) // > 8192 bytes -> TOAST chain
	execStmtPRQL(t, ctx, p, mgr, fmt.Sprintf(`
insert docs [
  { id = 1, tag = "a", body = %q },
  { id = 2, tag = "b", body = "short" },
  { id = 3, tag = "c", body = %q }
]
insert kv [
  { k = "k1", v = x"deadbeef" },
  { k = "k2", v = x"cafebabe" }
]
`, bigText, bigText))

	// Create freelist pages by deleting a TOASTed row and dropping a temporary table.
	execStmtPRQL(t, ctx, p, mgr, `
from docs | filter id == 3 | delete
create table tmp_drop { id = int primary_key }
insert tmp_drop [{ id = 1 }, { id = 2 }]
drop table tmp_drop
`)

	rep, err := db.VerifyDatabase(ctx, p, mgr.Latest(), db.VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyDatabase(populated): %v", err)
	}
	accounted := 1 + rep.FreePages + rep.SchemaPages + rep.TablePages +
		rep.IndexPages + rep.ToastPages + rep.TextIndexPages
	if uint32(accounted) != rep.TotalPages {
		t.Fatalf("page accounting mismatch: accounted=%d != TotalPages=%d (report=%+v)",
			accounted, rep.TotalPages, rep)
	}
	if rep.VerifiedTables != 2 || rep.VerifiedIndexes != 2 || rep.ToastPages == 0 || rep.FreePages == 0 {
		t.Fatalf("unexpected populated VerifyReport = %+v", rep)
	}

	// Verify cat == nil loads catalog inside ReadTx, and caller-provided Tx works without closing caller tx.
	repNilCat, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{})
	if err != nil || repNilCat != rep {
		t.Fatalf("VerifyDatabase(nil cat) = (%+v, %v), want %+v", repNilCat, err, rep)
	}
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	repCallerTx, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{Tx: rtx})
	if err != nil || repCallerTx != rep {
		_ = rtx.Close()
		t.Fatalf("VerifyDatabase(Tx) = (%+v, %v), want %+v", repCallerTx, err, rep)
	}
	if err := rtx.Close(); err != nil {
		t.Fatalf("caller ReadTx.Close (must still be open): %v", err)
	}

	// Stale catalog epoch mismatch must fail.
	staleCat := catalog.NewEmptyCatalog(0, 0)
	if _, err := db.VerifyDatabase(ctx, p, staleCat, db.VerifyOptions{}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("stale catalog err = %v, want ErrInvalidArgument", err)
	}

	// 3. Corrupt FTS page detection, valid built-in FTS verification, and duplicate-page collision detection.
	var textRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		w, err := rw.AllocPage(ctx, page.KindFTSSegment)
		if err != nil {
			return err
		}
		textRoot = w.ID()
		w.Release()

		b := catalog.BuilderFromCatalog(wcat.Current(), wcat.Current().Epoch()+1)
		if err := b.AddTextIndex(catalog.TextIndexDef{
			Name:       "fts_docs",
			TableName:  "docs",
			RootPageID: textRoot,
			Columns:    []string{"body"},
			Tokenizer:  "words",
		}); err != nil {
			return err
		}
		nextCat, err := b.Build()
		if err != nil {
			return err
		}
		_, err = mgr.PersistCatalog(ctx, rw, nextCat)
		return err
	}); err != nil {
		t.Fatalf("persist corrupt text index catalog: %v", err)
	}

	// Non-manifest root page for text index fails built-in FTS verification with ErrCorrupt.
	if _, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{}); !errors.Is(err, db.ErrCorrupt) {
		t.Fatalf("corrupt FTS root err = %v, want db.ErrCorrupt", err)
	}

	// Repair catalog by freeing the synthetic page and creating a real FTS index via stmt.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		if err := rw.FreePage(ctx, textRoot); err != nil {
			return err
		}
		_, _, err = wcat.DropIndex(ctx, "fts_docs", false)
		return err
	}); err != nil {
		t.Fatalf("cleanup synthetic text index: %v", err)
	}
	execStmtPRQL(t, ctx, p, mgr, `create text index fts_docs on docs { body } tokenizer:words`)

	// Valid built-in FTS verification succeeds and accounts for 100% of pages.
	repText, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyDatabase with built-in FTS: %v", err)
	}
	if repText.VerifiedTextIndexes != 1 || repText.TextIndexPages == 0 {
		t.Fatalf("unexpected text index verify report: %+v", repText)
	}
	accText := 1 + repText.FreePages + repText.SchemaPages + repText.TablePages +
		repText.IndexPages + repText.ToastPages + repText.TextIndexPages
	if uint32(accText) != repText.TotalPages {
		t.Fatalf("text index accounting mismatch: %d != %d", accText, repText.TotalPages)
	}

	// Duplicate page collision (two catalog entries claiming the same FTS root page) -> ErrCorrupt.
	realTidx, _, ok := mgr.Latest().TextIndex("fts_docs")
	if !ok {
		t.Fatal("missing fts_docs")
	}
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		b := catalog.BuilderFromCatalog(wcat.Current(), wcat.Current().Epoch()+1)
		if err := b.AddTextIndex(catalog.TextIndexDef{
			Name:       "fts_docs_dup",
			TableName:  "docs",
			RootPageID: realTidx.RootPageID,
			Columns:    []string{"body"},
			Tokenizer:  "words",
		}); err != nil {
			return err
		}
		nextCat, err := b.Build()
		if err != nil {
			return err
		}
		_, err = mgr.PersistCatalog(ctx, rw, nextCat)
		return err
	}); err != nil {
		t.Fatalf("add duplicate text index: %v", err)
	}
	if _, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{}); !errors.Is(err, db.ErrCorrupt) {
		t.Fatalf("duplicate page collision err = %v, want db.ErrCorrupt", err)
	}
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		wcat, err := mgr.BeginWrite(ctx, rw)
		if err != nil {
			return err
		}
		_, _, err = wcat.DropIndex(ctx, "fts_docs_dup", false)
		return err
	}); err != nil {
		t.Fatalf("remove duplicate text index: %v", err)
	}

	// 4. Leak a page directly via pager WriteTx (AllocPage without freeing or linking) -> ErrCorrupt.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return err
		}
		w.Release()
		return nil
	}); err != nil {
		t.Fatalf("AllocPage leak: %v", err)
	}
	if _, err := db.VerifyDatabase(ctx, p, mgr.Latest(), db.VerifyOptions{}); !errors.Is(err, db.ErrCorrupt) {
		t.Fatalf("leaked page err = %v, want db.ErrCorrupt", err)
	}

	// Nil pager and invalid MaxValueBytes guard.
	if _, err := db.VerifyDatabase(ctx, nil, nil, db.VerifyOptions{}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("nil pager err = %v, want ErrInvalidArgument", err)
	}
	if _, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{
		MaxValueBytes: record.MaxAllowedValueBytes + 1,
	}); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("oversized MaxValueBytes err = %v, want ErrInvalidArgument", err)
	}
}

func TestVerifyDatabase_CorruptPageOnDisk(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	p := openTestPager(t, fsys, "corrupt.db")

	var mgr *catalog.Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		mgr, err = catalog.Load(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	execStmtPRQL(t, ctx, p, mgr, `
create table docs { id = int primary_key, body = text }
insert docs [{ id = 1, body = "`+strings.Repeat("x", 9000)+`" }]
`)
	if _, err := p.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		t.Fatalf("CheckpointRestart: %v", err)
	}

	// Find a TOAST page via InspectToastPointers and corrupt its bytes directly on disk.
	var toastPage page.ID
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		tbl, ok := mgr.Latest().Table("docs")
		if !ok {
			return errors.New("docs not found")
		}
		cur, err := (btree.Table{Root: tbl.RootPageID}).OpenCursor(ctx, rtx)
		if err != nil {
			return err
		}
		defer func() { _ = cur.Close() }()
		if ok, err := cur.First(ctx); err != nil || !ok {
			return fmt.Errorf("First: ok=%v err=%w", ok, err)
		}
		rowBytes, err := cur.Value(ctx)
		if err != nil {
			return err
		}
		ptrs, err := record.InspectToastPointers(rowBytes, tbl.RecordSchema())
		if err != nil || len(ptrs) == 0 {
			return fmt.Errorf("InspectToastPointers: len=%d err=%w", len(ptrs), err)
		}
		toastPage = ptrs[0].Pointer.FirstPageID
		return nil
	}); err != nil {
		t.Fatalf("locate toast page: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	f, err := fsys.Open("corrupt.db", vfs.OpenOptions{})
	if err != nil {
		t.Fatalf("fsys.Open: %v", err)
	}
	var bad [8]byte
	if _, err := f.WriteAt(bad[:], int64(toastPage)*page.PageSize+32); err != nil {
		_ = f.Close()
		t.Fatalf("WriteAt: %v", err)
	}
	_ = f.Close()

	p2 := openTestPager(t, fsys, "corrupt.db")
	if _, err := db.VerifyDatabase(ctx, p2, nil, db.VerifyOptions{}); !errors.Is(err, db.ErrCorrupt) {
		t.Fatalf("corrupted TOAST page VerifyDatabase err = %v, want db.ErrCorrupt", err)
	}
}

func TestVerifyDatabase_ConcurrentRaceAndDST(t *testing.T) {
	ctx := t.Context()
	sim, err := simvfs.New(simvfs.SimFSOptions{})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}
	p := openTestPager(t, sim, "dst_verify.db")

	var mgr *catalog.Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		mgr, err = catalog.Load(ctx, rtx)
		return err
	}); err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}

	execStmtPRQL(t, ctx, p, mgr, `
create table articles { id = int primary_key, title = text, body = text }
insert articles [{ id = 1, title = "hello", body = "world" }]
`)

	// Concurrent VerifyDatabase alongside readers & writers under -race.
	var wg sync.WaitGroup
	for g := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 4 {
				if id == 0 {
					execStmtPRQL(t, ctx, p, mgr, fmt.Sprintf(
						`insert articles [{ id = %d, title = "t", body = "b" }]`, 10+i,
					))
				} else {
					if _, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{}); err != nil {
						t.Errorf("concurrent VerifyDatabase: %v", err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()

	// Checkpoint + crash simulation (power loss without Close) -> reopen & VerifyDatabase.
	if _, err := p.Checkpoint(ctx, pager.CheckpointPassive); err != nil {
		t.Fatalf("CheckpointPassive: %v", err)
	}
	simCrashed, err := sim.CrashPowerLoss(99, simvfs.CrashOptions{})
	if err != nil {
		t.Fatalf("sim.CrashPowerLoss: %v", err)
	}
	pRec, err := pager.Open(ctx, "dst_verify.db", pager.Options{FS: simCrashed})
	if err != nil {
		t.Fatalf("reopen crashed simvfs: %v", err)
	}
	defer func() { _ = pRec.Close() }()

	rep, err := db.VerifyDatabase(ctx, pRec, nil, db.VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyDatabase after crash recovery: %v", err)
	}
	accounted := 1 + rep.FreePages + rep.SchemaPages + rep.TablePages +
		rep.IndexPages + rep.ToastPages + rep.TextIndexPages
	if uint32(accounted) != rep.TotalPages {
		t.Fatalf("recovered accounting mismatch: %d != %d", accounted, rep.TotalPages)
	}
}

func TestNormalizeQueryError_HighPrioritySentinelsNotWrapped(t *testing.T) {
	highPriority := []struct {
		name string
		raw  error
		want error
	}{
		{"corrupt", fmt.Errorf("syntax error at line 1, column 1: %w", page.ErrCorruptPage), db.ErrCorrupt},
		{"closed", fmt.Errorf("sema: %w", pager.ErrClosed), db.ErrClosed},
		{"locked", fmt.Errorf("syntax error at line 2, column 3: %w", vfs.ErrLocked), db.ErrLocked},
		{"invalid key", fmt.Errorf("sema: %w", page.ErrInvalidKey), db.ErrInvalidKey},
		{"key rotation", fmt.Errorf("sema: %w", page.ErrKeyRotationRequired), db.ErrKeyRotationRequired},
		{"read only", fmt.Errorf("sema: %w", pager.ErrReadOnly), db.ErrReadOnly},
		{"memory limit", fmt.Errorf("sema: %w", exec.ErrMemoryLimitExceeded), db.ErrMemoryLimitExceeded},
		{"wal limit", fmt.Errorf("sema: %w", pager.ErrWALSizeLimitExceeded), db.ErrWALSizeLimitExceeded},
		{"tx state", fmt.Errorf("sema: %w", pager.ErrTxClosed), db.ErrTxState},
		{"unsupported format", fmt.Errorf("sema: %w", page.ErrUnsupportedFormat), db.ErrUnsupportedFormat},
		{"buffer pool", fmt.Errorf("sema: %w", pager.ErrBufferPoolExhausted), db.ErrBufferPoolExhausted},
		{"unimplemented", fmt.Errorf("sema: %w", prql.ErrUnimplemented), db.ErrUnimplemented},
	}
	for _, tc := range highPriority {
		t.Run(tc.name, func(t *testing.T) {
			got := db.NormalizeQueryError(tc.raw, "from t")
			if !errors.Is(got, tc.want) {
				t.Fatalf("NormalizeQueryError = %v, want errors.Is(..., %v)", got, tc.want)
			}
			if synErr, ok := errors.AsType[*db.SyntaxError](got); ok && synErr != nil {
				t.Fatalf("high-priority sentinel %v must not be wrapped in *SyntaxError: %v", tc.want, got)
			}
			if semErr, ok := errors.AsType[*db.SemanticError](got); ok && semErr != nil {
				t.Fatalf("high-priority sentinel %v must not be wrapped in *SemanticError: %v", tc.want, got)
			}
		})
	}
}

func TestVerifyDatabase_TypedNilTxAndEncryptedDB(t *testing.T) {
	ctx := t.Context()
	fsys := vfs.NewMemFS()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	p, err := pager.Open(ctx, "enc.db", pager.Options{
		FS:            fsys,
		EncryptionKey: key,
		ReservedBytes: page.MinEncryptedReserve,
	})
	if err != nil {
		t.Fatalf("pager.Open(encrypted): %v", err)
	}
	defer func() { _ = p.Close() }()

	// Typed-nil ReadTx / WriteTx must return ErrTxState without panicking.
	var nilRTX *pager.ReadTx
	if _, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{Tx: nilRTX}); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("typed-nil ReadTx err = %v, want db.ErrTxState", err)
	}
	var nilWTX *pager.WriteTx
	if _, err := db.VerifyDatabase(ctx, p, nil, db.VerifyOptions{Tx: nilWTX}); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("typed-nil WriteTx err = %v, want db.ErrTxState", err)
	}

	var mgr *catalog.Manager
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var lerr error
		mgr, lerr = catalog.Load(ctx, rtx)
		return lerr
	}); err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	execStmtPRQL(t, ctx, p, mgr, `
create table secrets { id = int primary_key, tag = text, body = text }
create index idx_secrets_tag on secrets { tag }
insert secrets [
  { id = 1, tag = "k1", body = "`+strings.Repeat("secret-", 1500)+`" },
  { id = 2, tag = "k2", body = "short" }
]
`)
	rep, err := db.VerifyDatabase(ctx, p, mgr.Latest(), db.VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyDatabase(encrypted): %v", err)
	}
	accounted := 1 + rep.FreePages + rep.SchemaPages + rep.TablePages +
		rep.IndexPages + rep.ToastPages + rep.TextIndexPages
	if uint32(accounted) != rep.TotalPages || rep.VerifiedTables != 1 || rep.ToastPages == 0 {
		t.Fatalf("unexpected encrypted VerifyReport: %+v", rep)
	}
}
