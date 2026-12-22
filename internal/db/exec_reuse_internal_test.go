package db

import (
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func TestParseArgsIntoAndWriteTxMemReuse(t *testing.T) {
	var buf [8]record.Value

	// Zero, <=8, >8 positional, and named args.
	if pa, err := parseArgsInto(nil, &buf); err != nil || pa.positional != nil || pa.isNamed {
		t.Fatalf("nil args: pa=%+v err=%v", pa, err)
	}
	small := []any{int64(1), "two", true}
	pa, err := parseArgsInto(small, &buf)
	if err != nil {
		t.Fatalf("small positional: %v", err)
	}
	if len(pa.positional) != 3 || &pa.positional[0] != &buf[0] {
		t.Fatalf("expected stack buf reuse for small positional args")
	}
	large := make([]any, 10)
	for i := range large {
		large[i] = int64(i)
	}
	pa, err = parseArgsInto(large, &buf)
	if err != nil || len(pa.positional) != 10 || pa.positional[9].Int64() != 9 {
		t.Fatalf("large positional: pa=%+v err=%v", pa, err)
	}
	pa, err = parseArgsInto([]any{NamedParam{Name: "x", Value: int64(7)}}, &buf)
	if err != nil || !pa.isNamed || pa.named["x"].Int64() != 7 {
		t.Fatalf("named arg: pa=%+v err=%v", pa, err)
	}

	// WriteTx reuses MemoryAccount and StmtContext across statements and resets cleanly on error.
	ctx := t.Context()
	eng, err := Open(ctx, "reuse.db", Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Exec(ctx, `create table items { id = int primary_key, name = text not_null }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	ps, err := eng.Prepare(ctx, `insert items [{ id = $1, name = $2 }]`)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = ps.Close() }()

	if err := eng.Update(ctx, func(wtx *WriteTx) error {
		if _, err := ps.ExecWriteTx(ctx, wtx, int64(1), "first"); err != nil {
			return err
		}
		firstMem := wtx.mem
		if firstMem == nil || firstMem.Used() != 0 || wtx.stmtCtx.Params != nil {
			t.Fatalf("after stmt 1: mem=%v used=%d params=%v", firstMem, firstMem.Used(), wtx.stmtCtx.Params)
		}
		// Duplicate PK must error while keeping the reused MemoryAccount balanced.
		if _, err := ps.ExecWriteTx(ctx, wtx, int64(1), "dup"); !errors.Is(err, ErrUniqueViolation) {
			t.Fatalf("dup insert err = %v, want ErrUniqueViolation", err)
		}
		if wtx.mem != firstMem || wtx.mem.Used() != 0 || wtx.stmtCtx.Params != nil {
			t.Fatalf("after failed stmt: sameMem=%v used=%d params=%v",
				wtx.mem == firstMem, wtx.mem.Used(), wtx.stmtCtx.Params)
		}
		if _, err := ps.ExecWriteTx(ctx, wtx, int64(2), "second"); err != nil {
			return err
		}
		if wtx.mem != firstMem || wtx.mem.Used() != 0 || wtx.stmtCtx.Params != nil {
			t.Fatalf("after stmt 3: sameMem=%v used=%d params=%v",
				wtx.mem == firstMem, wtx.mem.Used(), wtx.stmtCtx.Params)
		}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// Verify tight WorkMemBytes is still enforced across reused WriteTx statements.
	tight, err := Open(ctx, "tight.db", Options{FS: vfs.NewMemFS(), WorkMemBytes: 256})
	if err != nil {
		t.Fatalf("Open tight: %v", err)
	}
	defer func() { _ = tight.Close() }()
	if _, err := tight.Exec(ctx, `create table blobs { id = int primary_key, body = text not_null }`); err != nil {
		t.Fatalf("create blobs: %v", err)
	}
	big := strings.Repeat("x", 4096)
	if err := tight.Update(ctx, func(wtx *WriteTx) error {
		if _, err := wtx.Exec(ctx, `insert blobs [{ id = 1, body = $1 }]`, big); err != nil {
			return err
		}
		if _, err := wtx.Exec(
			ctx,
			`insert blobs [{ id = 1, body = "s" }] on conflict id do update { body = blobs.body }`,
		); !errors.Is(err, ErrMemoryLimitExceeded) {
			t.Fatalf("tight upsert err = %v, want ErrMemoryLimitExceeded", err)
		}
		if wtx.mem != nil && wtx.mem.Used() != 0 {
			t.Fatalf("tight mem leaked %d bytes", wtx.mem.Used())
		}
		return nil
	}); err != nil {
		t.Fatalf("tight Update: %v", err)
	}

	// Returning DML *Rows must use an independent MemoryAccount so holding open rows
	// does not charge wtx.mem for subsequent statements in the same WriteTx.
	psRet, err := eng.Prepare(ctx, `insert items [{ id = $1, name = $2 }] | returning { id, name }`)
	if err != nil {
		t.Fatalf("Prepare returning: %v", err)
	}
	defer func() { _ = psRet.Close() }()
	if err := eng.Update(ctx, func(wtx *WriteTx) error {
		r, err := psRet.QueryWriteTx(ctx, wtx, int64(10), "ret")
		if err != nil {
			return err
		}
		defer func() { _ = r.Close() }()
		if wtx.mem != nil && wtx.mem.Used() != 0 {
			t.Fatalf("open returning Rows charged wtx.mem: used=%d", wtx.mem.Used())
		}
		if _, err := ps.ExecWriteTx(ctx, wtx, int64(11), "after-ret"); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("returning independence Update: %v", err)
	}
}
