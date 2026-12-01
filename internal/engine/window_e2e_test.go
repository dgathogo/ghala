package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: window functions in `derive` compute over the whole relation end to
// end through the query path.

// TestWindowFrames_E2E confirms `rolling:` and `range:` frames compute the
// aggregate over the selected rows end to end.
func TestWindowFrames_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "window_frames.ghala")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table scores { id = int primary_key, score = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert scores [
		{ id: 1, score: 10 }, { id: 2, score: 20 },
		{ id: 3, score: 20 }, { id: 4, score: 30 }
	]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// rolling:2 = rows:-1..0: current plus previous row.
	got := letQueryIDs(t, ctx, db,
		`from scores | sort { id } | window rolling:2 (derive { s = sum score }) | select { s }`)
	if want := []int64{10, 30, 40, 50}; !equalInt64s(got, want) {
		t.Errorf("rolling:2 = %v, want %v", got, want)
	}

	// range:-2..0 over the sorted score: rows within 2 of the current value.
	got = letQueryIDs(t, ctx, db,
		`from scores | sort { score } | window range:-2..0 (derive { s = sum score }) | select { s }`)
	if want := []int64{10, 40, 40, 30}; !equalInt64s(got, want) {
		t.Errorf("range:-2..0 = %v, want %v", got, want)
	}
}

func equalInt64s(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestWindow_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "window.ghala")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table users { id = int primary_key, age = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	insert := `insert users [ { id: 1, age: 30 }, { id: 2, age: 17 }, { id: 3, age: 25 }, { id: 4, age: 40 } ]`
	if _, err := db.Exec(ctx, insert); err != nil {
		t.Fatalf("insert: %v", err)
	}

	// row_number over the whole relation in id order.
	plan, err := db.Query(ctx,
		`from users | sort { id } | derive { rn = row_number } | select { rn }`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	var rns []int64
	for {
		tup, err := plan.Next(ctx)
		if err != nil {
			break
		}
		rns = append(rns, tup.Values[0].(int64))
	}
	_ = plan.Close()
	if len(rns) != 4 || rns[0] != 1 || rns[3] != 4 {
		t.Errorf("row_number = %v, want [1 2 3 4]", rns)
	}

	// A whole-relation aggregate broadcast to every row.
	plan, err = db.Query(ctx, `from users | derive { total = sum age } | take 1 | select { total }`)
	if err != nil {
		t.Fatalf("query total: %v", err)
	}
	tup, err := plan.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	_ = plan.Close()
	if tup.Values[0] != int64(112) {
		t.Errorf("total = %v, want 112", tup.Values[0])
	}
}
