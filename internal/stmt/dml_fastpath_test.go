package stmt

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/table"
)

func newIndexedFastpathTable(t *testing.T) (*table.Table, *catalog.Catalog, *MockTableProvider) {
	t.Helper()
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "name", TypeID: encoding.TypeVarchar},
		{Name: "score", TypeID: encoding.TypeInt},
	}); err != nil {
		t.Fatalf("AddTable(users): %v", err)
	}
	tbl := newSeededTable(
		t,
		[]string{"id", "name", "score"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar},
			{Name: "score", TypeID: encoding.TypeInt},
		},
		[][]any{
			{int64(1), "alpha", int64(10)},
			{int64(2), "beta", int64(20)},
			{int64(3), "gamma", int64(30)},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tbl}}
	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider
	if err := ddl.Execute(compileDDL(t, cat, `create unique index pk_users on users { id }`)); err != nil {
		t.Fatalf("create index: %v", err)
	}
	return tbl, cat, provider
}

func TestSingleKeyFastPath_StagedMutationsAndRollback(t *testing.T) {
	tbl, cat, provider := newIndexedFastpathTable(t)
	dml, _ := stagedDMLWithCatalog(provider, cat)

	// 1. Staged insert, then update and delete by PK before commit.
	insStmt := compileDML(t, provider, cat, `insert users [ { id = 4, name = "delta", score = 40 } ]`)
	if _, err := dml.Execute(insStmt); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	updStmt := compileDML(t, provider, cat, `from users | filter id == $1 | update { score = score + 5 }`)
	n, err := dml.Execute(updStmt, int64(4))
	if err != nil || n != 1 {
		t.Fatalf("update staged row: n=%d err=%v", n, err)
	}

	// 2. Staged PK move (id 2 -> 20): old PK misses, new PK hits.
	moveStmt := compileDML(t, provider, cat, `from users | filter id == $1 | update { id = 20 }`)
	if n, err := dml.Execute(moveStmt, int64(2)); err != nil || n != 1 {
		t.Fatalf("move PK: n=%d err=%v", n, err)
	}
	delByID := compileDML(t, provider, cat, `from users | filter id == $1 | delete`)
	if n, err := dml.Execute(delByID, int64(2)); err != nil || n != 0 {
		t.Fatalf("delete old moved PK: n=%d err=%v, want 0", n, err)
	}
	if n, err := dml.Execute(delByID, int64(20)); err != nil || n != 1 {
		t.Fatalf("delete new moved PK: n=%d err=%v, want 1", n, err)
	}

	// Abandoning the workspace leaves committed table untouched (rollback).
	if got := tbl.RowCount(); got != 3 {
		t.Fatalf("RowCount after rollback = %d, want 3", got)
	}

	// 3. Apply committed update + delete + NULL + float fallback.
	dml2, ws2 := stagedDMLWithCatalog(provider, cat)
	delNull := compileDML(t, provider, cat, `from users | filter id == null | delete`)
	if n, err := dml2.Execute(delNull); err != nil || n != 0 {
		t.Fatalf("delete id==null: n=%d err=%v", n, err)
	}
	updFloat := compileDML(t, provider, cat, `from users | filter id == 1.0 | update { score = 99 }`)
	if n, err := dml2.Execute(updFloat); err != nil || n != 1 {
		t.Fatalf("float cross-type update: n=%d err=%v", n, err)
	}
	if _, err := ws2.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	dml3, ws3 := stagedDMLWithCatalog(provider, cat)
	del3 := compileDML(t, provider, cat, `from users | filter id == 3 | delete`)
	if n, err := dml3.Execute(del3); err != nil || n != 1 {
		t.Fatalf("autocommit delete: n=%d err=%v", n, err)
	}
	if _, err := ws3.Apply(); err != nil {
		t.Fatalf("apply 3: %v", err)
	}
	if got := tbl.RowCount(); got != 2 {
		t.Fatalf("final RowCount = %d, want 2", got)
	}
}

func TestSingleKeyFastPath_CheckReturningAndFK(t *testing.T) {
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("parents", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "score", TypeID: encoding.TypeInt, Check: "score > 0"},
	}); err != nil {
		t.Fatalf("AddTable(parents): %v", err)
	}
	if _, err := cat.AddTable("children", 11, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{
			Name:   "parent_id",
			TypeID: encoding.TypeInt,
			ForeignKey: &catalog.ForeignKey{
				RefTable:  "parents",
				RefColumn: "id",
				OnDelete:  catalog.DeleteCascade,
			},
		},
	}); err != nil {
		t.Fatalf("AddTable(children): %v", err)
	}

	parents := newSeededTable(
		t,
		[]string{"id", "score"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "score", TypeID: encoding.TypeInt, Check: "score > 0"},
		},
		[][]any{{int64(1), int64(10)}, {int64(2), int64(20)}},
	)
	children := newSeededTable(
		t,
		[]string{"id", "parent_id"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "parent_id", TypeID: encoding.TypeInt},
		},
		[][]any{{int64(100), int64(1)}, {int64(200), int64(2)}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"parents": parents, "children": children}}
	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider
	if err := ddl.Execute(compileDDL(t, cat, `create unique index pk_parents on parents { id }`)); err != nil {
		t.Fatalf("create index(parents): %v", err)
	}

	dml, ws := stagedDMLWithCatalog(provider, cat)

	// CHECK constraint must still fire on fast path.
	badCheck := compileDML(t, provider, cat, `from parents | filter id == 1 | update { score = -5 }`)
	if _, err := dml.Execute(badCheck); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("CHECK violation err = %v, want ErrConstraintViolation", err)
	}

	// RETURNING works on update fast path.
	updRet := compileDML(
		t,
		provider,
		cat,
		`from parents | filter id == 1 | update { score = 50 } returning { id, score }`,
	)
	if n, err := dml.Execute(updRet); err != nil || n != 1 {
		t.Fatalf("update returning: n=%d err=%v", n, err)
	}
	if len(dml.ReturningRows) != 1 || dml.ReturningRows[0][1] != int64(50) {
		t.Fatalf("update returning = %+v, want score=50", dml.ReturningRows)
	}

	// FK ON DELETE CASCADE + RETURNING works on delete fast path.
	delRet := compileDML(t, provider, cat, `from parents | filter id == 1 | delete returning { id }`)
	if n, err := dml.Execute(delRet); err != nil || n != 1 {
		t.Fatalf("delete returning: n=%d err=%v", n, err)
	}
	if len(dml.ReturningRows) != 1 || dml.ReturningRows[0][0] != int64(1) {
		t.Fatalf("delete returning = %+v, want id=1", dml.ReturningRows)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := children.RowCount(); got != 1 {
		t.Fatalf("children RowCount after cascade delete = %d, want 1", got)
	}
}

func TestBoundedRangeDMLFastPath(t *testing.T) {
	tbl, cat, provider := newIndexedFastpathTable(t)
	dml, _ := stagedDMLWithCatalog(provider, cat)

	// Staged insert id=5 (outside committed [1..3]), move id=1 -> 10, move id=3 -> 2.
	ins := compileDML(t, provider, cat, `insert users [ { id = 5, name = "eps", score = 50 } ]`)
	if _, err := dml.Execute(ins); err != nil {
		t.Fatalf("staged insert: %v", err)
	}

	// Closed range [2, 5] hits committed id=2, id=3 and staged id=5 -> 3 rows.
	updRange := compileDML(t, provider, cat, `from users | filter id >= $1 && id <= $2 | update { score = score + 1 }`)
	n, err := dml.Execute(updRange, int64(2), int64(5))
	if err != nil || n != 3 {
		t.Fatalf("closed range update: n=%d err=%v, want 3", n, err)
	}

	// Open/flipped range (1 < id && 6 > id) hits id=2,3,5 -> 3 rows; test open (2, 5) hits id=3 only.
	updOpen := compileDML(t, provider, cat, `from users | filter $1 < id && $2 > id | update { score = score + 2 }`)
	if n, err := dml.Execute(updOpen, int64(2), int64(5)); err != nil || n != 1 {
		t.Fatalf("open range update: n=%d err=%v, want 1", n, err)
	}

	// Inverted and NULL bounds yield 0 rows.
	if n, err := dml.Execute(updRange, int64(10), int64(2)); err != nil || n != 0 {
		t.Fatalf("inverted range update: n=%d err=%v, want 0", n, err)
	}
	if n, err := dml.Execute(updRange, nil, int64(5)); err != nil || n != 0 {
		t.Fatalf("null bound update: n=%d err=%v, want 0", n, err)
	}

	// Bounded delete on [2, 5] deletes id=2, 3, 5 -> 3 rows; committed table unaffected before apply.
	delRange := compileDML(t, provider, cat, `from users | filter id >= $1 && id <= $2 | delete`)
	if n, err := dml.Execute(delRange, int64(2), int64(5)); err != nil || n != 3 {
		t.Fatalf("range delete: n=%d err=%v, want 3", n, err)
	}
	if got := tbl.RowCount(); got != 3 {
		t.Fatalf("committed RowCount before apply = %d, want 3", got)
	}

	// Committed apply path on clean workspace: delete [1, 2] removes 2 rows.
	dml2, ws2 := stagedDMLWithCatalog(provider, cat)
	if n, err := dml2.Execute(delRange, int64(1), int64(2)); err != nil || n != 2 {
		t.Fatalf("committed range delete: n=%d err=%v, want 2", n, err)
	}
	if _, err := ws2.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tbl.RowCount(); got != 1 {
		t.Fatalf("final RowCount = %d, want 1", got)
	}
}
