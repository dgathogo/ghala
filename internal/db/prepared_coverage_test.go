package db_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/db"
)

func TestPreparedStmt_TxInvalidationFallbackAndErrors(t *testing.T) {
	ctx := t.Context()
	eng := openTestEngine(t, db.Options{})
	if _, err := eng.Exec(ctx, `
		create table items { id = int primary_key, name = text not_null, val = int not_null };
		insert items [{ id = 1, name = "a", val = 10 }];
	`); err != nil {
		t.Fatal(err)
	}

	// 1. Autocommit PreparedStmt.Exec + Query + invalidation after DDL epoch change.
	insPS, err := eng.Prepare(ctx, `insert items [{ id = $1, name = $2, val = $3 }]`)
	if err != nil {
		t.Fatalf("Prepare insert: %v", err)
	}
	defer func() { _ = insPS.Close() }()
	res, err := insPS.Exec(ctx, int64(2), "b", int64(20))
	if err != nil || res.RowsAffected != 1 {
		t.Fatalf("insPS.Exec = (%+v, %v), want RowsAffected=1", res, err)
	}

	selPS, err := eng.Prepare(ctx, `from items | filter id == $1 | select { id, name, val }`)
	if err != nil {
		t.Fatalf("Prepare select: %v", err)
	}
	defer func() { _ = selPS.Close() }()

	// Trigger schema epoch bump via DDL, then verify selPS executes cleanly on the new catalog.
	if _, err := eng.Exec(ctx, `create index idx_items_val on items { val }`); err != nil {
		t.Fatal(err)
	}
	rows, err := selPS.Query(ctx, int64(2))
	if err != nil {
		t.Fatalf("selPS.Query after DDL: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var id, val int64
	var name string
	if !rows.Next() {
		t.Fatalf("expected row id=2, err=%v", rows.Err())
	}
	if err := rows.Scan(&id, &name, &val); err != nil {
		t.Fatal(err)
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("expected single row id=2, extra/err=%v", rows.Err())
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if id != 2 || name != "b" || val != 20 {
		t.Fatalf("row = (%d, %q, %d), want (2, b, 20)", id, name, val)
	}

	// 2. ExecReadTx & QueryReadTx (including mutation rejection and cross-engine guard).
	rtx, err := eng.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Close() }()
	if rRes, err := selPS.ExecReadTx(ctx, rtx, int64(1)); err != nil || rRes.RowsAffected != 0 {
		t.Fatalf("selPS.ExecReadTx = (%+v, %v), want RowsAffected=0", rRes, err)
	}
	if _, err := insPS.ExecReadTx(ctx, rtx, int64(3), "c", int64(30)); !errors.Is(err, db.ErrReadOnly) {
		t.Fatalf("insPS.ExecReadTx err = %v, want ErrReadOnly", err)
	}
	rRows, err := selPS.QueryReadTx(ctx, rtx, int64(1))
	if err != nil {
		t.Fatalf("selPS.QueryReadTx: %v", err)
	}
	defer func() { _ = rRows.Close() }()
	if !rRows.Next() {
		t.Fatalf("expected ReadTx row id=1, err=%v", rRows.Err())
	}
	if err := rRows.Scan(&id, &name, &val); err != nil {
		t.Fatal(err)
	}
	if rRows.Next() || rRows.Err() != nil {
		t.Fatalf("expected single ReadTx row, err=%v", rRows.Err())
	}
	if err := rRows.Close(); err != nil {
		t.Fatalf("rRows.Close: %v", err)
	}
	if id != 1 || name != "a" || val != 10 {
		t.Fatalf("ReadTx row = (%d, %q, %d), want (1, a, 10)", id, name, val)
	}
	if err := rtx.Close(); err != nil {
		t.Fatal(err)
	}

	// Cross-engine tx mismatch rejected cleanly.
	otherEng := openTestEngine(t, db.Options{})
	otherRTx, err := otherEng.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherRTx.Close() }()
	if _, err := selPS.ExecReadTx(ctx, otherRTx, int64(1)); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("cross-engine ExecReadTx err = %v, want ErrInvalidArgument", err)
	}
	if err := otherRTx.Close(); err != nil {
		t.Fatalf("otherRTx.Close: %v", err)
	}

	// 3. ExecWriteTx & QueryWriteTx (with | returning) + rollback verification.
	retPS, err := eng.Prepare(ctx, `insert items [{ id = $1, name = $2, val = $3 }] | returning { id, name }`)
	if err != nil {
		t.Fatalf("Prepare returning: %v", err)
	}
	defer func() { _ = retPS.Close() }()

	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()
	wRes, err := insPS.ExecWriteTx(ctx, wtx, int64(3), "c", int64(30))
	if err != nil || wRes.RowsAffected != 1 {
		t.Fatalf("insPS.ExecWriteTx = (%+v, %v)", wRes, err)
	}
	wRows, err := retPS.QueryWriteTx(ctx, wtx, int64(4), "d", int64(40))
	if err != nil {
		t.Fatalf("retPS.QueryWriteTx: %v", err)
	}
	defer func() { _ = wRows.Close() }()
	var retID int64
	var retName string
	if !wRows.Next() {
		t.Fatalf("expected returning row, err=%v", wRows.Err())
	}
	if err := wRows.Scan(&retID, &retName); err != nil {
		t.Fatal(err)
	}
	if wRows.Next() || wRows.Err() != nil {
		t.Fatalf("expected single returning row, err=%v", wRows.Err())
	}
	if err := wRows.Close(); err != nil {
		t.Fatal(err)
	}
	if retID != 4 || retName != "d" {
		t.Fatalf("returning row = (%d, %q), want (4, d)", retID, retName)
	}
	otherWTx, err := otherEng.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherWTx.Rollback() }()
	if _, err := insPS.ExecWriteTx(ctx, otherWTx, int64(9), "x", int64(90)); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("cross-engine ExecWriteTx err = %v, want ErrInvalidArgument", err)
	}
	if err := otherWTx.Rollback(); err != nil {
		t.Fatalf("otherWTx.Rollback: %v", err)
	}
	if err := wtx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for _, rolledID := range []int64{3, 4} {
		chkRows, err := selPS.Query(ctx, rolledID)
		if err != nil {
			t.Fatalf("post-rollback query id=%d: %v", rolledID, err)
		}
		hasRow := chkRows.Next()
		chkErr := chkRows.Err()
		if cerr := chkRows.Close(); cerr != nil {
			t.Fatalf("post-rollback close id=%d: %v", rolledID, cerr)
		}
		if hasRow || chkErr != nil {
			t.Fatalf("expected rolled-back id=%d to be absent, hasRow=%v err=%v", rolledID, hasRow, chkErr)
		}
	}

	// 4. Forward-referenced table uses rawFallback until created, then succeeds.
	fwdPS, err := eng.Prepare(ctx, `from later_tbl | select { id }`)
	if err != nil {
		t.Fatalf("Prepare forward-ref: %v", err)
	}
	defer func() { _ = fwdPS.Close() }()
	if badRows, err := fwdPS.Query(ctx); !errors.Is(err, db.ErrNotFound) {
		if badRows != nil {
			_ = badRows.Close()
		}
		t.Fatalf("fwdPS.Query before table create err = %v, want ErrNotFound", err)
	}
	if _, err := eng.Exec(
		ctx,
		`create table later_tbl { id = int primary_key }; insert later_tbl [{ id = 7 }];`,
	); err != nil {
		t.Fatal(err)
	}
	fwdRows, err := fwdPS.Query(ctx)
	if err != nil {
		t.Fatalf("fwdPS.Query after table create: %v", err)
	}
	defer func() { _ = fwdRows.Close() }()
	if !fwdRows.Next() {
		t.Fatalf("expected row from later_tbl, err=%v", fwdRows.Err())
	}
	var fwdID int64
	if err := fwdRows.Scan(&fwdID); err != nil || fwdID != 7 {
		t.Fatalf("later_tbl row = (%d, %v), want 7", fwdID, err)
	}
	if fwdRows.Next() || fwdRows.Err() != nil {
		t.Fatalf("expected single row from later_tbl, err=%v", fwdRows.Err())
	}
	if err := fwdRows.Close(); err != nil {
		t.Fatal(err)
	}

	// 5. EXPLAIN & multi-statement prepared statements fall back cleanly and return observable results.
	expPS, err := eng.Prepare(ctx, `explain from items | select { id }`)
	if err != nil {
		t.Fatalf("Prepare explain: %v", err)
	}
	defer func() { _ = expPS.Close() }()
	expRows, err := expPS.Query(ctx)
	if err != nil {
		t.Fatalf("expPS.Query: %v", err)
	}
	defer func() { _ = expRows.Close() }()
	var expText strings.Builder
	for expRows.Next() {
		var line string
		if err := expRows.Scan(&line); err != nil {
			t.Fatalf("expRows.Scan: %v", err)
		}
		expText.WriteString(line)
		expText.WriteByte('\n')
	}
	if err := expRows.Err(); err != nil {
		t.Fatalf("expRows.Err: %v", err)
	}
	if err := expRows.Close(); err != nil {
		t.Fatalf("expRows.Close: %v", err)
	}
	if !strings.Contains(expText.String(), "items") {
		t.Fatalf("explain output missing table name 'items': %q", expText.String())
	}

	multiPS, err := eng.Prepare(
		ctx,
		`insert items [{ id = 50, name = "m1", val = 1 }]; insert items [{ id = 51, name = "m2", val = 2 }]`,
	)
	if err != nil {
		t.Fatalf("Prepare multi: %v", err)
	}
	defer func() { _ = multiPS.Close() }()
	if mRes, err := multiPS.Exec(ctx); err != nil || mRes.RowsAffected != 2 {
		t.Fatalf("multiPS.Exec = (%+v, %v), want RowsAffected=2", mRes, err)
	}

	// 6. Canceled context, closed statement, and empty query checks.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := selPS.Query(cctx, int64(1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled selPS.Query err = %v, want context.Canceled", err)
	}
	if err := selPS.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := selPS.Exec(ctx, int64(1)); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed selPS.Exec err = %v, want ErrClosed", err)
	}
	if _, err := eng.Prepare(ctx, "   "); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("empty Prepare err = %v, want ErrInvalidArgument", err)
	}

	// 7. Closed engine rejects Prepare and still-open prepared statements.
	otherPS, err := otherEng.Prepare(ctx, `from missing_tbl | take 1`)
	if err != nil {
		t.Fatalf("otherEng.Prepare: %v", err)
	}
	defer func() { _ = otherPS.Close() }()
	if err := otherEng.Close(); err != nil {
		t.Fatalf("otherEng.Close: %v", err)
	}
	if _, err := otherEng.Prepare(ctx, `from items | take 1`); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed engine Prepare err = %v, want ErrClosed", err)
	}
	if _, err := otherPS.Exec(ctx); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("still-open PS on closed engine err = %v, want ErrClosed", err)
	}
}
