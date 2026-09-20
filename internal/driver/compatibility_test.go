package driver

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"
)

// Tests adapted from the Go SQL driver compatibility test suite (bradfitz/go-sql-test),
// mapped to ZenithDB's PRQL pipeline query engine and declarative bracket DDL/DML.

// TestCompatibility_Blobs tests binary blob parameter binding and scanning into
// both []byte and string destinations, mirroring bradfitz/go-sql-test testBlobs.
func TestCompatibility_Blobs(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "blobs.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table blob_test [ id: int64 primary_key, bar: blob ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	blob := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	_, err = db.Exec(`insert blob_test [ { id: $1, bar: $2 } ]`, int64(0), blob)
	if err != nil {
		t.Fatalf("insert blob failed: %v", err)
	}

	// 1. Scan into []byte destination
	var scannedBytes []byte
	err = db.QueryRow(`from blob_test | filter id == $1 | select { bar }`, int64(0)).Scan(&scannedBytes)
	if err != nil {
		t.Fatalf("[]byte scan failed: %v", err)
	}
	if !bytes.Equal(scannedBytes, blob) {
		t.Errorf("scanned []byte = %x, want %x", scannedBytes, blob)
	}

	// 2. Scan into string destination (database/sql convertAssign standard behavior)
	var scannedString string
	err = db.QueryRow(`from blob_test | filter id == $1 | select { bar }`, int64(0)).Scan(&scannedString)
	if err != nil {
		t.Fatalf("string scan failed: %v", err)
	}
	if scannedString != string(blob) {
		t.Errorf("scanned string = %q, want %q", scannedString, string(blob))
	}
}

// TestCompatibility_ManyQueryRow verifies rapid repeated QueryRow executions
// do not leak connections, locks, or epoch resources, mirroring bradfitz/go-sql-test testManyQueryRow.
func TestCompatibility_ManyQueryRow(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "many_query.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table users [ id: int64 primary_key, name: string ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	_, err = db.Exec(`insert users [ { id: $1, name: $2 } ]`, int64(1), "bob")
	if err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	iterations := 2000
	if testing.Short() {
		iterations = 100
	}

	for i := range iterations {
		var name string
		err := db.QueryRow(`from users | filter id == $1 | select { name }`, int64(1)).Scan(&name)
		if err != nil {
			t.Fatalf("query row on iteration %d failed: %v", i, err)
		}
		if name != "bob" {
			t.Fatalf("iteration %d: expected name 'bob', got %q", i, name)
		}
	}
}

// TestCompatibility_TxQuery tests query visibility within an uncommitted transaction
// and verifies rollback reversibility, mirroring bradfitz/go-sql-test testTxQuery.
func TestCompatibility_TxQuery(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "tx_query.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table items [ id: int64 primary_key, name: string ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("db.Begin failed: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(`insert items [ { id: $1, name: $2 } ]`, int64(1), "bob")
	if err != nil {
		t.Fatalf("tx.Exec insert failed: %v", err)
	}

	// Query within the active transaction
	rows, err := tx.Query(`from items | filter id == $1 | select { name }`, int64(1))
	if err != nil {
		t.Fatalf("tx.Query failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			t.Fatalf("rows iteration error: %v", err)
		}
		t.Fatal("expected at least one row in active tx query")
	}

	var name string
	if err := rows.Scan(&name); err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if name != "bob" {
		t.Errorf("got name %q, want 'bob'", name)
	}
	_ = rows.Close()

	// Rollback the transaction
	if err := tx.Rollback(); err != nil {
		t.Fatalf("tx.Rollback failed: %v", err)
	}

	// Verify outside the transaction that the row is not present
	var count int64
	err = db.QueryRow(`from items | select { id }`).Scan(&count)
	if err == nil {
		t.Fatalf("expected no rows after rollback, but found row with id %d", count)
	}
}

// TestCompatibility_ConcurrentPreparedStmt stresses prepared statements under concurrent
// execution across multiple goroutines, mirroring bradfitz/go-sql-test testPreparedStmt.
func TestCompatibility_ConcurrentPreparedStmt(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "stmt_concurrent.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table counter [ count: int64 ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	sel, err := db.Prepare(`from counter | select { count } | sort { -count }`)
	if err != nil {
		t.Fatalf("prepare select failed: %v", err)
	}
	defer func() { _ = sel.Close() }()

	ins, err := db.Prepare(`insert counter [ { count: $1 } ]`)
	if err != nil {
		t.Fatalf("prepare insert failed: %v", err)
	}
	defer func() { _ = ins.Close() }()

	for n := int64(1); n <= 3; n++ {
		if _, err := ins.Exec(n); err != nil {
			t.Fatalf("initial insert(%d) failed: %v", n, err)
		}
	}

	const nWorkers = 8
	const nPerWorker = 15

	var wg sync.WaitGroup
	errCh := make(chan error, nWorkers*nPerWorker*2)

	for w := range nWorkers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(workerID * 1000)))

			for range nPerWorker {
				var count int64
				if err := sel.QueryRow().Scan(&count); err != nil && err != sql.ErrNoRows {
					errCh <- fmt.Errorf("worker %d query error: %w", workerID, err)
					return
				}

				val := rng.Int63n(100)
				if _, err := ins.Exec(val); err != nil {
					errCh <- fmt.Errorf("worker %d insert error: %w", workerID, err)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent prepared statement failure: %v", err)
	}
}

// TestCompatibility_NullTypesAndValuer verifies database/sql driver.Valuer
// conversion and sql.Null* scanning behavior.
func TestCompatibility_NullTypesAndValuer(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "nulls.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table null_test [ id: int64 primary_key, title: string, count: int64, flag: bool ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// 1. Insert non-null record
	_, err = db.Exec(
		`insert null_test [ { id: $1, title: $2, count: $3, flag: $4 } ]`,
		int64(1),
		sql.NullString{String: "valid title", Valid: true},
		sql.NullInt64{Int64: 42, Valid: true},
		sql.NullBool{Bool: true, Valid: true},
	)
	if err != nil {
		t.Fatalf("insert valid nullables failed: %v", err)
	}

	// 2. Insert null record using driver.Valuer (Valid: false)
	_, err = db.Exec(
		`insert null_test [ { id: $1, title: $2, count: $3, flag: $4 } ]`,
		int64(2),
		sql.NullString{Valid: false},
		sql.NullInt64{Valid: false},
		sql.NullBool{Valid: false},
	)
	if err != nil {
		t.Fatalf("insert null nullables failed: %v", err)
	}

	// Verify row 1 scanning into sql.Null* types
	var (
		sTitle sql.NullString
		sCount sql.NullInt64
		sFlag  sql.NullBool
	)
	err = db.QueryRow(`from null_test | filter id == 1 | select { title, count, flag }`).Scan(&sTitle, &sCount, &sFlag)
	if err != nil {
		t.Fatalf("scan non-null row failed: %v", err)
	}
	if !sTitle.Valid || sTitle.String != "valid title" {
		t.Errorf("expected valid title, got: %+v", sTitle)
	}
	if !sCount.Valid || sCount.Int64 != 42 {
		t.Errorf("expected valid count 42, got: %+v", sCount)
	}
	if !sFlag.Valid || !sFlag.Bool {
		t.Errorf("expected valid bool true, got: %+v", sFlag)
	}

	// Verify row 2 scanning into sql.Null* types
	var (
		nullTitle sql.NullString
		nullCount sql.NullInt64
		nullFlag  sql.NullBool
	)
	err = db.QueryRow(
		`from null_test | filter id == 2 | select { title, count, flag }`,
	).Scan(&nullTitle, &nullCount, &nullFlag)
	if err != nil {
		t.Fatalf("scan null row failed: %v", err)
	}
	if nullTitle.Valid {
		t.Errorf("expected invalid nullTitle, got: %+v", nullTitle)
	}
	if nullCount.Valid {
		t.Errorf("expected invalid nullCount, got: %+v", nullCount)
	}
	if nullFlag.Valid {
		t.Errorf("expected invalid nullFlag, got: %+v", nullFlag)
	}

	// Verify scanning NULL into a non-nullable primitive returns a database/sql scan error
	var nonNullableTitle string
	err = db.QueryRow(`from null_test | filter id == 2 | select { title }`).Scan(&nonNullableTitle)
	if err == nil {
		t.Fatal("expected error scanning NULL into non-nullable string, got nil")
	}
}

// TestCompatibility_ContextCancellation verifies that canceled contexts are honored
// by ExecContext, QueryContext, and row iterations.
func TestCompatibility_ContextCancellation(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "context.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table logs [ id: int64 primary_key, message: string ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// 1. ExecContext with pre-canceled context
	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = db.ExecContext(ctxCanceled, `insert logs [ { id: 1, message: "canceled" } ]`)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for ExecContext, got: %v", err)
	}

	// 2. QueryContext with pre-canceled context
	r, err := db.QueryContext(ctxCanceled, `from logs | select { id }`)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for QueryContext, got: %v", err)
	}
	if r != nil {
		_ = r.Close()
		_ = r.Err()
	}

	// 3. PingContext with pre-canceled context
	err = db.PingContext(ctxCanceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for PingContext, got: %v", err)
	}

	// 4. BeginTx with pre-canceled context
	tx, err := db.BeginTx(ctxCanceled, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for BeginTx, got: %v", err)
	}
	if tx != nil {
		_ = tx.Rollback()
	}
}

// TestCompatibility_EmptyResultSetAndErrNoRows verifies standard database/sql behavior
// for queries returning 0 rows.
func TestCompatibility_EmptyResultSetAndErrNoRows(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "empty.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table items [ id: int64 primary_key, val: string ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// 1. QueryRow returning 0 rows must return sql.ErrNoRows on Scan
	var val string
	err = db.QueryRow(`from items | filter id == 999 | select { val }`).Scan(&val)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows on empty QueryRow, got: %v", err)
	}

	// 2. Query returning 0 rows must return rows.Next() == false and rows.Err() == nil
	rows, err := db.Query(`from items | filter id == 999 | select { val }`)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if rows.Next() {
		t.Fatal("expected rows.Next() to return false for empty table")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("expected nil rows.Err(), got: %v", err)
	}
}

// TestCompatibility_EarlyRowsClose verifies that closing rows early without reading to EOF
// safely recycles the underlying connection and plan resources.
func TestCompatibility_EarlyRowsClose(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "early_close.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table numbers [ n: int64 ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	for i := range 20 {
		_, err = db.Exec(`insert numbers [ { n: $1 } ]`, int64(i))
		if err != nil {
			t.Fatalf("insert failed: %v", err)
		}
	}

	// Read only 2 rows then close immediately
	rows, err := db.Query(`from numbers | select { n }`)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}

	count := 0
	for rows.Next() {
		count++
		if count == 2 {
			break
		}
	}
	_ = rows.Err()
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close failed: %v", err)
	}

	// Immediately execute another query to ensure the connection and database operate normally
	var n int64
	err = db.QueryRow(`from numbers | filter n == 15 | select { n }`).Scan(&n)
	if err != nil {
		t.Fatalf("subsequent query failed: %v", err)
	}
	if n != 15 {
		t.Fatalf("expected n=15, got %d", n)
	}
}

// TestCompatibility_SingleConnectionPool verifies that when database/sql pool is constrained
// to a single open connection (SetMaxOpenConns(1)), serialized operations, transactions,
// and prepared statements transition cleanly without connection leaks or state leakage.
func TestCompatibility_SingleConnectionPool(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "single_conn.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	db.SetMaxOpenConns(1)

	_, err = db.Exec(`create table ledger [ id: int64 primary_key, amount: int64 ]`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	// 1. Transaction commit on single connection
	tx1, err := db.Begin()
	if err != nil {
		t.Fatalf("tx1 begin failed: %v", err)
	}
	_, err = tx1.Exec(`insert ledger [ { id: 1, amount: 100 } ]`)
	if err != nil {
		t.Fatalf("tx1 insert failed: %v", err)
	}
	if err := tx1.Commit(); err != nil {
		t.Fatalf("tx1 commit failed: %v", err)
	}

	// 2. Transaction rollback on single connection
	tx2, err := db.Begin()
	if err != nil {
		t.Fatalf("tx2 begin failed: %v", err)
	}
	_, err = tx2.Exec(`insert ledger [ { id: 2, amount: 200 } ]`)
	if err != nil {
		t.Fatalf("tx2 insert failed: %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("tx2 rollback failed: %v", err)
	}

	// 3. Prepared statement reuse on single connection
	stmt, err := db.Prepare(`from ledger | filter id == $1 | select { amount }`)
	if err != nil {
		t.Fatalf("prepare failed: %v", err)
	}
	defer func() { _ = stmt.Close() }()

	var amount int64
	err = stmt.QueryRow(1).Scan(&amount)
	if err != nil {
		t.Fatalf("stmt.QueryRow(1) failed: %v", err)
	}
	if amount != 100 {
		t.Fatalf("expected amount 100, got %d", amount)
	}

	// Id 2 was rolled back, should return ErrNoRows
	err = stmt.QueryRow(2).Scan(&amount)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected ErrNoRows for rolled-back id 2, got: %v", err)
	}
}
