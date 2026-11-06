package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// Contract: window functions in `derive` compute over the whole relation end to
// end through the query path.

func TestWindow_E2E(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "window.zdb")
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
