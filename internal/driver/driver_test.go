package driver_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/db"
	ghaladriver "ghala.dev/internal/driver"
	"ghala.dev/internal/pager"
)

func TestParseDSN(t *testing.T) {
	keyHex := hex.EncodeToString(bytes.Repeat([]byte{0xab}, 32))

	cleanPath, opts, err := ghaladriver.ParseDSN(
		":memory:?read_only=false&no_create=false&durability=power-loss&busy_timeout=2500ms&cache_size=4194304&work_mem=2097152&max_wal_size=8388608&max_value_bytes=65536&auto_checkpoint=128&plan_cache_size=0&reserved_bytes=64&encryption_key=" + keyHex,
	)
	if err != nil {
		t.Fatalf("ParseDSN valid: %v", err)
	}
	if cleanPath != ":memory:" {
		t.Fatalf("cleanPath = %q, want :memory:", cleanPath)
	}
	if opts.ReadOnly || opts.NoCreate || opts.Durability != pager.DurabilityPowerLoss ||
		opts.BusyTimeout != 2500*time.Millisecond || opts.NoBusyTimeout ||
		opts.CacheSizeBytes != 4194304 || opts.WorkMemBytes != 2097152 ||
		opts.MaxWALSizeBytes != 8388608 || opts.MaxValueBytes != 65536 ||
		opts.AutoCheckpointPages != 128 || opts.DisableAutoCheckpoint ||
		opts.PlanCacheSize != -1 || opts.ReservedBytes != 64 || len(opts.EncryptionKey) != 32 {
		t.Fatalf("unexpected parsed opts: %+v", opts)
	}

	// Zero busy_timeout ("0s"), auto_checkpoint=0, encryption_key, read_only=true.
	cleanPath, opts, err = ghaladriver.ParseDSN(
		"/tmp/test.ghala?read_only=true&no_create=1&durability=os-crash&busy_timeout=0s&auto_checkpoint=0&plan_cache_size=64&encryption_key=" + keyHex,
	)
	if err != nil {
		t.Fatalf("ParseDSN valid 2: %v", err)
	}
	if cleanPath != "/tmp/test.ghala" || !opts.ReadOnly || !opts.NoCreate ||
		opts.Durability != pager.DurabilityOSCrash || !opts.NoBusyTimeout ||
		!opts.DisableAutoCheckpoint || opts.AutoCheckpointPages != 0 ||
		opts.PlanCacheSize != 64 || len(opts.EncryptionKey) != 32 {
		t.Fatalf("unexpected parsed opts 2: %+v", opts)
	}

	// Duration string busy_timeout.
	_, opts, err = ghaladriver.ParseDSN("a.ghala?durability=process-crash&busy_timeout=2s")
	if err != nil {
		t.Fatalf("ParseDSN valid 3: %v", err)
	}
	if opts.BusyTimeout != 2*time.Second || opts.NoBusyTimeout || opts.DisableAutoCheckpoint ||
		opts.Durability != pager.DurabilityProcessCrash {
		t.Fatalf("unexpected parsed opts 3: %+v", opts)
	}

	// Invalid DSN cases (including removed v0 options).
	badCases := []struct {
		name string
		dsn  string
		want error
	}{
		{"empty", "", db.ErrInvalidArgument},
		{"unknown param", ":memory:?unknown_opt=1", db.ErrInvalidArgument},
		{"removed mode ro", ":memory:?mode=ro", db.ErrInvalidArgument},
		{"removed mode rw", ":memory:?mode=rw", db.ErrInvalidArgument},
		{"removed key_hex", ":memory:?key_hex=" + keyHex, db.ErrInvalidArgument},
		{"removed disable_auto_checkpoint", ":memory:?disable_auto_checkpoint=true", db.ErrInvalidArgument},
		{"bare ms busy_timeout", ":memory:?busy_timeout=500", db.ErrInvalidArgument},
		{"bad durability", ":memory:?durability=sync", db.ErrInvalidArgument},
		{"bad busy_timeout", ":memory:?busy_timeout=abc", db.ErrInvalidArgument},
		{"negative busy_timeout", ":memory:?busy_timeout=-5ms", db.ErrInvalidArgument},
		{"negative cache_size", ":memory:?cache_size=-1", db.ErrInvalidArgument},
		{"negative work_mem", ":memory:?work_mem=-1", db.ErrInvalidArgument},
		{"malformed work_mem", ":memory:?work_mem=bogus", db.ErrInvalidArgument},
		{"negative max_wal_size", ":memory:?max_wal_size=-1", db.ErrInvalidArgument},
		{"bad max_value_bytes", ":memory:?max_value_bytes=notnum", db.ErrInvalidArgument},
		{"bad auto_checkpoint", ":memory:?auto_checkpoint=-1", db.ErrInvalidArgument},
		{"bad no_create", ":memory:?no_create=maybe", db.ErrInvalidArgument},
		{"bad read_only", ":memory:?read_only=maybe", db.ErrInvalidArgument},
		{"bad plan_cache_size", ":memory:?plan_cache_size=-2", db.ErrInvalidArgument},
		{"negative plan_cache_size", ":memory:?plan_cache_size=-1", db.ErrInvalidArgument},
		{"bad reserved_bytes", ":memory:?reserved_bytes=99999", db.ErrInvalidArgument},
		{"bad key hex", ":memory:?encryption_key=zzzz", db.ErrInvalidKey},
		{"short encryption_key", ":memory:?encryption_key=abcd", db.ErrInvalidKey},
		{"duplicate param", ":memory:?read_only=true&read_only=false", db.ErrInvalidArgument},
		{"busy_timeout overflow", ":memory:?busy_timeout=99999999999999h", db.ErrInvalidArgument},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ghaladriver.ParseDSN(tc.dsn); !errors.Is(err, tc.want) {
				t.Fatalf("ParseDSN(%q) err = %v, want %v", tc.dsn, err, tc.want)
			}
		})
	}
}

func TestDriver_CRUDNamedParamsResultAndErrors(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "sql.ghala")

	sqlDB, err := sql.Open("ghala", dbPath+"?durability=process-crash&busy_timeout=1s")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if err := sqlDB.PingContext(ctx); err != nil {
		t.Fatalf("PingContext: %v", err)
	}

	if _, err := sqlDB.ExecContext(ctx, `
		create table items {
			id = int primary_key autoincrement,
			code = text not_null unique,
			qty = int not_null
		}
	`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Positional params + LastInsertId + RowsAffected.
	res, err := sqlDB.ExecContext(ctx, `insert items [{ code = $1, qty = $2 }]`, "alpha", 10)
	if err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	id1, err := res.LastInsertId()
	if err != nil || id1 != 1 {
		t.Fatalf("LastInsertId = (%d, %v), want (1, nil)", id1, err)
	}
	aff, err := res.RowsAffected()
	if err != nil || aff != 1 {
		t.Fatalf("RowsAffected = (%d, %v), want (1, nil)", aff, err)
	}

	// sql.Named params.
	res, err = sqlDB.ExecContext(
		ctx,
		`insert items [{ code = $code, qty = $qty }]`,
		sql.Named("code", "beta"),
		sql.Named("qty", 25),
	)
	if err != nil {
		t.Fatalf("insert named: %v", err)
	}
	id2, _ := res.LastInsertId()
	if id2 != 2 {
		t.Fatalf("LastInsertId 2 = %d, want 2", id2)
	}

	// Unique constraint error propagation.
	_, err = sqlDB.ExecContext(ctx, `insert items [{ code = $1, qty = $2 }]`, "alpha", 99)
	if !errors.Is(err, db.ErrUniqueViolation) {
		t.Fatalf("duplicate insert err = %v, want db.ErrUniqueViolation", err)
	}

	// Mixed positional + named rejection.
	badRows, err := sqlDB.QueryContext(
		ctx,
		`from items | filter id == $1 && code == $code`,
		1,
		sql.Named("code", "alpha"),
	)
	if badRows != nil {
		_ = badRows.Err()
		_ = badRows.Close()
	}
	if !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("mixed params err = %v, want db.ErrInvalidArgument", err)
	}

	// Prepared statement + ColumnTypes + Query.
	stmt, err := sqlDB.PrepareContext(ctx, `from items | filter qty >= $min | sort { id } | select { id, code, qty }`)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	defer func() { _ = stmt.Close() }()

	rows, err := stmt.QueryContext(ctx, sql.Named("min", 10))
	if err != nil {
		t.Fatalf("stmt.QueryContext: %v", err)
	}
	defer func() { _ = rows.Close() }()

	cts, err := rows.ColumnTypes()
	if err != nil || len(cts) != 3 {
		t.Fatalf("ColumnTypes = (%v, %v), want len 3", cts, err)
	}
	if cts[0].DatabaseTypeName() == "" {
		t.Fatalf("expected non-empty DatabaseTypeName")
	}

	type itemRow struct {
		id   int64
		code string
		qty  int64
	}
	var got []itemRow
	for rows.Next() {
		var r itemRow
		if err := rows.Scan(&r.id, &r.code, &r.qty); err != nil {
			t.Fatalf("rows.Scan: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	if len(got) != 2 || got[0].code != "alpha" || got[1].code != "beta" {
		t.Fatalf("unexpected rows: %+v", got)
	}

	// Returning DML through QueryContext.
	var updatedQty int64
	if err := sqlDB.QueryRowContext(
		ctx,
		`from items | filter code == $1 | update { qty = qty + 5 } | returning { qty }`,
		"alpha",
	).Scan(&updatedQty); err != nil {
		t.Fatalf("update returning: %v", err)
	}
	if updatedQty != 15 {
		t.Fatalf("updatedQty = %d, want 15", updatedQty)
	}
}

func TestDriver_TransactionsMVCCReadOnlyAndIsolation(t *testing.T) {
	ctx := t.Context()
	sqlDB, err := sql.Open("ghala", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	sqlDB.SetMaxOpenConns(4)

	if _, err := sqlDB.ExecContext(ctx, `
		create table kv { k = int primary_key, v = text not_null }
		insert kv [{ k = 1, v = "v1" }]
	`); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// Start uncommitted WriteTx.
	wtx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx write: %v", err)
	}
	if _, err := wtx.ExecContext(ctx, `insert kv [{ k = 2, v = "v2" }]`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx insert: %v", err)
	}

	// Concurrent ReadOnly Tx must NOT block and must see snapshot v1 only.
	rtx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = wtx.Rollback()
		t.Fatalf("BeginTx ReadOnly: %v", err)
	}
	var cnt int64
	if err := rtx.QueryRowContext(ctx, `from kv | aggregate { n = count }`).Scan(&cnt); err != nil {
		_ = rtx.Rollback()
		_ = wtx.Rollback()
		t.Fatalf("rtx query: %v", err)
	}
	if cnt != 1 {
		_ = rtx.Rollback()
		_ = wtx.Rollback()
		t.Fatalf("rtx count = %d, want 1 (snapshot isolation)", cnt)
	}
	// ReadOnly Tx rejects writes with db.ErrReadOnly.
	if _, err := rtx.ExecContext(ctx, `insert kv [{ k = 3, v = "v3" }]`); !errors.Is(err, db.ErrReadOnly) {
		_ = rtx.Rollback()
		_ = wtx.Rollback()
		t.Fatalf("rtx write err = %v, want db.ErrReadOnly", err)
	}
	if err := rtx.Commit(); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("rtx commit: %v", err)
	}

	// Rollback write tx leaves count at 1.
	if err := wtx.Rollback(); err != nil {
		t.Fatalf("wtx rollback: %v", err)
	}
	if err := sqlDB.QueryRowContext(ctx, `from kv | aggregate { n = count }`).Scan(&cnt); err != nil {
		t.Fatalf("post-rollback query: %v", err)
	}
	if cnt != 1 {
		t.Fatalf("post-rollback count = %d, want 1", cnt)
	}

	// Unsupported isolation level rejected.
	if _, err := sqlDB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadUncommitted}); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		t.Fatalf("LevelReadUncommitted err = %v, want db.ErrInvalidArgument", err)
	}
}

func TestDriver_AllTypesAndConnectorOwnershipAndRace(t *testing.T) {
	ctx := t.Context()
	eng, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Exec(ctx, `
		create enum Tier { low = 0, high = 1 }
		create type Pt = { x = float, y = float }
		create table types_tbl {
			id = int primary_key,
			b = bool,
			f = float,
			t = text,
			bl = blob,
			d = date,
			tm = time,
			ts = timestamp,
			u = uuid,
			e = Tier,
			j = json,
			pt = Pt,
			opt = text
		}
		insert types_tbl [{
			id = 1,
			b = true,
			f = 3.25,
			t = "hello",
			bl = x"deadbeef",
			d = "2026-05-01",
			tm = "12:30:00",
			ts = "2026-05-01T12:30:00Z",
			u = "01020304-0506-0708-090a-0b0c0d0e0f10",
			e = Tier.high,
			j = "{\"k\":1}",
			pt = { x = 1.5, y = 2.5 },
			opt = null
		}]
	`); err != nil {
		t.Fatalf("setup types_tbl: %v", err)
	}

	// Non-owning connector: closing sqlDB must NOT close eng.
	conn := ghaladriver.NewEngineConnector(eng, false)
	sqlDB := sql.OpenDB(conn)
	var (
		id  int64
		b   bool
		f   float64
		tS  string
		bl  []byte
		d   time.Time
		tm  any
		ts  time.Time
		u   []byte
		e   int64
		j   []byte
		pt  any
		opt sql.NullString
	)
	err = sqlDB.QueryRowContext(
		ctx,
		`from types_tbl | filter id == 1 | select { id, b, f, t, bl, d, tm, ts, u, e, j, pt, opt }`,
	).Scan(&id, &b, &f, &tS, &bl, &d, &tm, &ts, &u, &e, &j, &pt, &opt)
	if err != nil {
		_ = sqlDB.Close()
		t.Fatalf("Scan all types: %v", err)
	}
	if id != 1 || !b || f != 3.25 || tS != "hello" || !bytes.Equal(bl, []byte{0xde, 0xad, 0xbe, 0xef}) ||
		len(u) != 16 || e != 1 || opt.Valid || tm == nil || pt == nil || len(j) == 0 {
		_ = sqlDB.Close()
		t.Fatalf("unexpected all-types values: id=%d b=%v f=%v t=%q bl=%x u=%x e=%d j=%q pt=%v opt=%+v",
			id, b, f, tS, bl, u, e, j, pt, opt)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("sqlDB.Close: %v", err)
	}
	// Engine must still be open and queryable after non-owning sqlDB.Close().
	if _, err := eng.Exec(
		ctx,
		`insert types_tbl [{ id = 2, b = false, f = 0.0, t = "ok", bl = x"00", d = "2026-05-02", tm = "00:00:00", ts = "2026-05-02T00:00:00Z", u = "01020304-0506-0708-090a-0b0c0d0e0f10", e = Tier.low, j = "{}", pt = { x = 0.0, y = 0.0 } }]`,
	); err != nil {
		t.Fatalf("eng still open after non-owning sqlDB.Close: %v", err)
	}

	// Concurrent connection reuse under -race via Connector(dsn).
	c2, err := ghaladriver.Connector(":memory:")
	if err != nil {
		t.Fatalf("driver.Connector: %v", err)
	}
	db2 := sql.OpenDB(c2)
	defer func() { _ = db2.Close() }()
	db2.SetMaxOpenConns(4)
	if _, err := db2.ExecContext(ctx, `create table race_t { id = int primary_key, n = int }`); err != nil {
		t.Fatalf("create race_t: %v", err)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for k := range 10 {
				id := g*100 + k
				if _, err := db2.ExecContext(ctx, `insert race_t [{ id = $1, n = $2 }]`, id, k); err != nil {
					t.Errorf("concurrent insert: %v", err)
					return
				}
				var got int64
				if err := db2.QueryRowContext(ctx, `from race_t | filter id == $1 | select { n }`, id).
					Scan(&got); err != nil || got != int64(k) {
					t.Errorf("concurrent select (%d): (%d, %v)", id, got, err)
					return
				}
			}
		})
	}
	wg.Wait()

	// Direct Driver.Open test.
	rawConn, err := (&ghaladriver.Driver{}).Open(":memory:")
	if err != nil {
		t.Fatalf("Driver.Open: %v", err)
	}
	if err := rawConn.Close(); err != nil {
		t.Fatalf("rawConn.Close: %v", err)
	}
	_ = fmt.Sprint(d, ts)
}

func TestDriver_DirectDriverInterfacesAndEdgeCases(t *testing.T) {
	ctx := t.Context()
	drv := &ghaladriver.Driver{}

	// Driver.Open / OpenConnector error paths.
	if _, err := drv.Open(""); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("Driver.Open(\"\") err = %v, want ErrInvalidArgument", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.ghala")
	if _, err := drv.Open(missing + "?no_create=true"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("Driver.Open(no_create) err = %v, want ErrNotFound", err)
	}
	if _, err := drv.OpenConnector(""); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("OpenConnector(\"\") err = %v, want ErrInvalidArgument", err)
	}

	c, err := drv.OpenConnector(":memory:")
	if err != nil {
		t.Fatalf("OpenConnector: %v", err)
	}
	if c.Driver() == nil {
		t.Fatal("Connector.Driver() returned nil")
	}
	dc, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connector.Connect: %v", err)
	}

	// Pinger, Validator, SessionResetter, NamedValueChecker.
	pinger := dc.(driver.Pinger)
	if err := pinger.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := pinger.Ping(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ping(canceled) = %v, want context.Canceled", err)
	}
	validator := dc.(driver.Validator)
	if !validator.IsValid() {
		t.Fatal("expected IsValid() == true")
	}
	resetter := dc.(driver.SessionResetter)
	if err := resetter.ResetSession(ctx); err != nil {
		t.Fatalf("ResetSession: %v", err)
	}
	nvc := dc.(driver.NamedValueChecker)
	if err := nvc.CheckNamedValue(nil); err != nil {
		t.Fatalf("CheckNamedValue(nil): %v", err)
	}
	if err := nvc.CheckNamedValue(&driver.NamedValue{Ordinal: 1, Value: struct{}{}}); !errors.Is(
		err,
		db.ErrInvalidArgument,
	) {
		t.Fatalf("CheckNamedValue(struct) err = %v, want ErrInvalidArgument", err)
	}

	// Legacy Prepare, Exec([]driver.Value), Query([]driver.Value), NumInput, Rows metadata.
	prepCtx := dc.(driver.ConnPrepareContext)
	if _, err := prepCtx.PrepareContext(ctx, "   "); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("PrepareContext(empty) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := prepCtx.PrepareContext(canceled, "from t"); !errors.Is(err, context.Canceled) {
		t.Fatalf("PrepareContext(canceled) err = %v, want context.Canceled", err)
	}
	stDDL, err := dc.Prepare(`create table dt { id = int primary_key, name = text }`)
	if err != nil {
		t.Fatalf("Prepare DDL: %v", err)
	}
	if stDDL.NumInput() != -1 {
		t.Fatalf("NumInput = %d, want -1", stDDL.NumInput())
	}
	//nolint:staticcheck // intentionally exercising deprecated driver.Stmt.Exec fallback
	if _, err := stDDL.Exec(nil); err != nil {
		t.Fatalf("stDDL.Exec: %v", err)
	}
	_ = stDDL.Close()
	if _, err := stDDL.(driver.StmtExecContext).ExecContext(ctx, nil); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed stmt ExecContext err = %v, want ErrClosed", err)
	}
	if _, err := stDDL.(driver.StmtQueryContext).QueryContext(ctx, nil); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed stmt QueryContext err = %v, want ErrClosed", err)
	}

	stIns, err := dc.Prepare(`insert dt [{ id = $1, name = $2 }]`)
	if err != nil {
		t.Fatalf("Prepare insert: %v", err)
	}
	//nolint:staticcheck // intentionally exercising deprecated driver.Stmt.Exec fallback
	if _, err := stIns.Exec([]driver.Value{int64(1), "ada"}); err != nil {
		t.Fatalf("stIns.Exec: %v", err)
	}
	_ = stIns.Close()

	stQ, err := dc.Prepare(`from dt | filter id == $1 | select { id, name }`)
	if err != nil {
		t.Fatalf("Prepare query: %v", err)
	}
	//nolint:staticcheck // intentionally exercising deprecated driver.Stmt.Query fallback
	r, err := stQ.Query([]driver.Value{int64(1)})
	if err != nil {
		t.Fatalf("stQ.Query: %v", err)
	}
	if cols := r.Columns(); len(cols) != 2 || cols[0] != "id" {
		t.Fatalf("Columns = %v", cols)
	}
	typeName := r.(driver.RowsColumnTypeDatabaseTypeName)
	if typeName.ColumnTypeDatabaseTypeName(0) == "" || typeName.ColumnTypeDatabaseTypeName(99) != "" {
		t.Fatalf("unexpected ColumnTypeDatabaseTypeName")
	}
	nullable := r.(driver.RowsColumnTypeNullable)
	if _, ok := nullable.ColumnTypeNullable(0); !ok {
		t.Fatal("expected ColumnTypeNullable ok=true for col 0")
	}
	if _, ok := nullable.ColumnTypeNullable(99); ok {
		t.Fatal("expected ColumnTypeNullable ok=false for col 99")
	}
	dst := make([]driver.Value, 2)
	if err := r.Next(dst); err != nil {
		t.Fatalf("r.Next(0): %v", err)
	}
	if err := r.Next(dst); !errors.Is(err, io.EOF) {
		t.Fatalf("r.Next(EOF) = %v, want io.EOF", err)
	}
	_ = r.Close()
	_ = stQ.Close()

	// Legacy Begin(), active tx guard, double Commit/Rollback, Snapshot/Serializable.
	//nolint:staticcheck // intentionally exercising deprecated driver.Conn.Begin fallback
	tx1, err := dc.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := dc.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{}); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("nested BeginTx err = %v, want ErrTxState", err)
	}
	if err := tx1.Commit(); err != nil {
		t.Fatalf("tx1.Commit: %v", err)
	}
	if err := tx1.Commit(); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("double Commit err = %v, want ErrTxState", err)
	}
	if err := tx1.Rollback(); !errors.Is(err, db.ErrTxState) {
		t.Fatalf("Rollback after Commit err = %v, want ErrTxState", err)
	}

	txRO, err := dc.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{
		ReadOnly:  true,
		Isolation: driver.IsolationLevel(sql.LevelSnapshot),
	})
	if err != nil {
		t.Fatalf("BeginTx Snapshot ReadOnly: %v", err)
	}
	if err := txRO.Rollback(); err != nil {
		t.Fatalf("txRO.Rollback: %v", err)
	}
	if err := txRO.Rollback(); err != nil {
		t.Fatalf("txRO double Rollback: %v", err)
	}

	txSer, err := dc.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{
		Isolation: driver.IsolationLevel(sql.LevelSerializable),
	})
	if err != nil {
		t.Fatalf("BeginTx Serializable: %v", err)
	}
	if err := resetter.ResetSession(ctx); err != nil {
		t.Fatalf("ResetSession with active tx: %v", err)
	}
	_ = txSer

	// Closing conn + closing connector.
	if err := dc.Close(); err != nil {
		t.Fatalf("dc.Close: %v", err)
	}
	if err := dc.Close(); err != nil {
		t.Fatalf("dc double Close: %v", err)
	}
	if validator.IsValid() {
		t.Fatal("expected IsValid() == false after Close")
	}
	if err := resetter.ResetSession(ctx); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession after Close err = %v, want driver.ErrBadConn", err)
	}
	if _, err := dc.(driver.ExecerContext).ExecContext(ctx, "from dt", nil); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("ExecContext after Close err = %v, want ErrClosed", err)
	}
	if _, err := dc.(driver.QueryerContext).QueryContext(ctx, "from dt", nil); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("QueryContext after Close err = %v, want ErrClosed", err)
	}

	closer := c.(io.Closer)
	if err := closer.Close(); err != nil {
		t.Fatalf("Connector.Close: %v", err)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("Connector double Close: %v", err)
	}
	if _, err := c.Connect(ctx); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("Connect after Close err = %v, want ErrClosed", err)
	}
}

func TestDriver_EncryptedConnectRetryAfterCancel(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "enc_retry.ghala")
	keyHex := hex.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))

	// Pre-create encrypted database so a subsequent open must verify the key.
	seedDB, err := sql.Open("ghala", dbPath+"?encryption_key="+keyHex)
	if err != nil {
		t.Fatalf("seed open: %v", err)
	}
	if _, err := seedDB.ExecContext(ctx, `create table enc_t { id = int primary_key }`); err != nil {
		_ = seedDB.Close()
		t.Fatalf("seed DDL: %v", err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("seed close: %v", err)
	}

	// Call Connector.Connect directly with a canceled context so Connect fails inside db.Open,
	// then retry with a live context (must preserve the encryption key).
	c, err := ghaladriver.Connector(dbPath + "?encryption_key=" + keyHex)
	if err != nil {
		t.Fatalf("Connector: %v", err)
	}
	defer func() { _ = c.(io.Closer).Close() }()

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.Connect(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Connect(canceled) err = %v, want context.Canceled", err)
	}

	sqlDB := sql.OpenDB(c)
	defer func() { _ = sqlDB.Close() }()
	if err := sqlDB.PingContext(ctx); err != nil {
		t.Fatalf("retry PingContext after canceled Connect failed (key cleared prematurely?): %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `insert enc_t [{ id = 1 }]`); err != nil {
		t.Fatalf("insert after retry: %v", err)
	}
}

func TestParseDSNOptionParity(t *testing.T) {
	keyHex := hex.EncodeToString(bytes.Repeat([]byte{0x11}, 32))
	_, opts, err := ghaladriver.ParseDSN(
		"parity.ghala?read_only=true&no_create=false&durability=power-loss&busy_timeout=5s&cache_size=65536&work_mem=32768&max_wal_size=1048576&max_value_bytes=4096&auto_checkpoint=100&reserved_bytes=32&plan_cache_size=32&track_reader_stacks=true&slow_query_threshold=25ms&slow_query_capacity=64&encryption_key=" + keyHex,
	)
	if err != nil {
		t.Fatalf("ParseDSN read_only=true: %v", err)
	}
	if !opts.ReadOnly || opts.NoCreate || opts.Durability != pager.DurabilityPowerLoss ||
		opts.BusyTimeout != 5*time.Second || opts.CacheSizeBytes != 65536 || opts.WorkMemBytes != 32768 ||
		opts.MaxWALSizeBytes != 1048576 || opts.MaxValueBytes != 4096 ||
		opts.AutoCheckpointPages != 100 || opts.DisableAutoCheckpoint ||
		opts.ReservedBytes != 32 || opts.PlanCacheSize != 32 || !opts.TrackReaderStacks ||
		opts.SlowQueryThreshold != 25*time.Millisecond || opts.SlowQueryCapacity != 64 ||
		len(opts.EncryptionKey) != 32 {
		t.Fatalf("unexpected parsed opts: %+v", opts)
	}

	// Verify every db.Options field is either parsed from DSN or in the explicit Go-only allowlist.
	dsnCovered := map[string]bool{
		"ReadOnly":              true,
		"NoCreate":              true,
		"EncryptionKey":         true,
		"ReservedBytes":         true,
		"CacheSizeBytes":        true,
		"WorkMemBytes":          true,
		"UnlimitedWorkMem":      true, // work_mem=unlimited
		"MaxValueBytes":         true,
		"MaxWALSizeBytes":       true,
		"Durability":            true,
		"AutoCheckpointPages":   true,
		"DisableAutoCheckpoint": true, // auto_checkpoint=0
		"BusyTimeout":           true,
		"NoBusyTimeout":         true, // busy_timeout=0s
		"PlanCacheSize":         true,
		"TrackReaderStacks":     true,
		"SlowQueryThreshold":    true,
		"SlowQueryCapacity":     true,
	}
	goOnlyOptions := map[string]bool{
		"FS":         true,
		"EmbedFS":    true,
		"TraceHooks": true,
		"Logger":     true,
		"Now":        true,
	}
	optTyp := reflect.TypeFor[db.Options]()
	for f := range optTyp.Fields() {
		if !dsnCovered[f.Name] && !goOnlyOptions[f.Name] {
			t.Fatalf("db.Options.%s is neither parsed by ParseDSN nor listed in Go-only allowlist", f.Name)
		}
		if dsnCovered[f.Name] {
			val := reflect.ValueOf(opts).FieldByName(f.Name)
			switch f.Name {
			case "NoCreate", "UnlimitedWorkMem", "DisableAutoCheckpoint", "NoBusyTimeout":
				continue
			}
			if val.IsZero() {
				t.Fatalf("DSN parity test failed to populate db.Options.%s", f.Name)
			}
		}
	}

	for _, badDSN := range []string{
		":memory:?track_reader_stacks=maybe",
		":memory:?slow_query_threshold=notadur",
		":memory:?slow_query_threshold=-1ms",
		":memory:?slow_query_capacity=-1",
		":memory:?slow_query_capacity=999999",
		":memory:?slow_query_capacity=notint",
	} {
		if _, _, err := ghaladriver.ParseDSN(badDSN); !errors.Is(err, db.ErrInvalidArgument) {
			t.Fatalf("ParseDSN(%q) err = %v, want ErrInvalidArgument", badDSN, err)
		}
	}

	_, unlimOpts, err := ghaladriver.ParseDSN("parity.ghala?work_mem=unlimited")
	if err != nil || !unlimOpts.UnlimitedWorkMem || unlimOpts.WorkMemBytes != 0 {
		t.Fatalf("ParseDSN work_mem=unlimited = (%+v, %v), want UnlimitedWorkMem=true", unlimOpts, err)
	}
	_, unlimUpper, err := ghaladriver.ParseDSN("parity.ghala?work_mem=UNLIMITED")
	if err != nil || !unlimUpper.UnlimitedWorkMem || unlimUpper.WorkMemBytes != 0 {
		t.Fatalf("ParseDSN work_mem=UNLIMITED = (%+v, %v), want UnlimitedWorkMem=true", unlimUpper, err)
	}

	sqlDB, err := sql.Open("ghala", ":memory:?work_mem=unlimited")
	if err != nil {
		t.Fatalf("sql.Open work_mem=unlimited: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	if _, err := sqlDB.ExecContext(context.Background(), `
		create table t_unlim { id = int primary_key, v = text };
		insert t_unlim [{ id = 1, v = "a" }, { id = 2, v = "b" }];
	`); err != nil {
		t.Fatalf("Exec unlimited: %v", err)
	}
	var topID int64
	if err := sqlDB.QueryRowContext(
		context.Background(),
		`from t_unlim | sort { -id } | select { id } | take 1`,
	).Scan(&topID); err != nil || topID != 2 {
		t.Fatalf("Query unlimited sort = (%d, %v), want (2, nil)", topID, err)
	}
}
