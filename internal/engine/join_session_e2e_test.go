package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"testing"
)

// queryAllCommitted runs a committed query and returns every row's values.
func queryAllCommitted(t *testing.T, db *Database, query string) [][]any {
	t.Helper()
	ctx := context.Background()
	plan, err := db.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = plan.Close() }()
	var out [][]any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		out = append(out, append([]any(nil), tup.Values...))
	}
	return out
}

// querySessionRows drains a session query (the transaction read path) into rows.
func querySessionRows(t *testing.T, ctx context.Context, sess *Session, query string) [][]any {
	t.Helper()
	rows, err := sess.Query(ctx, query, nil)
	if err != nil {
		t.Fatalf("session query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	dest := make([]driver.Value, len(rows.Columns()))
	var out [][]any
	for {
		if err := rows.Next(dest); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("rows.Next: %v", err)
		}
		row := make([]any, len(dest))
		for i := range dest {
			row[i] = dest[i]
		}
		out = append(out, row)
	}
	return out
}

// TestJoinSession_SelfJoinCommitted pins that a committed self-join returns the
// reference rows on a cold plan and on a reused one. The cache-reuse run
// exercises a session set that was released and re-armed on the second
// execution.
func TestJoinSession_SelfJoinCommitted(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table employees { id = int primary_key, manager = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(
		ctx,
		`insert employees [ { id: 1, manager: 1 }, { id: 2, manager: 1 }, { id: 3, manager: 2 } ]`,
	); err != nil {
		t.Fatalf("insert: %v", err)
	}

	const query = `from employees | join side:left m=employees (manager == m.id) | select { id, mgr = m.id } | sort { id }`
	want := [][]any{{int64(1), int64(1)}, {int64(2), int64(1)}, {int64(3), int64(2)}}
	for run := range 3 {
		got := queryAllCommitted(t, db, query)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d = %v, want %v", run, got, want)
		}
	}
}

// TestJoinSession_SelfJoinInTransaction pins the transaction read path: a
// self-join over the session's staged workspace view sees read-your-own-writes,
// returns the reference rows, and commits cleanly (its read sessions release
// before the apply takes table write locks).
func TestJoinSession_SelfJoinInTransaction(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table employees { id = int primary_key, manager = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert employees [ { id: 1, manager: 1 }, { id: 2, manager: 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	sess := db.NewSession()
	defer func() { _ = sess.Close() }()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := sess.Exec(ctx, `insert employees [ { id: 3, manager: 2 } ]`, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	const query = `from employees | join side:left m=employees (manager == m.id) | select { id, mgr = m.id } | sort { id }`
	got := querySessionRows(t, ctx, sess, query)
	want := [][]any{{int64(1), int64(1)}, {int64(2), int64(1)}, {int64(3), int64(2)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("in-tx self-join = %v, want %v", got, want)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	committed := queryAllCommitted(t, db, `from employees | select { id } | sort { id }`)
	if wantCommitted := [][]any{{int64(1)}, {int64(2)}, {int64(3)}}; !reflect.DeepEqual(committed, wantCommitted) {
		t.Fatalf("committed rows = %v, want [1 2 3]", committed)
	}
}

// TestJoinSession_ConcurrentSelfJoinsAndWriter runs self-joins while a writer
// commits, under -race: the shared read sessions must neither race nor deadlock
// against the writer's apply.
func TestJoinSession_ConcurrentSelfJoinsAndWriter(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	if _, err := db.Exec(ctx, `create table employees { id = int primary_key, manager = int }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert employees [ { id: 1, manager: 1 }, { id: 2, manager: 1 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	const query = `from employees | join m=employees (manager == m.id) | select { id }`
	runOnce := func() error {
		plan, err := db.Query(ctx, query)
		if err != nil {
			return err
		}
		defer func() { _ = plan.Close() }()
		for {
			tup, err := plan.Next(ctx)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if tup == nil {
				return nil
			}
		}
	}

	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for i := 100; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			// A busy timeout under contention is acceptable; the writer's job is
			// to apply bursts, not to succeed every iteration.
			_, _ = db.Exec(ctx, fmt.Sprintf(`insert employees [ { id: %d, manager: 1 } ]`, i))
		}
	})

	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 30 {
				if err := runOnce(); err != nil {
					t.Errorf("self-join: %v", err)
					return
				}
			}
		})
	}
	readers.Wait()
	close(stop)
	writer.Wait()
}
