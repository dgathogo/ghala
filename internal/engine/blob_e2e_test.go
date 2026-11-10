package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
)

// Contract: a blob column stores arbitrary binary bytes (not valid UTF-8) and
// survives a close/reopen — the row codec and WAL replay preserve the payload.
func TestBlobColumn_Durability(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "blob.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table files { id = int primary_key, data = blob }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	raw := []byte{0x00, 0xff, 0xfe, 0x80, 0x01}
	if _, err := db.Exec(ctx, `insert files [ { id: 1, data: $1 } ]`, raw); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()

	plan, err := db2.Query(ctx, `from files | filter id == 1 | select { data }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	got, ok := tup.Values[0].([]byte)
	if !ok || !bytes.Equal(got, raw) {
		t.Fatalf("blob = %v, want %x", tup.Values[0], raw)
	}
	if _, err := plan.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("second next err = %v, want io.EOF", err)
	}
}
