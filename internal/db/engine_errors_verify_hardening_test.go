package db

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/vfs"
)

type failingCloseFile struct {
	vfs.File
	failClose *atomic.Bool
}

func (f *failingCloseFile) Close() error {
	err := f.File.Close()
	if f.failClose.Load() {
		return errors.New("injected close io error")
	}
	return err
}

type failingCloseFS struct {
	vfs.FS
	failClose atomic.Bool
}

func (fs *failingCloseFS) Open(name string, opts vfs.OpenOptions) (vfs.File, error) {
	f, err := fs.FS.Open(name, opts)
	if err != nil {
		return nil, err
	}
	return &failingCloseFile{File: f, failClose: &fs.failClose}, nil
}

func TestOptionsValidateAndOpenReaderAtReservedBytes(t *testing.T) {
	ctx := t.Context()
	key := bytes.Repeat([]byte{0x42}, 32)

	for _, tc := range []struct {
		name string
		opts Options
		want error
	}{
		{
			name: "plaintext_nonzero_reserve",
			opts: Options{ReservedBytes: page.MinEncryptedReserve},
			want: ErrInvalidArgument,
		},
		{
			name: "encrypted_below_min_reserve",
			opts: Options{EncryptionKey: key, ReservedBytes: page.MinEncryptedReserve - 1},
			want: ErrInvalidArgument,
		},
		{
			name: "encrypted_above_max_reserve",
			opts: Options{EncryptionKey: key, ReservedBytes: page.MaxEncryptedReserve + 1},
			want: ErrInvalidArgument,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.opts.Validate(); !errors.Is(err, tc.want) {
				t.Fatalf("Validate() = %v, want %v", err, tc.want)
			}
			_, err := OpenReaderAt(ctx, bytes.NewReader(make([]byte, page.PageSize)), page.PageSize, tc.opts)
			if !errors.Is(err, tc.want) {
				t.Fatalf("OpenReaderAt() = %v, want %v", err, tc.want)
			}
		})
	}

	// Valid encrypted DB with custom ReservedBytes opens cleanly via OpenReaderAt.
	mem := vfs.NewMemFS()
	eng, err := Open(ctx, "enc.db", Options{
		FS:            mem,
		EncryptionKey: key,
		ReservedBytes: 64,
	})
	if err != nil {
		t.Fatalf("Open encrypted: %v", err)
	}
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := mem.Open("enc.db", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	fi, err := mem.Stat("enc.db")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, fi.Size())
	if _, err := raw.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReaderAt(ctx, bytes.NewReader(buf), int64(len(buf)), Options{
		EncryptionKey: key,
		ReservedBytes: 64,
	})
	if err != nil {
		t.Fatalf("OpenReaderAt valid encrypted reserved bytes: %v", err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	// ReservedBytes: 0 auto-detects; mismatched non-zero ReservedBytes is rejected.
	roAuto, err := OpenReaderAt(ctx, bytes.NewReader(buf), int64(len(buf)), Options{
		EncryptionKey: key,
	})
	if err != nil {
		t.Fatalf("OpenReaderAt auto-detect reserved bytes: %v", err)
	}
	if err := roAuto.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReaderAt(ctx, bytes.NewReader(buf), int64(len(buf)), Options{
		EncryptionKey: key,
		ReservedBytes: 40,
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("OpenReaderAt mismatched reserved bytes = %v, want ErrInvalidArgument", err)
	}
}

func TestEngineClose_TxActiveRetryVsFatalMarksClosed(t *testing.T) {
	ctx := t.Context()

	// ErrTxActive resets e.closing and leaves engine usable.
	eng := openInternalTestEngine(t, Options{})
	rtx, err := eng.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(); !errors.Is(err, ErrTxState) {
		_ = rtx.Close()
		t.Fatalf("Close with active ReadTx = %v, want ErrTxState", err)
	}
	if eng.closed.Load() {
		_ = rtx.Close()
		t.Fatal("engine must not be marked closed on ErrTxActive")
	}
	if err := rtx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close after releasing ReadTx: %v", err)
	}

	// Non-ErrTxActive close error marks engine closed.
	ffs := &failingCloseFS{FS: vfs.NewMemFS()}
	eng2, err := Open(ctx, "failclose.db", Options{FS: ffs})
	if err != nil {
		t.Fatal(err)
	}
	ffs.failClose.Store(true)
	if err := eng2.Close(); err == nil {
		t.Fatal("expected injected close error")
	}
	if !eng2.closed.Load() {
		t.Fatal("engine must be marked closed after fatal Close error")
	}
	if err := eng2.checkOpen(); !errors.Is(err, ErrClosed) {
		t.Fatalf("checkOpen after fatal Close = %v, want ErrClosed", err)
	}
	if _, err := eng2.BeginRead(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("BeginRead after fatal Close = %v, want ErrClosed", err)
	}
	if err := eng2.Close(); err != nil {
		t.Fatalf("second Close after fatal Close = %v, want nil", err)
	}
}

func TestEngineVerify_ConcurrentDDLSnapshotConsistency(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table base { id = int primary_key, body = text };`); err != nil {
		t.Fatal(err)
	}
	// Insert a TOASTed row to exercise forEachTableToast and Verify together.
	big := strings.Repeat("x", 12000)
	if _, err := eng.Exec(ctx, fmt.Sprintf(`insert base [ { id = 1, body = "%s" } ];`, big)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 10 {
			name := fmt.Sprintf("ddl_%d", i)
			if _, err := eng.Exec(ctx, fmt.Sprintf(`create table %s { id = int primary_key };`, name)); err != nil {
				t.Errorf("create %s: %v", name, err)
				return
			}
			if _, err := eng.Exec(ctx, fmt.Sprintf(`insert %s [ { id = 1 } ];`, name)); err != nil {
				t.Errorf("insert %s: %v", name, err)
				return
			}
			if _, err := eng.Exec(ctx, fmt.Sprintf(`drop table %s;`, name)); err != nil {
				t.Errorf("drop %s: %v", name, err)
				return
			}
		}
	})
	wg.Go(func() {
		for range 15 {
			rep, err := eng.Verify(ctx, VerifyOptions{})
			if err != nil {
				t.Errorf("Verify during concurrent DDL: %v", err)
				return
			}
			if rep.VerifiedTables < 1 || rep.ToastPages < 1 {
				t.Errorf("unexpected VerifyReport: %+v", rep)
				return
			}
		}
	})
	wg.Wait()

	stats, err := eng.StorageStats(ctx, StorageStatsOptions{IncludeToast: true})
	if err != nil {
		t.Fatalf("StorageStats: %v", err)
	}
	foundToast := false
	for _, s := range stats {
		if s.Kind == "toast" && s.TableName == "base" && s.PageCount > 0 {
			foundToast = true
		}
	}
	if !foundToast {
		t.Fatalf("expected toast rollup for table base in %+v", stats)
	}
}

func TestNormalizeErrorAndQueryError_SentinelsAndBackticks(t *testing.T) {
	// plan.ErrUnsupported maps to db.ErrUnimplemented (not wrapped in *SemanticError).
	if got := NormalizeError(plan.ErrUnsupported); !errors.Is(got, ErrUnimplemented) {
		t.Fatalf("NormalizeError(plan.ErrUnsupported) = %v, want ErrUnimplemented", got)
	}
	gotPlanQ := NormalizeQueryError(plan.ErrUnsupported, "src")
	if !errors.Is(gotPlanQ, ErrUnimplemented) {
		t.Fatalf("NormalizeQueryError(plan.ErrUnsupported) = %v, want ErrUnimplemented", gotPlanQ)
	}
	if _, isSem := errors.AsType[*SemanticError](gotPlanQ); isSem {
		t.Fatalf("plan.ErrUnsupported unexpectedly wrapped in *SemanticError: %v", gotPlanQ)
	}

	// Backtick identifier containing lexer-like text must preserve ErrNotFound/ErrAlreadyExists.
	notFoundErr := fmt.Errorf("%w: table `invalid date literal`", ErrNotFound)
	normNF := NormalizeQueryError(notFoundErr, "from `invalid date literal`")
	if !errors.Is(normNF, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", normNF)
	}
	if _, isSyn := errors.AsType[*SyntaxError](normNF); isSyn {
		t.Fatalf("ErrNotFound with lexer-like identifier misclassified as SyntaxError: %v", normNF)
	}

	existsErr := fmt.Errorf("%w: table `unclosed '`", ErrAlreadyExists)
	normEX := NormalizeQueryError(existsErr, "create table `unclosed '` { id = int }")
	if !errors.Is(normEX, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", normEX)
	}
	if _, isSyn := errors.AsType[*SyntaxError](normEX); isSyn {
		t.Fatalf("ErrAlreadyExists with lexer-like identifier misclassified as SyntaxError: %v", normEX)
	}

	// Exported prql lexer sentinels produce *SyntaxError wrapping ErrInvalidArgument.
	for _, lexErr := range []error{
		prql.ErrUnterminatedString,
		prql.ErrInvalidDate,
		prql.ErrInvalidUTF8,
	} {
		got := NormalizeQueryError(fmt.Errorf("wrapped: %w", lexErr), "src")
		syn, isSyn := errors.AsType[*SyntaxError](got)
		if !isSyn || syn == nil {
			t.Fatalf("NormalizeQueryError(%v) = %T (%v), want *SyntaxError", lexErr, got, got)
		}
		if !errors.Is(got, ErrInvalidArgument) {
			t.Fatalf("NormalizeQueryError(%v) missing ErrInvalidArgument: %v", lexErr, got)
		}
		if syn.Source != "src" {
			t.Fatalf("NormalizeQueryError(%v) Source = %q, want %q", lexErr, syn.Source, "src")
		}
	}

	// Anchored prql: bracket-balance prefixes match only at start of error message.
	for _, msg := range []string{
		"prql: unclosed '(' in statement",
		"prql: unexpected closing ')'",
		"prql: mismatched ']' closing '('",
	} {
		if syn := tryParseSyntaxError(errors.New(msg), "src"); syn == nil {
			t.Fatalf("tryParseSyntaxError(%q) = nil, want *SyntaxError", msg)
		}
		if syn := tryParseSyntaxError(errors.New("prefix "+msg), "src"); syn != nil {
			t.Fatalf("embedded %q matched *SyntaxError: %+v", msg, syn)
		}
	}

	// Embedded or zero-line/col "syntax error at line ..." must not parse as *SyntaxError.
	for _, msg := range []string{
		"prefix syntax error at line 2, column 3: nope",
		"syntax error at line 0, column 1: bad",
		"syntax error at line 1, column 0: bad",
	} {
		if syn := tryParseSyntaxError(errors.New(msg), "src"); syn != nil {
			t.Fatalf("tryParseSyntaxError(%q) = %+v, want nil", msg, syn)
		}
	}
}

func TestLazyVirtualTableProvider(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table widgets { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	rtx, err := eng.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()
	ectx := eng.newExecContext(rtx.tx, rtx.cat, nil, nil)
	if _, ok := ectx.VirtualTables.(*lazyVirtualTableProvider); !ok {
		t.Fatalf("newExecContext VirtualTables = %T, want *lazyVirtualTableProvider", ectx.VirtualTables)
	}

	const q = `from information_schema.tables | filter table_name == "widgets" | select { table_name }`
	rows, err := eng.Query(ctx, q)
	if err != nil {
		t.Fatalf("Query information_schema.tables: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatalf("expected widgets row, err=%v", rows.Err())
	}
	var name string
	if err := rows.Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "widgets" {
		t.Fatalf("table_name = %q, want widgets", name)
	}
}

func TestEngine_RejectsSingleQuotedStrings(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key, name = text };`); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`from t | filter name == 'abc'`,
		`from t | filter name == '''abc'''`,
		`from t | filter name == r'abc'`,
		`from t | filter name == f'abc'`,
		`from t | filter name == x'00'`,
		`from t | select { v = f"{ 'a' }" }`,
	} {
		_, err := eng.Query(ctx, bad)
		if err == nil {
			t.Fatalf("Query(%q) succeeded, want error", bad)
		}
		if _, ok := errors.AsType[*SyntaxError](err); !ok {
			t.Fatalf("Query(%q) err = %T (%v), want *SyntaxError", bad, err, err)
		}
		if !strings.Contains(err.Error(), "single-quoted strings are not supported; use double quotes") {
			t.Fatalf("Query(%q) err = %q, missing double-quote guidance", bad, err.Error())
		}
	}
}
