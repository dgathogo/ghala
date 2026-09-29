package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"
)

// TestMemoryMode_Lifecycle exercises a full create/insert/query cycle on an
// in-memory database. The :memory: path must never touch a file manager; a
// regression there deadlocked the first DDL statement non-preemptibly (the
// test timeout cannot interrupt it), so the whole sequence runs under a
// watchdog that converts a hang into a clean failure.
func TestMemoryMode_Lifecycle(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- runMemoryModeLifecycle(db)
	}()

	select {
	case err := <-done:
		RemoveForTest(":memory:")
		if err != nil {
			t.Fatalf("memory-mode lifecycle failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		// Skip RemoveForTest: the stuck goroutine holds the database lock, so
		// cleanup would block too. The process exits once the test fails.
		t.Fatal("memory-mode lifecycle did not complete; :memory: path likely deadlocked")
	}
}

func runMemoryModeLifecycle(db *Database) error {
	ctx := context.Background()

	if _, err := db.Exec(ctx, "create table users [ id: int64, name: string ]"); err != nil {
		return fmt.Errorf("create table: %w", err)
	}
	if _, err := db.Exec(
		ctx,
		`insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`,
	); err != nil {
		return fmt.Errorf("insert: %w", err)
	}

	plan, err := db.Query(ctx, "from users | select { id, name } | sort { id }")
	if err != nil {
		return fmt.Errorf("query: %w", err)
	}
	defer func() { _ = plan.Close() }()

	var got []any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("next: %w", err)
		}
		got = append(got, tup.Values...)
	}
	want := []any{int64(1), "Alice", int64(2), "Bob"}
	if len(got) != len(want) {
		return fmt.Errorf("expected %d values, got %d: %v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			return fmt.Errorf("value %d: got %v, want %v", i, got[i], want[i])
		}
	}
	return nil
}
