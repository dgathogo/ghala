package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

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

func TestCoalesceFunction_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "coalesce.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert users [ { id: 1, name: "Alice" }, { id: 2 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	plan, err := db.Query(ctx,
		`from users | derive { n = coalesce name "anon" } | select { id, n }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()

	got := map[int64]string{}
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		got[tup.Values[0].(int64)] = tup.Values[1].(string)
	}
	if got[1] != "Alice" {
		t.Errorf("id 1 name = %q, want Alice", got[1])
	}
	if got[2] != "anon" {
		t.Errorf("id 2 name = %q, want anon (the NULL fallback)", got[2])
	}
}

func TestUserFunc_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "func.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table nums { id = int primary_key, v = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert nums [ { id: 1, v: 10 }, { id: 2, v: 20 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got := letQueryIDs(t, ctx, db, `
let inc = x -> x + 1
from nums | sort { id } | derive { w = (inc v) } | select { w }
`)
	if len(got) != 2 || got[0] != 11 || got[1] != 21 {
		t.Errorf("inc values = %v, want [11 21]", got)
	}
}

func TestLetBinding_E2E(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "let.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	insert := `insert users [ { id: 1, name: "a" }, { id: 2, name: "b" }, { id: 3, name: "c" } ]`
	if _, err := db.Exec(ctx, insert); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// A scalar binding referenced by a later query's filter.
	got := letQueryIDs(t, ctx, db, `
let min_id = 2
from users | filter id >= min_id | sort { id } | select { id }
`)
	if len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Errorf("scalar let ids = %v, want [2 3]", got)
	}

	// A relation binding inlined by a later `from`.
	got = letQueryIDs(t, ctx, db, `
let keep = (from users | filter id >= 2)
from keep | filter id < 3 | sort { id } | select { id }
`)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("relation let ids = %v, want [2]", got)
	}
}

// letQueryIDs runs a query script and returns its first column as int64 ids.
func letQueryIDs(t *testing.T, ctx context.Context, db *Database, query string) []int64 {
	t.Helper()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()

	var ids []int64
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		ids = append(ids, tup.Values[0].(int64))
	}
	return ids
}

func TestOverflow_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "overflow.zdb")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table docs { id = int primary_key, body = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	big := strings.Repeat("abc", 10000) // 30 000 bytes, several overflow pages
	if _, err := db.Exec(ctx, `insert docs [ { id: 1, body: $1 } ]`, big); err != nil {
		t.Fatalf("insert: %v", err)
	}
	assertBody(t, ctx, db, big)

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopen runs recovery and the orphan sweep; the overflow chain must survive.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()
	assertBody(t, ctx, db2, big)
}

func assertBody(t *testing.T, ctx context.Context, db *Database, want string) {
	t.Helper()
	plan, err := db.Query(ctx, `from docs | filter id == 1 | select { body }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = plan.Close() }()
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	got, ok := tup.Values[0].(string)
	if !ok {
		t.Fatalf("body type = %T, want string", tup.Values[0])
	}
	if got != want {
		t.Fatalf("body mismatch: got %d bytes, want %d", len(got), len(want))
	}
}

func TestCreateTable_ArrayColumnRejectedLoudly(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	_, err = db.Exec(ctx, `create table t { id = int, tags = [text] }`)
	if !errors.Is(err, prql.ErrUnsupportedColumnType) {
		t.Fatalf("err = %v, want prql.ErrUnsupportedColumnType", err)
	}
	// Loud: the message names the supported alternative.
	if !strings.Contains(err.Error(), "json") {
		t.Errorf("error %v does not name the json alternative", err)
	}
}
