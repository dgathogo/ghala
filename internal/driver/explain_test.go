package driver

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// End-to-end EXPLAIN: `explain <pipeline>` returns the textual plan as a
// one-column result instead of executing the pipeline.

func TestExplainEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "explain.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int primary_key, name = text, age = int }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(
		`insert users [ { id: 1, name: "Alice", age: 30 }, { id: 2, name: "Bob", age: 40 } ]`,
	); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(`create index idx_users_name on users { name }`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	var plan string
	if err := db.QueryRow(`explain from users | filter name == "Alice" | select { id }`).Scan(&plan); err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(plan, "Physical Execution Plan") {
		t.Errorf("plan missing header: %q", plan)
	}
	if !strings.Contains(plan, "IndexScan") || !strings.Contains(plan, "idx_users_name") {
		t.Errorf("plan should use idx_users_name: %q", plan)
	}

	// A sequential scan is reported when no index applies. `age` is neither the
	// primary key nor indexed.
	var seqPlan string
	if err := db.QueryRow(`explain from users | filter age == 30`).Scan(&seqPlan); err != nil {
		t.Fatalf("explain seq: %v", err)
	}
	if !strings.Contains(seqPlan, "SeqScan") {
		t.Errorf("plan should be a SeqScan: %q", seqPlan)
	}
}

// End-to-end EXPLAIN ANALYZE: `explain analyze <pipeline>` executes the pipeline
// and returns the plan annotated with per-operator actual rows and wall time.
func TestExplainAnalyzeEndToEnd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "explain-analyze.ghala")

	db, err := sql.Open("ghala", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`create table users { id = int primary_key, name = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`insert users [ { id: 1, name: "Alice" }, { id: 2, name: "Bob" } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.Exec(`create index idx_users_name on users { name }`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	var plan string
	if err := db.QueryRow(
		`explain analyze from users | filter name == "Alice" | select { id }`,
	).Scan(&plan); err != nil {
		t.Fatalf("explain analyze: %v", err)
	}
	if !strings.Contains(plan, "Physical Execution Plan (analyze)") {
		t.Errorf("plan missing analyze header: %q", plan)
	}
	if !strings.Contains(plan, "IndexScan") || !strings.Contains(plan, "idx_users_name") {
		t.Errorf("plan should use idx_users_name: %q", plan)
	}
	if !strings.Contains(plan, "rows=1") {
		t.Errorf("plan should report the actual row count: %q", plan)
	}
	if !strings.Contains(plan, "Total time:") {
		t.Errorf("plan should report the total time: %q", plan)
	}
}
