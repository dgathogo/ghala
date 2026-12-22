package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"ghala.dev/internal/db"
	"ghala.dev/internal/vfs"
)

func TestConnectorAndStandaloneConn_RetryableCloseOnErrTxState(t *testing.T) {
	ctx := t.Context()

	// 1. Owned connector preserves engine on ErrTxState and closes cleanly on retry.
	eng, err := db.Open(ctx, "retry.db", db.Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Exec(ctx, `create table items { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Exec(ctx, `insert items [ { id = 1 } ];`); err != nil {
		t.Fatal(err)
	}
	connector := NewEngineConnector(eng, true)
	dc, err := connector.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Hold an unclosed autocommit driver.Rows snapshot holding a pager ReadTx.
	rows, err := dc.(driver.QueryerContext).QueryContext(ctx, `from items`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := connector.(*dsnConnector).Close(); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("connector.Close with open rows = %v, want db.ErrTxState", err)
	}
	if eng.IsClosed() {
		t.Fatal("engine must remain open after retryable ErrTxState from connector.Close")
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := connector.(*dsnConnector).Close(); err != nil {
		t.Fatalf("retry connector.Close after closing rows: %v", err)
	}
	if !eng.IsClosed() {
		t.Fatal("engine must be closed after successful connector.Close retry")
	}
	// Previously issued conn now reports invalid and ResetSession returns ErrBadConn.
	c := dc.(*conn)
	if c.IsValid() {
		t.Fatal("issued conn must be invalid after connector.Close")
	}
	if err := c.ResetSession(ctx); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession after connector.Close = %v, want driver.ErrBadConn", err)
	}

	// 2. Standalone (*Driver).Open conn (closeEng: true) retries cleanly after rows close.
	drv := &Driver{}
	rawConn, err := drv.Open(filepath.Join(t.TempDir(), "standalone.db"))
	if err != nil {
		t.Fatal(err)
	}
	sc := rawConn.(*conn)
	if _, err := sc.ExecContext(ctx, `create table t { id = int primary_key };`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `insert t [ { id = 1 } ];`, nil); err != nil {
		t.Fatal(err)
	}
	sRows, err := sc.QueryContext(ctx, `from t`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.Close(); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("standalone conn.Close with open rows = %v, want db.ErrTxState", err)
	}
	if sc.eng.IsClosed() {
		t.Fatal("standalone engine must remain open on retryable ErrTxState")
	}
	if err := sRows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sc.Close(); err != nil {
		t.Fatalf("standalone conn.Close retry: %v", err)
	}
	if !sc.eng.IsClosed() {
		t.Fatal("standalone engine must be closed after retry")
	}
}

func TestConn_ActiveTxRollbackOnCloseAndBorrowedEngineClose(t *testing.T) {
	ctx := t.Context()
	eng, err := db.Open(ctx, "borrowed.db", db.Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	connector := NewEngineConnector(eng, false)
	dc, err := connector.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := dc.(*conn)
	txObj, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, `insert t [ { id = 1 } ];`, nil); err != nil {
		t.Fatal(err)
	}
	// Closing conn rolls back active tx and releases writer serialization.
	if err := c.Close(); err != nil {
		t.Fatalf("conn.Close with active tx: %v", err)
	}
	_ = txObj
	// A fresh write tx succeeds immediately since writer lock was released.
	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite after conn.Close: %v", err)
	}
	if err := wtx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Closing borrowed engine externally invalidates issued conn.
	dc2, err := connector.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	if dc2.(*conn).IsValid() {
		t.Fatal("conn backed by externally closed engine must report IsValid() == false")
	}
	if err := dc2.(*conn).ResetSession(ctx); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession on externally closed engine = %v, want driver.ErrBadConn", err)
	}
}

func TestConvertNamedValues_Validation(t *testing.T) {
	tests := []struct {
		name string
		args []driver.NamedValue
	}{
		{name: "negative_ordinal", args: []driver.NamedValue{{Ordinal: -1, Value: 1}}},
		{name: "oversized_maxint", args: []driver.NamedValue{{Ordinal: math.MaxInt, Value: 1}}},
		{name: "above_max_param_index", args: []driver.NamedValue{{Ordinal: db.MaxParamIndex + 1, Value: 1}}},
		{name: "duplicate_ordinal", args: []driver.NamedValue{{Ordinal: 1, Value: "a"}, {Ordinal: 1, Value: "b"}}},
		{
			name: "colliding_zero_and_explicit",
			args: []driver.NamedValue{{Ordinal: 2, Value: "a"}, {Ordinal: 0, Value: "b"}},
		},
		{name: "sparse_ordinal", args: []driver.NamedValue{{Ordinal: 3, Value: "c"}}},
		{name: "sparse_max_param", args: []driver.NamedValue{{Ordinal: db.MaxParamIndex, Value: "c"}}},
		{
			name: "colliding_zero_and_one",
			args: []driver.NamedValue{{Ordinal: 0, Value: "a"}, {Ordinal: 1, Value: "b"}},
		},
		{
			name: "mixed_named_and_positional",
			args: []driver.NamedValue{{Name: "a", Value: 1}, {Ordinal: 1, Value: 2}},
		},
		{name: "too_many_args", args: make([]driver.NamedValue, db.MaxParamIndex+1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := convertNamedValues(tc.args); !errors.Is(err, db.ErrInvalidArgument) {
				t.Fatalf("convertNamedValues(%s) = %v, want db.ErrInvalidArgument", tc.name, err)
			}
		})
	}

	got, err := convertNamedValues([]driver.NamedValue{{Ordinal: 2, Value: "b"}, {Ordinal: 1, Value: "a"}})
	if err != nil {
		t.Fatalf("valid out-of-order ordinals failed: %v", err)
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got %v, want [a b]", got)
	}
}

func TestTx_ConcurrentCommitRollbackAndStmtQueryTx(t *testing.T) {
	ctx := t.Context()
	eng, err := db.Open(ctx, "txrace.db", db.Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Exec(ctx, `insert t [ { id = 1 } ];`); err != nil {
		t.Fatal(err)
	}
	connector := NewEngineConnector(eng, false)
	dc, err := connector.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dc.Close() }()
	c := dc.(*conn)

	// Prepared statement QueryContext inside both read-only and read-write transactions.
	st, err := c.PrepareContext(ctx, `from t | filter id == $1`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, ro := range []bool{true, false} {
		txObj, err := c.BeginTx(ctx, driver.TxOptions{ReadOnly: ro})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := st.(driver.StmtQueryContext).QueryContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: int64(1)}})
		if err != nil {
			_ = txObj.Rollback()
			t.Fatalf("StmtQueryContext (readOnly=%v): %v", ro, err)
		}
		dest := make([]driver.Value, 1)
		if err := rows.Next(dest); err != nil {
			_ = rows.Close()
			_ = txObj.Rollback()
			t.Fatalf("StmtQueryContext Next (readOnly=%v): %v", ro, err)
		}
		if got, ok := dest[0].(int64); !ok || got != 1 {
			_ = rows.Close()
			_ = txObj.Rollback()
			t.Fatalf("StmtQueryContext id = %v (%T), want int64(1)", dest[0], dest[0])
		}
		if err := rows.Close(); err != nil {
			_ = txObj.Rollback()
			t.Fatal(err)
		}
		if err := txObj.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	// Race Commit and Rollback under -race; Commit/Rollback must be mutually exclusive.
	for range 20 {
		txObj, err := c.BeginTx(ctx, driver.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var commitErr, rollbackErr error
		wg.Go(func() { commitErr = txObj.Commit() })
		wg.Go(func() { rollbackErr = txObj.Rollback() })
		wg.Wait()
		switch {
		case commitErr == nil && errors.Is(rollbackErr, db.ErrTxState):
		case rollbackErr == nil && errors.Is(commitErr, db.ErrTxState):
		default:
			t.Fatalf("unexpected concurrent Commit/Rollback errors: commit=%v rollback=%v", commitErr, rollbackErr)
		}
	}

	// Race conn.Close against tx.Commit/tx.Rollback under -race.
	for range 20 {
		rc, err := connector.Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		txObj, err := rc.(*conn).BeginTx(ctx, driver.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() { _ = rc.Close() })
		wg.Go(func() { _ = txObj.Commit() })
		wg.Go(func() { _ = txObj.Rollback() })
		wg.Wait()
	}
}

func TestConnector_CanceledContextAndNilEngine(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	eng, err := db.Open(t.Context(), "ctx.db", db.Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := NewEngineConnector(eng, false).Connect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Connect with canceled ctx = %v, want context.Canceled", err)
	}
	if _, err := NewEngineConnector(nil, false).Connect(t.Context()); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("Connect on nil-engine connector = %v, want db.ErrClosed", err)
	}
}

func TestParseDSN_EdgeCasesAndWrappedErrors(t *testing.T) {
	if _, _, err := ParseDSN("?read_only=true"); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("empty path DSN = %v, want db.ErrInvalidArgument", err)
	}
	if _, _, err := ParseDSN(":memory:?read_only=%ZZ"); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("bad query escape DSN = %v, want db.ErrInvalidArgument", err)
	}
	if _, _, err := ParseDSN(":memory:?max_value_bytes=notnum"); !errors.Is(err, strconv.ErrSyntax) {
		t.Fatalf("max_value_bytes syntax err = %v, want wrapped strconv.ErrSyntax", err)
	}
	if _, _, err := ParseDSN(":memory:?max_value_bytes=2147483648"); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("max_value_bytes overflow = %v, want db.ErrInvalidArgument", err)
	}
	if _, _, err := ParseDSN(":memory:?plan_cache_size=abc"); !errors.Is(err, strconv.ErrSyntax) {
		t.Fatalf("plan_cache_size syntax err = %v, want wrapped strconv.ErrSyntax", err)
	}
	if _, _, err := ParseDSN(":memory:?slow_query_threshold=bad"); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("slow_query_threshold err = %v, want db.ErrInvalidArgument", err)
	}
	if _, _, err := ParseDSN(":memory:?slow_query_capacity=abc"); !errors.Is(err, strconv.ErrSyntax) {
		t.Fatalf("slow_query_capacity syntax err = %v, want wrapped strconv.ErrSyntax", err)
	}
	if _, _, err := ParseDSN(":memory:?slow_query_capacity=4097"); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("slow_query_capacity overflow = %v, want db.ErrInvalidArgument", err)
	}
	if _, _, err := ParseDSN(":memory:?plan_cache_size=-1"); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("negative plan_cache_size = %v, want db.ErrInvalidArgument", err)
	}
	if _, _, err := ParseDSN(":memory:?encryption_key=" + strings.Repeat("zz", 32)); !errors.Is(err, db.ErrInvalidKey) {
		t.Fatalf("non-hex 64-char encryption_key = %v, want db.ErrInvalidKey", err)
	}
	oversized := strings.Repeat("aa", 100)
	if _, _, err := ParseDSN(":memory:?encryption_key=" + oversized); !errors.Is(err, db.ErrInvalidKey) {
		t.Fatalf("oversized encryption_key = %v, want db.ErrInvalidKey", err)
	}
}
