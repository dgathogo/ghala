package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// Contract tests for column-level CHECK constraints end-to-end:
//   - a valid insert succeeds and an invalid one is rejected;
//   - an update and an upsert that violate the predicate are rejected;
//   - a NULL predicate result passes (SQL CHECK semantics);
//   - a predicate may reference another column of the same row;
//   - the constraint survives reopen.

func TestCheckConstraint_InsertRejects(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_insert.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, age = int check age >= 0 }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, age: 30 } ]`); err != nil {
		t.Fatalf("valid insert: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 2, age: -1 } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("invalid insert err = %v, want ErrConstraintViolation", err)
	}
	// The rejected row was not written.
	if got := letQueryIDs(t, ctx, db, `from t | select { id }`); len(got) != 1 || got[0] != 1 {
		t.Errorf("ids = %v, want [1]", got)
	}
}

func TestCheckConstraint_UpdateRejects(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_update.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, age = int check age >= 0 }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, age: 30 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	_, err = db.Exec(ctx, `from t | filter id == 1 | update { age = -5 }`)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("invalid update err = %v, want ErrConstraintViolation", err)
	}
	if got := letQueryIDs(t, ctx, db, `from t | select { age }`); len(got) != 1 || got[0] != 30 {
		t.Errorf("age = %v, want [30]", got)
	}
}

func TestCheckConstraint_UpsertRejects(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_upsert.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, age = int check age >= 0 }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, age: 30 } ]`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	_, err = db.Exec(ctx, `insert t [ { id: 1, age: -1 } ] on conflict id do update { age = excluded.age }`)
	if !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("invalid upsert err = %v, want ErrConstraintViolation", err)
	}
	if got := letQueryIDs(t, ctx, db, `from t | select { age }`); len(got) != 1 || got[0] != 30 {
		t.Errorf("age = %v, want [30]", got)
	}
}

func TestCheckConstraint_NullPasses(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_null.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key, age = int check age >= 0 }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	// A NULL age makes the predicate NULL, which passes.
	if _, err := db.Exec(ctx, `insert t [ { id: 1 } ]`); err != nil {
		t.Fatalf("null insert: %v", err)
	}
}

func TestCheckConstraint_NotNullRejectsNull(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_notnull.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t {
		id = int primary_key,
		age = int not_null check age >= 0
	}`); err != nil {
		t.Fatalf("create: %v", err)
	}
	// not_null rejects NULL before the check is even evaluated.
	if _, err := db.Exec(ctx, `insert t [ { id: 1 } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("null insert err = %v, want ErrConstraintViolation", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 2, age: 30 } ]`); err != nil {
		t.Fatalf("valid insert: %v", err)
	}
}

func TestCheckConstraint_MultipleChecksAreAnded(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_multi.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t {
		id = int primary_key,
		age = int check age >= 0 check age <= 150
	}`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, age: 30 } ]`); err != nil {
		t.Fatalf("valid insert: %v", err)
	}
	for _, stmt := range []string{
		`insert t [ { id: 2, age: -1 } ]`,
		`insert t [ { id: 3, age: 200 } ]`,
	} {
		if _, err := db.Exec(ctx, stmt); !errors.Is(err, ErrConstraintViolation) {
			t.Errorf("%s err = %v, want ErrConstraintViolation", stmt, err)
		}
	}
}

func TestCheckConstraint_ComplexBooleanLogic(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_bool.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	// A single check may carry arbitrary boolean logic: `&&` binds tighter
	// than `||`, and parentheses override it.
	if _, err := db.Exec(ctx, `create table t {
		id = int primary_key,
		age = int check (age > 18 && parent_agreement == true) || age > 21,
		parent_agreement = bool
	}`); err != nil {
		t.Fatalf("create: %v", err)
	}

	// agree is nil for a NULL parent_agreement, exercising three-valued logic.
	trueVal, falseVal := true, false
	cases := []struct {
		id    int
		age   int
		agree *bool
		ok    bool
	}{
		{1, 20, &trueVal, true},   // 20 > 18 && agreed
		{2, 20, &falseVal, false}, // neither branch
		{3, 22, &falseVal, true},  // 22 > 21
		{4, 17, &trueVal, false},  // too young
		{5, 22, nil, true},        // unknown || true = true
		{6, 20, nil, true},        // unknown || false = unknown -> passes
		{7, 17, nil, false},       // false || false = false
	}
	for _, tc := range cases {
		var stmt string
		if tc.agree == nil {
			stmt = fmt.Sprintf(`insert t [ { id: %d, age: %d } ]`, tc.id, tc.age)
		} else {
			stmt = fmt.Sprintf(
				`insert t [ { id: %d, age: %d, parent_agreement: %t } ]`,
				tc.id, tc.age, *tc.agree,
			)
		}
		err := func() error { _, e := db.Exec(ctx, stmt); return e }()
		if tc.ok && err != nil {
			t.Errorf("case %+v: unexpected error %v", tc, err)
		}
		if !tc.ok && !errors.Is(err, ErrConstraintViolation) {
			t.Errorf("case %+v: err = %v, want ErrConstraintViolation", tc, err)
		}
	}
}

func TestCheckConstraint_ReferencesOtherColumn(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_cross.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t {
		id = int primary_key,
		lo = int,
		hi = int check hi >= lo
	}`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, lo: 1, hi: 5 } ]`); err != nil {
		t.Fatalf("valid insert: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 2, lo: 5, hi: 1 } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("invalid insert err = %v, want ErrConstraintViolation", err)
	}
}

func TestCheckConstraint_AlterAdd(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_alter.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `alter table t add age = int check age >= 0`); err != nil {
		t.Fatalf("alter add: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, age: 30 } ]`); err != nil {
		t.Fatalf("valid insert: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 2, age: -1 } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("invalid insert err = %v, want ErrConstraintViolation", err)
	}

	// A predicate referencing an unknown column is rejected at DDL time.
	if _, err := db.Exec(ctx, `alter table t add bad = int check missing > 0`); err == nil {
		t.Error("alter add with an unknown-column check succeeded, want error")
	}
}

func TestCheckConstraint_DropReferencedColumnRejected(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_drop.ghala")
	ctx := context.Background()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(ctx, `create table t {
		id = int primary_key,
		lo = int,
		hi = int check hi >= lo
	}`); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Dropping `lo` would leave `hi`'s check referencing a missing column.
	if _, err := db.Exec(ctx, `alter table t drop column lo`); err == nil {
		t.Error("drop of a column referenced by a check succeeded, want error")
	}
	// Dropping `hi` removes the check with it and is allowed.
	if _, err := db.Exec(ctx, `alter table t drop column hi`); err != nil {
		t.Fatalf("drop of the checked column: %v", err)
	}
}

func TestCheckConstraint_SurvivesReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check_reopen.ghala")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table t { id = int primary_key, age = int check age >= 0 }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(ctx, `insert t [ { id: 1, age: 30 } ]`); err != nil {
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
	if _, err := db2.Exec(ctx, `insert t [ { id: 2, age: -1 } ]`); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("invalid insert after reopen err = %v, want ErrConstraintViolation", err)
	}
}
