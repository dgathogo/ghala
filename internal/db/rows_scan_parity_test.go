package db_test

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/vfs"
)

func TestRowsScan_RichTypesParity(t *testing.T) {
	ctx := t.Context()
	eng := openTestEngine(t, db.Options{FS: vfs.NewMemFS()})

	if _, err := eng.Exec(ctx, `
		create enum Role { admin = 1, member = 2 }
		create table rich {
			id = int primary_key,
			j = json,
			u = uuid,
			r = Role,
			tm = time
		}
		insert rich [{
			id = 1,
			j = "{\"a\":1}",
			u = "01020304-0506-0708-090a-0b0c0d0e0f10",
			r = Role.member,
			tm = @12:34:56.5
		}]
	`); err != nil {
		t.Fatalf("setup: %v", err)
	}

	rows, err := eng.Query(ctx, `from rich | select { j, u, r, tm }`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatalf("expected row, err=%v", rows.Err())
	}

	var (
		jBytes []byte
		uBytes []byte
		rAny   any
		dur    time.Duration
	)
	if err := rows.Scan(&jBytes, &uBytes, &rAny, &dur); err != nil {
		t.Fatalf("Scan(bytes, bytes, any, dur): %v", err)
	}
	if string(jBytes) != `{"a": 1}` && string(jBytes) != `{"a":1}` {
		t.Fatalf("jBytes = %q, want decoded JSON", string(jBytes))
	}
	if hex.EncodeToString(uBytes) != "0102030405060708090a0b0c0d0e0f10" {
		t.Fatalf("uBytes = %x", uBytes)
	}
	if gotR, ok := rAny.(int64); !ok || gotR != 2 {
		t.Fatalf("rAny = %T(%v), want int64(2)", rAny, rAny)
	}
	wantDur := 12*time.Hour + 34*time.Minute + 56*time.Second + 500*time.Millisecond
	if dur != wantDur {
		t.Fatalf("dur = %s, want %s", dur, wantDur)
	}

	// Verify string & *[16]byte & *any destinations match ghala.Rows.Scan.
	rows2, err := eng.Query(ctx, `from rich | select { j, j, u, u, u }`)
	if err != nil {
		t.Fatalf("Query 2: %v", err)
	}
	defer func() { _ = rows2.Close() }()
	if !rows2.Next() {
		t.Fatalf("expected row 2")
	}
	var (
		jStr  string
		jAny  any
		uArr  [16]byte
		uStr  string
		uAny2 any
	)
	if err := rows2.Scan(&jStr, &jAny, &uArr, &uStr, &uAny2); err != nil {
		t.Fatalf("Scan(str, any, [16]byte, str, any): %v", err)
	}
	if jStr != `{"a": 1}` && jStr != `{"a":1}` {
		t.Fatalf("jStr = %q, want decoded JSON", jStr)
	}
	jbAny, ok := jAny.([]byte)
	if !ok || string(jbAny) != jStr {
		t.Fatalf("jAny = %T(%q), want []byte(%q)", jAny, jbAny, jStr)
	}
	if uStr != "01020304-0506-0708-090a-0b0c0d0e0f10" {
		t.Fatalf("uStr = %q", uStr)
	}
	if hex.EncodeToString(uArr[:]) != "0102030405060708090a0b0c0d0e0f10" {
		t.Fatalf("uArr = %x", uArr)
	}
	if ub, ok := uAny2.([]byte); !ok || hex.EncodeToString(ub) != "0102030405060708090a0b0c0d0e0f10" {
		t.Fatalf("uAny2 = %T(%v), want 16-byte []byte", uAny2, uAny2)
	}
}

func TestExecutionAndTraceFixes(t *testing.T) {
	ctx := t.Context()
	var startEvents []db.QueryStartInfo
	eng := openTestEngine(t, db.Options{
		FS:                 vfs.NewMemFS(),
		SlowQueryThreshold: 0,
		SlowQueryCapacity:  32,
		TraceHooks: &db.TraceHooks{
			OnQueryStart: func(c context.Context, info db.QueryStartInfo) context.Context {
				startEvents = append(startEvents, info)
				return c
			},
		},
	})
	if _, err := eng.Exec(ctx, `create table items { id = int primary_key, qty = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	// 1. DML semantic error on Prepare/Exec returns *db.SemanticError (NormalizeQueryError).
	var semErr *db.SemanticError
	if _, err := eng.Exec(
		ctx, `insert items [{ id = 1, missing = 2 }]`,
	); !errors.As(err, &semErr) || semErr.Source == "" {
		t.Fatalf("eng.Exec semantic err = %T (%v), want *db.SemanticError with Source", err, err)
	}
	if _, err := eng.Prepare(
		ctx, `insert items [{ id = 1, missing = 2 }]`,
	); !errors.As(err, &semErr) || semErr.Source == "" {
		t.Fatalf("eng.Prepare semantic err = %T (%v), want *db.SemanticError with Source", err, err)
	}

	// 2. WriteTx.Query and PreparedStmt.QueryWriteTx record StmtKind="query";
	// ReadTx.Exec and PreparedStmt.ExecReadTx report ReadOnly=true.
	psSel, err := eng.Prepare(ctx, `from items | select { id }`)
	if err != nil {
		t.Fatalf("Prepare sel: %v", err)
	}
	defer func() { _ = psSel.Close() }()

	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	wr1, err := wtx.Query(ctx, `from items | select { id }`)
	if err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx.Query: %v", err)
	}
	_ = wr1.Close()
	wr2, err := psSel.QueryWriteTx(ctx, wtx)
	if err != nil {
		_ = wtx.Rollback()
		t.Fatalf("psSel.QueryWriteTx: %v", err)
	}
	_ = wr2.Close()
	_ = wtx.Rollback()

	queryCount := 0
	for _, sq := range eng.SlowQueries() {
		if strings.Contains(sq.Query, "from items | select { id }") && sq.StmtKind == "query" {
			queryCount++
		}
	}
	if queryCount != 2 {
		t.Fatalf("expected 2 StmtKind=\"query\" slow entries from wtx.Query + QueryWriteTx, got %d: %+v",
			queryCount, eng.SlowQueries())
	}

	startEvents = nil
	rtx, err := eng.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if _, err := rtx.Exec(ctx, `from items | select { id }`); err != nil {
		_ = rtx.Close()
		t.Fatalf("rtx.Exec: %v", err)
	}
	if _, err := psSel.ExecReadTx(ctx, rtx); err != nil {
		_ = rtx.Close()
		t.Fatalf("psSel.ExecReadTx: %v", err)
	}
	_ = rtx.Close()

	if len(startEvents) < 2 {
		t.Fatalf("expected >= 2 QueryStart events, got %d", len(startEvents))
	}
	for i, ev := range startEvents {
		if !ev.ReadOnly {
			t.Fatalf("ReadTx exec event[%d] ReadOnly = false, want true (%+v)", i, ev)
		}
	}

	// 3. Multi-statement Query ending with AdminStmt must close/clear earlier lastRows.
	qRows, err := eng.Query(ctx, `insert items [{ id = 1, qty = 10 }]; from items | select { id }; checkpoint`)
	if err != nil {
		t.Fatalf("multi-stmt query with trailing admin: %v", err)
	}
	if qRows.Next() {
		_ = qRows.Close()
		t.Fatal("expected trailing AdminStmt to clear prior lastRows")
	}
	if err := qRows.Close(); err != nil {
		t.Fatalf("qRows.Close: %v", err)
	}
}
