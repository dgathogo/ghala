package ghala

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/pager"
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

	if _, err := d.Exec(ctx, `insert t [ { id = 1, v = 'a' } ];`); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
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

func TestDBExplain_AllowAnalyzeGuard(t *testing.T) {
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
		`from t`,
		WithExplainAllowAnalyze(false),
		WithExplainAnalyze(true),
	); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("WithExplainAllowAnalyze(false)+WithExplainAnalyze(true) = %v, want ErrReadOnly", err)
	}
	if _, err := d.Explain(
		ctx,
		`explain analyze from t`,
		WithExplainAllowAnalyze(false),
	); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("inline explain analyze with AllowAnalyze(false) = %v, want ErrReadOnly", err)
	}
	if _, err := d.Explain(ctx, `from t`, WithExplainAllowAnalyze(false)); err != nil {
		t.Fatalf("non-analyze explain with AllowAnalyze(false): %v", err)
	}
}

func TestInspectHeaderActiveSlotAndFreelistTrunks(t *testing.T) {
	ctx := t.Context()
	missing := filepath.Join(t.TempDir(), "does-not-exist.db")
	rep, err := InspectHeader(missing)
	if err == nil {
		t.Fatal("expected error for missing DB")
	}
	if rep.Superblock.ActiveSlot != -1 {
		t.Fatalf("pre-decode ActiveSlot = %d, want -1", rep.Superblock.ActiveSlot)
	}

	// buildInspectOptions clears superseded EncryptionKey.
	var capturedFirst []byte
	cfg := buildInspectOptions([]InspectOption{
		inspectOptionFunc(func(o *pager.InspectOptions) {
			capturedFirst = []byte("12345678901234567890123456789012")
			o.EncryptionKey = capturedFirst
		}),
		WithInspectKey([]byte("abcdefghijklmnopqrstuvwxyz012345")),
	})
	defer clear(cfg.EncryptionKey)
	for i, b := range capturedFirst {
		if b != 0 {
			t.Fatalf("superseded EncryptionKey byte %d not cleared: %x", i, b)
		}
	}

	// Create and free enough pages to populate a freelist trunk.
	path := filepath.Join(t.TempDir(), "free.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `create table big { id = int primary_key, payload = text };`); err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("p", 3500)
	for i := range 30 {
		q := fmt.Sprintf(`insert big [ { id = %d, payload = '%s' } ];`, i, payload)
		if _, err := d.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(ctx, `from big | delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Checkpoint(ctx, CheckpointRestart); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	fl, err := InspectFreelist(path)
	if err != nil {
		t.Fatalf("InspectFreelist: %v", err)
	}
	if len(fl.Trunks) == 0 {
		t.Fatalf("expected at least one freelist trunk after deleting rows, got %+v", fl)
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
	if _, err := d.Exec(ctx, `insert t [ { id = 1, name = 'alice' } ];`); err != nil {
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
