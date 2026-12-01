package engine

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// Contract: a json column works end-to-end. Array literals and maps insert
// (the 4.4d rejection message's promised alternative), JSON text round-trips
// across close/reopen, and queries render the stored payload back as JSON
// text — never opaque binary.

func jsonSeed(t *testing.T, dbPath string) {
	t.Helper()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table docs { id = int primary_key, tags = json }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, q := range []string{
		`insert docs [ { id = 1, tags = ["a", "b"] } ]`,
		`insert docs [ { id = 2, tags = { k = 1 } } ]`,
		`insert docs [ { id = 3, tags = "{\"nested\": [1, 2]}" } ]`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %q: %v", q, err)
		}
	}
}

func TestJSON_InsertArrayAndMapLiterals(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "json.ghala")
	jsonSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	session := db.NewSession()
	rows, err := session.Query(ctx, `from docs | filter id == 1 | select { tags }`, nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("next: %v", err)
	}
	got, ok := dest[0].(string)
	if !ok {
		t.Fatalf("json value materialized as %T, want string", dest[0])
	}
	if got != `["a", "b"]` {
		t.Errorf("rendered json = %s, want [\"a\", \"b\"]", got)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestJSON_RoundTripsAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "json_roundtrip.ghala")
	jsonSeed(t, dbPath)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	session := db.NewSession()
	rows, err := session.Query(ctx, `from docs | filter id == 3 | select { tags }`, nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("next: %v", err)
	}
	got, ok := dest[0].(string)
	if !ok {
		t.Fatalf("json value materialized as %T, want string", dest[0])
	}
	if got != `{"nested": [1, 2]}` {
		t.Errorf("rendered json = %s, want {\"nested\": [1, 2]}", got)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// Invalid JSON is rejected loudly at insert; the table keeps its prior rows.
func TestJSON_InvalidJSONRejected(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "json_invalid.ghala")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table docs { id = int primary_key, tags = json }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert docs [ { id = 1, tags = "{\"k\":" } ]`); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestJSON_StreamingOverflowAndCachedParity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "json_overflow.ghala")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	if _, err := db.Exec(ctx, `create table docs { id = int primary_key, payload = json not_null }`); err != nil {
		t.Fatalf("create: %v", err)
	}

	buildBigDoc := func(seed int) string {
		var b strings.Builder
		b.WriteString(`{"items": [`)
		for j := range 2200 {
			if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, `{"idx": %d, "val": "payload-%d-%05d"}`, j, seed, j)
		}
		b.WriteString(`]}`)
		return b.String()
	}

	want := map[int64]string{
		1: `{"id": 1, "kind": "small"}`,
		2: buildBigDoc(2),
		3: `{"id": 3, "kind": "small"}`,
		4: buildBigDoc(4),
	}
	session := db.NewSession()
	for id := int64(1); id <= 4; id++ {
		if _, err := session.Exec(
			ctx,
			`insert docs [ { id = $1, payload = $2 } ]`,
			[]driver.NamedValue{
				{Ordinal: 1, Value: id},
				{Ordinal: 2, Value: want[id]},
			},
		); err != nil {
			t.Fatalf("insert id=%d: %v", id, err)
		}
	}

	runCheck := func(query string, wantOrder []int64) {
		rows, err := session.Query(ctx, query, nil)
		if err != nil {
			t.Fatalf("query %q: %v", query, err)
		}
		defer func() { _ = rows.Close() }()

		var gotIDs []int64
		dest := make([]driver.Value, 2)
		for {
			err := rows.Next(dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("rows.Next(%q): %v", query, err)
			}
			id := dest[0].(int64)
			gotIDs = append(gotIDs, id)
			gotPayload, ok := dest[1].(string)
			if !ok {
				t.Fatalf("payload for id=%d got type %T, want string", id, dest[1])
			}
			if gotPayload != want[id] {
				t.Fatalf("payload mismatch for id=%d (len=%d vs want %d)", id, len(gotPayload), len(want[id]))
			}
		}
		if len(gotIDs) != len(wantOrder) {
			t.Fatalf("query %q row count = %d, want %d", query, len(gotIDs), len(wantOrder))
		}
		for i := range wantOrder {
			if gotIDs[i] != wantOrder[i] {
				t.Fatalf("query %q order[%d] = %d, want %d", query, i, gotIDs[i], wantOrder[i])
			}
		}
	}

	// Streaming IndexOrderScan path (run twice to exercise plan cache and buffer reuse).
	runCheck(`from docs | sort {id} | select { id, payload }`, []int64{1, 2, 3, 4})
	runCheck(`from docs | sort {id} | select { id, payload }`, []int64{1, 2, 3, 4})

	// Non-streaming filtered path.
	runCheck(`from docs | filter id > 0 | sort {-id} | select { id, payload }`, []int64{4, 3, 2, 1})
	runCheck(`from docs | filter id > 0 | sort {-id} | select { id, payload }`, []int64{4, 3, 2, 1})
}
