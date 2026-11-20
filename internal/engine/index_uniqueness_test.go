package engine

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/table"
)

// lookupIndexMeta returns the metadata of the index named name, or ok=false.
func lookupIndexMeta(idxes []table.IndexMeta, name string) (table.IndexMeta, bool) {
	for _, ix := range idxes {
		if ix.Name == name {
			return ix, true
		}
	}
	return table.IndexMeta{}, false
}

// TestPKIndexUniqueness_PlannerVisible pins T1.1: the implicit primary-key index
// built by `create table` stays non-unique (its uniqueness is enforced by the
// primary-key path, not the tree), so IndexMeta.IsUnique is false for it and the
// write path never re-checks the tree per insert. IndexMeta.KeyUnique must still
// report it unique, so the join planner can treat a full-key probe as at most
// one row. A plain non-unique index on a non-key column must not be reported
// unique.
func TestPKIndexUniqueness_PlannerVisible(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := t.Context()
	if _, err := db.Exec(ctx, `create table users { id = int primary_key, email = text }`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(ctx, `create index idx_email on users { email }`); err != nil {
		t.Fatalf("create index: %v", err)
	}

	view, err := db.provider.GetTable("users")
	if err != nil {
		t.Fatalf("users missing: %v", err)
	}
	columnMeta := view.ColumnMeta()

	pkIdx, ok := lookupIndexMeta(view.Indexes(), "pk_users")
	if !ok {
		t.Fatal("implicit primary-key index pk_users not registered")
	}
	if pkIdx.IsUnique {
		t.Error("implicit pk index must stay non-unique: the tree does not enforce it")
	}
	if !pkIdx.KeyUnique(columnMeta) {
		t.Error("KeyUnique(pk_users) = false, want true (planner must see pk uniqueness)")
	}

	emailIdx, ok := lookupIndexMeta(view.Indexes(), "idx_email")
	if !ok {
		t.Fatal("idx_email not registered")
	}
	if emailIdx.KeyUnique(columnMeta) {
		t.Error("KeyUnique(idx_email) = true, want false (plain non-unique index)")
	}
}
