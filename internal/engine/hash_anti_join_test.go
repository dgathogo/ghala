package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestHashAntiJoin_CachedPlanEmptyRightToggleAndDDL(t *testing.T) {
	db, err := GetOrCreateWithOptions(":memory:", Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	stmts := []string{
		`create table items { id = int primary_key, cat = text not_null, parent_id = int }`,
		`create index idx_items_cat on items { cat }`,
		`create table excl { rid = int primary_key, id = int, note = text, tag = text not_null }`,
		`insert items [
			{ id = 1, cat = "jazz", parent_id = null },
			{ id = 2, cat = "jazz", parent_id = 1 },
			{ id = 3, cat = "rock", parent_id = 99 },
			{ id = 4, cat = "pop", parent_id = 99 },
		]`,
		// Start with 1 row in excl whose join key id IS NULL (RightEmpty() == true, RowCount() == 1).
		// Keeping RowCount() constant avoids rowsDrifted eviction so cached-plan reuse is exercised.
		`insert excl [ { rid = 1, id = null, note = null, tag = "seed" } ]`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}

	sess := db.NewSession()
	defer func() { _ = sess.Close() }()

	const q = `from items | join side:left excl (==id) | filter excl.id == null | group {items.cat} (aggregate {n = count}) | sort cat`

	queryPairs := func() map[string]int64 {
		t.Helper()
		rows, err := sess.Query(ctx, q, nil)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer func() { _ = rows.Close() }()
		out := make(map[string]int64)
		var vals [2]driver.Value
		for {
			if err := rows.Next(vals[:]); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				t.Fatalf("rows.Next: %v", err)
			}
			out[vals[0].(string)] = vals[1].(int64)
		}
		return out
	}

	queryString := func(sql string) string {
		t.Helper()
		rows, err := sess.Query(ctx, sql, nil)
		if err != nil {
			t.Fatalf("query(%s): %v", sql, err)
		}
		defer func() { _ = rows.Close() }()
		var vals [1]driver.Value
		if err := rows.Next(vals[:]); err != nil {
			t.Fatalf("rows.Next(%s): %v", sql, err)
		}
		return vals[0].(string)
	}

	// 1. All-NULL join key in excl -> IndexGroupCount fast path.
	analyzeEmpty := queryString("explain analyze " + q)
	if !strings.Contains(analyzeEmpty, "IndexGroupCount(items.idx_items_cat) [anti-join on excl]") {
		t.Fatalf("expected IndexGroupCount anti-join in explain analyze:\n%s", analyzeEmpty)
	}
	got1 := queryPairs()
	if got1["jazz"] != 2 || got1["pop"] != 1 || got1["rock"] != 1 || len(got1) != 3 {
		t.Fatalf("all-NULL excl got %v", got1)
	}

	// 2. Update excl.id NULL -> 1 (same RowCount() == 1 -> true cached plan hit!).
	if _, err := db.Exec(ctx, `from excl | filter rid == 1 | update { id = 1 }`); err != nil {
		t.Fatalf("update excl id=1: %v", err)
	}
	got2 := queryPairs()
	if got2["jazz"] != 1 || got2["pop"] != 1 || got2["rock"] != 1 || len(got2) != 3 {
		t.Fatalf("after update excl id=1 got %v", got2)
	}

	// 3. Update excl.id 1 -> NULL -> same cached plan flips back to B+Tree fast path.
	if _, err := db.Exec(ctx, `from excl | filter rid == 1 | update { id = null }`); err != nil {
		t.Fatalf("update excl id=null: %v", err)
	}
	got3 := queryPairs()
	if got3["jazz"] != 2 || got3["pop"] != 1 || got3["rock"] != 1 || len(got3) != 3 {
		t.Fatalf("after update excl id=null got %v", got3)
	}

	// 4. DDL invalidation (drop index) still computes accurate fallback counts.
	if _, err := db.Exec(ctx, `drop index idx_items_cat`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	gotPostDrop := queryPairs()
	if gotPostDrop["jazz"] != 2 || gotPostDrop["pop"] != 1 || gotPostDrop["rock"] != 1 || len(gotPostDrop) != 3 {
		t.Fatalf("after drop index got %v", gotPostDrop)
	}

	// 5. Self-anti-join exercising SessionSet without deadlock.
	rowsSelf, err := sess.Query(
		ctx,
		`from items | join side:left p = items (items.parent_id == p.id) | filter p.id == null | group {items.cat} (aggregate {n = count}) | sort cat`,
		nil,
	)
	if err != nil {
		t.Fatalf("self-anti-join: %v", err)
	}
	gotSelf := make(map[string]int64)
	var selfVals [2]driver.Value
	for {
		if err := rowsSelf.Next(selfVals[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("self-anti-join next: %v", err)
		}
		gotSelf[selfVals[0].(string)] = selfVals[1].(int64)
	}
	_ = rowsSelf.Close()
	// id=2 matches parent_id=1, so jazz has only id=1 unmatched; pop=1 (id=4), rock=1 (id=3).
	if gotSelf["jazz"] != 1 || gotSelf["pop"] != 1 || gotSelf["rock"] != 1 {
		t.Fatalf("self-anti-join counts = %v", gotSelf)
	}

	// 6. Transaction workspace overlay sees staged inserts/deletes on L and R, then cleanly rolls back.
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert excl [ { rid = 2, id = 3, note = null, tag = "tx" } ]`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("tx insert excl: %v", err)
	}
	if _, err := tx.Exec(ctx, `insert items [ { id = 5, cat = "pop", parent_id = null } ]`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("tx insert items: %v", err)
	}
	gotTx := queryPairs()
	// id=3 in rock is excluded by staged excl, and id=5 in pop is added.
	if gotTx["jazz"] != 2 || gotTx["pop"] != 2 || gotTx["rock"] != 0 || len(gotTx) != 2 {
		_ = tx.Rollback()
		t.Fatalf("tx overlay counts = %v, want {jazz:2 pop:2}", gotTx)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("tx rollback: %v", err)
	}
	gotAfterRollback := queryPairs()
	if gotAfterRollback["jazz"] != 2 || gotAfterRollback["pop"] != 1 || gotAfterRollback["rock"] != 1 {
		t.Fatalf("after rollback = %v", gotAfterRollback)
	}

	// 7. Verify nullable non-key column `excl.note == null` returns matched NULL-note rows.
	if _, err := db.Exec(ctx, `insert excl [ { rid = 2, id = 3, note = null, tag = "keep" } ]`); err != nil {
		t.Fatalf("insert excl id=3: %v", err)
	}
	rows, err := sess.Query(
		ctx,
		`from items | join side:left excl (==id) | filter excl.note == null | select {items.id} | sort items.id`,
		nil,
	)
	if err != nil {
		t.Fatalf("nullable note query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var gotIDs []int64
	var vals [1]driver.Value
	for {
		if err := rows.Next(vals[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("rows.Next nullable note: %v", err)
		}
		gotIDs = append(gotIDs, vals[0].(int64))
	}
	// All 4 items survive (1,2,4 unmatched; 3 matched excl.note=NULL).
	if len(gotIDs) != 4 || gotIDs[0] != 1 || gotIDs[1] != 2 || gotIDs[2] != 3 || gotIDs[3] != 4 {
		t.Fatalf("nullable non-key ids = %v, want [1 2 3 4]", gotIDs)
	}
}
