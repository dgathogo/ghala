package ghala

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/vfs"
)

type failingCloseFile struct {
	vfs.File
	failClose *atomic.Bool
}

func (f *failingCloseFile) Close() error {
	err := f.File.Close()
	if f.failClose.Load() {
		return errors.New("injected close error")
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

func TestDBClose_RetryableErrTxStateAndFatalClose(t *testing.T) {
	ctx := t.Context()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if d.IsClosed() {
		t.Fatal("open DB must not report IsClosed()")
	}
	if !(*DB)(nil).IsClosed() {
		t.Fatal("nil DB must report IsClosed()")
	}

	sqlDB := d.SQLDB()
	rtx, err := d.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); !errors.Is(err, ErrTxState) {
		_ = rtx.Close()
		t.Fatalf("Close with active ReadTx = %v, want ErrTxState", err)
	}
	if d.IsClosed() {
		_ = rtx.Close()
		t.Fatal("DB must remain open after ErrTxState")
	}
	if got := d.SQLDB(); got != sqlDB {
		_ = rtx.Close()
		t.Fatal("SQLDB handle must be preserved across retryable Close ErrTxState")
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = rtx.Close()
		t.Fatalf("SQLDB must remain usable after ErrTxState: %v", err)
	}
	if err := rtx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close retry after ReadTx closed: %v", err)
	}
	if !d.IsClosed() {
		t.Fatal("DB must report IsClosed() after successful Close")
	}
	if err := sqlDB.PingContext(ctx); err == nil {
		t.Fatal("SQLDB must fail after DB.Close succeeds")
	}

	// Fatal pager close error marks DB closed immediately and closes SQLDB.
	ffs := &failingCloseFS{FS: vfs.NewMemFS()}
	eng, err := db.Open(ctx, "fatal.db", db.Options{FS: ffs})
	if err != nil {
		t.Fatal(err)
	}
	d2 := &DB{eng: eng}
	sqlDB2 := d2.SQLDB()
	ffs.failClose.Store(true)
	if err := d2.Close(); err == nil {
		t.Fatal("expected fatal close error")
	}
	if !d2.IsClosed() {
		t.Fatal("DB must report IsClosed() after fatal Close error")
	}
	if err := sqlDB2.PingContext(ctx); err == nil {
		t.Fatal("SQLDB must be closed after fatal DB.Close error")
	}
}

func TestDBCheckpoint_PreservesPartialResultOnError(t *testing.T) {
	ctx := t.Context()
	d, err := Open(filepath.Join(t.TempDir(), "ckpt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Exec(ctx, `create table t { id = int primary_key, v = text };`); err != nil {
		t.Fatal(err)
	}
	rtx, err := d.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()

	if _, err := d.Exec(ctx, `insert t [ { id = 1, v = "a" } ];`); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	res, err := d.Checkpoint(waitCtx, CheckpointRestart)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Checkpoint blocked by reader = %v, want context.DeadlineExceeded", err)
	}
	if res.Mode != CheckpointRestart {
		t.Fatalf("partial res.Mode = %v, want CheckpointRestart", res.Mode)
	}
	if res.WALSizeBytes == 0 || res.BlockedByReaderLSN == 0 {
		t.Fatalf("expected non-zero partial diagnostics on blocked Checkpoint, got %+v", res)
	}
}

func TestDBExplain_AnalyzeOptionBehavior(t *testing.T) {
	ctx := t.Context()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Explain(
		ctx,
		`explain analyze from t`,
		WithExplainAnalyze(false),
	); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("inline explain analyze with WithExplainAnalyze(false) = %v, want ErrReadOnly", err)
	}
	if _, err := d.Explain(
		ctx,
		`explain analyze from t`,
		WithExplainAnalyze(true),
		WithExplainAnalyze(false),
	); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("inline explain analyze with trailing WithExplainAnalyze(false) = %v, want ErrReadOnly", err)
	}
	if rep, err := d.Explain(
		ctx,
		`from t`,
		WithExplainAnalyze(false),
		WithExplainAnalyze(true),
	); err != nil || !rep.Analyze {
		t.Fatalf("explain with trailing WithExplainAnalyze(true) = (%v, %v), want Analyze=true", rep, err)
	}
	if _, err := d.Explain(ctx, `from t`, WithExplainAnalyze(false)); err != nil {
		t.Fatalf("non-analyze explain with WithExplainAnalyze(false): %v", err)
	}
	if rep, err := d.Explain(ctx, `explain analyze from t`); err != nil || !rep.Analyze {
		t.Fatalf("inline explain analyze without option = (%v, %v), want Analyze=true", rep, err)
	}
}

func TestRowFinishErrAndErrorFormattingAndOptionsAndColumnTypes(t *testing.T) {
	ctx := t.Context()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Exec(ctx, `create table t { id = int primary_key, name = text };`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `insert t [ { id = 1, name = "alice" } ];`); err != nil {
		t.Fatal(err)
	}

	// ColumnTypes using non-cloning internal accessors.
	rows, err := d.Query(ctx, `from t | select { id, name }`)
	if err != nil {
		t.Fatal(err)
	}
	cts := rows.ColumnTypes()
	if len(cts) != 2 || cts[0].Name != "id" || cts[0].TypeName != "int" || cts[0].Nullable ||
		cts[1].Name != "name" || cts[1].TypeName != "text" || !cts[1].Nullable {
		t.Fatalf("unexpected ColumnTypes: %+v", cts)
	}
	_ = rows.Close()

	// Row.Scan surfaces non-nil rows.Err() from Next() rather than ErrNoRows.
	cctx, cancel := context.WithCancel(ctx)
	openedRows, err := d.Query(cctx, `from t | select { id }`)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	var id int64
	if err := (&Row{rows: openedRows}).Scan(&id); !errors.Is(err, context.Canceled) {
		t.Fatalf("Row.Scan with canceled Next() = %v, want context.Canceled", err)
	}

	// SyntaxError.Error() all branches including empty Message with Line/Column > 0.
	baseErr := errors.New("boom")
	for _, tc := range []struct {
		err  *SyntaxError
		want string
	}{
		{&SyntaxError{Line: 2, Column: 3, Message: "bad"}, "syntax error at line 2, column 3: bad"},
		{&SyntaxError{Line: 2, Column: 3, Err: baseErr}, "syntax error at line 2, column 3: boom"},
		{&SyntaxError{Line: 2, Column: 3}, "syntax error at line 2, column 3"},
		{&SyntaxError{Message: "oops"}, "syntax error: oops"},
		{&SyntaxError{Err: baseErr}, "boom"},
		{&SyntaxError{}, "syntax error"},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Fatalf("SyntaxError(%+v).Error() = %q, want %q", tc.err, got, tc.want)
		}
	}

	// SemanticError.Error() all branches.
	for _, tc := range []struct {
		err  *SemanticError
		want string
	}{
		{&SemanticError{Message: "bad col"}, "bad col"},
		{&SemanticError{Err: baseErr}, "boom"},
		{&SemanticError{}, "semantic error"},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Fatalf("SemanticError(%+v).Error() = %q, want %q", tc.err, got, tc.want)
		}
	}

	// WithEncryption rejects invalid key lengths before cloning and accepts 32-byte keys.
	for _, bad := range [][]byte{nil, []byte("short"), make([]byte, 33)} {
		if _, err := Open(":memory:", WithEncryption(bad)); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("WithEncryption(len=%d) = %v, want ErrInvalidKey", len(bad), err)
		}
	}
	encDB, err := Open(filepath.Join(t.TempDir(), "enc.db"), WithEncryption(make([]byte, 32)))
	if err != nil {
		t.Fatalf("WithEncryption(len=32): %v", err)
	}
	_ = encDB.Close()
}
