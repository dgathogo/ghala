package stmt

import (
	"errors"
	"slices"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// TestDMLExecute_PositionalInsert confirms that DMLExecutor consumes normalized
// prql.InsertStmt and assigns columns positionally without per-row map lookups.
func TestDMLExecute_PositionalInsert(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: true},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}

	tableData := newTestTable(t,
		[]string{"id", "name", "location"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
			{
				Name:            "location",
				TypeID:          addrType.TypeID,
				IsNullable:      true,
				CompositeFields: addrType.Fields,
			},
		},
	)

	provider := &MockTableProvider{
		tables: map[string]*table.Table{
			"users": tableData,
		},
	}
	dml, ws := stagedDML(provider)

	// Row 1: id=1, name="Alice", location.street="Main St", location.zip=94105
	// Row 2: id=2, name=nil, location.street="Oak Ave", location.zip=nil
	stmt := &prql.InsertStmt{
		Table:   "users",
		Columns: []string{"id", "location.street", "location.zip", "name"},
		Rows: [][]prql.Expr{
			{
				&prql.Literal{Value: int64(1), Type: prql.TypeInt},
				&prql.Literal{Value: "Main St", Type: prql.TypeText},
				&prql.Literal{Value: int64(94105), Type: prql.TypeInt},
				&prql.Literal{Value: "Alice", Type: prql.TypeText},
			},
			{
				&prql.Literal{Value: int64(2), Type: prql.TypeInt},
				&prql.Literal{Value: "Oak Ave", Type: prql.TypeText},
				nil, // omitted nullable composite leaf
				nil, // omitted nullable top-level column
			},
		},
	}

	n, err := dml.Execute(stmt)
	if err != nil {
		t.Fatalf("dml.Execute: %v", err)
	}
	if n != 2 {
		t.Fatalf("dml.Execute affected = %d, want 2", n)
	}

	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if tableData.RowCount() != 2 {
		t.Fatalf("tableData rows = %d, want 2", tableData.RowCount())
	}
	rows, err := table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan tableData: %v", err)
	}

	row1 := rows[0].Values
	if row1[0] != int64(1) || row1[1] != "Alice" {
		t.Errorf("row1 base columns = %v", row1)
	}
	comp1, ok := row1[2].(*composite.Record)
	if !ok || comp1.Fields[1] != "Main St" || comp1.Fields[2] != int64(94105) {
		t.Errorf("row1 composite = %#v", row1[2])
	}

	row2 := rows[1].Values
	if row2[0] != int64(2) || row2[1] != nil {
		t.Errorf("row2 base columns = %v", row2)
	}
	comp2, ok := row2[2].(*composite.Record)
	if !ok || comp2.Fields[1] != "Oak Ave" || comp2.Fields[2] != nil {
		t.Errorf("row2 composite = %#v", row2[2])
	}
}

// TestDMLExecute_InsertOnConflictDoNothing confirms that a row whose primary
// key collides with an existing row is skipped when the statement carries
// `on conflict … do nothing`, and that RowsAffected counts only inserted rows.
func TestDMLExecute_InsertOnConflictDoNothing(t *testing.T) {
	tableData := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
		[][]any{{int64(1), "existing"}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
	dml, ws := stagedDML(provider)

	stmt := &prql.InsertStmt{
		Table:    "users",
		Columns:  []string{"id", "name"},
		Conflict: &prql.ConflictClause{DoNothing: true},
		Rows: [][]prql.Expr{
			{
				&prql.Literal{Value: int64(1), Type: prql.TypeInt},
				&prql.Literal{Value: "dup", Type: prql.TypeText},
			},
			{
				&prql.Literal{Value: int64(2), Type: prql.TypeInt},
				&prql.Literal{Value: "fresh", Type: prql.TypeText},
			},
		},
	}

	n, err := dml.Execute(stmt)
	if err != nil {
		t.Fatalf("dml.Execute: %v", err)
	}
	if n != 1 {
		t.Fatalf("affected = %d, want 1 (the conflicting row is skipped)", n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tableData.RowCount(); got != 2 {
		t.Fatalf("rows = %d, want 2", got)
	}
	rows, err := table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if rows[0].Values[1] != "existing" {
		t.Errorf("row 0 name = %v, want existing (unchanged)", rows[0].Values[1])
	}
	if rows[1].Values[0] != int64(2) || rows[1].Values[1] != "fresh" {
		t.Errorf("row 1 = %v, want {2, fresh}", rows[1].Values)
	}
}

// TestDMLExecute_InsertOnConflictDoNothingBatch confirms that a duplicate
// primary key within the same insert batch is skipped too.
func TestDMLExecute_InsertOnConflictDoNothingBatch(t *testing.T) {
	tableData := newTestTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
	dml, ws := stagedDML(provider)

	stmt := &prql.InsertStmt{
		Table:    "users",
		Columns:  []string{"id", "name"},
		Conflict: &prql.ConflictClause{DoNothing: true},
		Rows: [][]prql.Expr{
			{
				&prql.Literal{Value: int64(1), Type: prql.TypeInt},
				&prql.Literal{Value: "first", Type: prql.TypeText},
			},
			{
				&prql.Literal{Value: int64(1), Type: prql.TypeInt},
				&prql.Literal{Value: "second", Type: prql.TypeText},
			},
		},
	}

	n, err := dml.Execute(stmt)
	if err != nil {
		t.Fatalf("dml.Execute: %v", err)
	}
	if n != 1 {
		t.Fatalf("affected = %d, want 1", n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	rows, err := table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(rows) != 1 || rows[0].Values[1] != "first" {
		t.Fatalf("rows = %v, want one row named first", rows)
	}
}

// TestDMLExecute_InsertOnConflictDoUpdate confirms that a `do update` body is
// applied to the colliding existing row, with `excluded.<col>` referencing the
// proposed row and a bare reference resolving to the existing row.
func TestDMLExecute_InsertOnConflictDoUpdate(t *testing.T) {
	tests := []struct {
		name   string
		assign prql.Expr
		want   string
	}{
		{
			name:   "excluded references the proposed row",
			assign: &prql.ExcludedRef{Index: 1, Name: "excluded.name", Type: prql.TypeText},
			want:   "new",
		},
		{
			name:   "bare reference is the existing row",
			assign: &prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
			want:   "old",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tableData := newSeededTable(t,
				[]string{"id", "name"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
					{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
				},
				[][]any{{int64(1), "old"}},
			)
			provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
			dml, ws := stagedDML(provider)

			stmt := &prql.InsertStmt{
				Table:   "users",
				Columns: []string{"id", "name"},
				Conflict: &prql.ConflictClause{
					Assignments: []prql.Assignment{{Name: "name", Value: tt.assign}},
				},
				Rows: [][]prql.Expr{
					{
						&prql.Literal{Value: int64(1), Type: prql.TypeInt},
						&prql.Literal{Value: "new", Type: prql.TypeText},
					},
				},
			}

			n, err := dml.Execute(stmt)
			if err != nil {
				t.Fatalf("dml.Execute: %v", err)
			}
			if n != 1 {
				t.Fatalf("affected = %d, want 1 (the conflicting row is updated)", n)
			}
			if _, err := ws.Apply(); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if got := tableData.RowCount(); got != 1 {
				t.Fatalf("rows = %d, want 1", got)
			}
			rows, err := table.ScanAll(tableData)
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if rows[0].Values[1] != tt.want {
				t.Errorf("name = %v, want %q", rows[0].Values[1], tt.want)
			}
		})
	}
}

// TestDMLExecute_InsertOnConflictDoUpdateWhere confirms that the optional
// `where` guard on a `do update` clause gates the update: a true predicate
// applies it, a false one skips the row (no error, no update).
func TestDMLExecute_InsertOnConflictDoUpdateWhere(t *testing.T) {
	tests := []struct {
		name     string
		guard    prql.Expr
		wantName string
		wantAff  int64
	}{
		{
			name: "true guard applies the update",
			guard: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				Right: &prql.Literal{Value: "old", Type: prql.TypeText},
				Type:  prql.TypeBool,
			},
			wantName: "new",
			wantAff:  1,
		},
		{
			name: "false guard skips the update",
			guard: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				Right: &prql.Literal{Value: "nomatch", Type: prql.TypeText},
				Type:  prql.TypeBool,
			},
			wantName: "old",
			wantAff:  0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tableData := newSeededTable(t,
				[]string{"id", "name"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
					{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
				},
				[][]any{{int64(1), "old"}},
			)
			provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
			dml, ws := stagedDML(provider)

			stmt := &prql.InsertStmt{
				Table:   "users",
				Columns: []string{"id", "name"},
				Conflict: &prql.ConflictClause{
					Assignments: []prql.Assignment{
						{Name: "name", Value: &prql.ExcludedRef{Index: 1, Name: "excluded.name", Type: prql.TypeText}},
					},
					Where: tt.guard,
				},
				Rows: [][]prql.Expr{
					{
						&prql.Literal{Value: int64(1), Type: prql.TypeInt},
						&prql.Literal{Value: "new", Type: prql.TypeText},
					},
				},
			}

			n, err := dml.Execute(stmt)
			if err != nil {
				t.Fatalf("dml.Execute: %v", err)
			}
			if n != tt.wantAff {
				t.Fatalf("affected = %d, want %d", n, tt.wantAff)
			}
			if _, err := ws.Apply(); err != nil {
				t.Fatalf("apply: %v", err)
			}
			rows, err := table.ScanAll(tableData)
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if len(rows) != 1 || rows[0].Values[1] != tt.wantName {
				t.Fatalf("rows = %v, want one row named %q", rows, tt.wantName)
			}
		})
	}
}

// TestDMLExecute_InsertOnConflictDoUpdateBatch confirms that a duplicate primary
// key within the same insert batch updates the pending row in place.
func TestDMLExecute_InsertOnConflictDoUpdateBatch(t *testing.T) {
	tableData := newTestTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
	dml, ws := stagedDML(provider)

	stmt := &prql.InsertStmt{
		Table:   "users",
		Columns: []string{"id", "name"},
		Conflict: &prql.ConflictClause{
			Assignments: []prql.Assignment{
				{
					Name:  "name",
					Value: &prql.ExcludedRef{Index: 1, Name: "excluded.name", Type: prql.TypeText},
				},
			},
		},
		Rows: [][]prql.Expr{
			{
				&prql.Literal{Value: int64(1), Type: prql.TypeInt},
				&prql.Literal{Value: "first", Type: prql.TypeText},
			},
			{
				&prql.Literal{Value: int64(1), Type: prql.TypeInt},
				&prql.Literal{Value: "second", Type: prql.TypeText},
			},
		},
	}

	n, err := dml.Execute(stmt)
	if err != nil {
		t.Fatalf("dml.Execute: %v", err)
	}
	if n != 2 {
		t.Fatalf("affected = %d, want 2 (one insert, one update)", n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	rows, err := table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(rows) != 1 || rows[0].Values[1] != "second" {
		t.Fatalf("rows = %v, want one row named second", rows)
	}
}

// TestDMLExecute_InsertOnConflictUniqueIndex confirms that a conflict target on
// a unique-index column resolves the collision: `do nothing` skips the row and
// `do update` overwrites the colliding row.
func TestDMLExecute_InsertOnConflictUniqueIndex(t *testing.T) {
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}

	tableData := newTestTable(t,
		[]string{"id", "email", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}

	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	dml, ws := stagedDML(provider)
	dml.Catalog = cat

	seed := compileDML(t, provider, cat, `insert users [ { id = 1, email = "a@x", name = "old" } ]`)
	if _, err := dml.Execute(seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := ddl.Execute(compileDDL(t, cat, `create unique index idx_email on users { email }`)); err != nil {
		t.Fatalf("create index: %v", err)
	}

	// do nothing: the colliding row is skipped.
	dup := compileDML(t, provider, cat,
		`insert users [ { id = 2, email = "a@x", name = "dup" } ] on conflict email do nothing`)
	n, err := dml.Execute(dup)
	if err != nil {
		t.Fatalf("do nothing: %v", err)
	}
	if n != 0 {
		t.Fatalf("affected = %d, want 0 (skipped)", n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tableData.RowCount(); got != 1 {
		t.Fatalf("rows = %d, want 1", got)
	}

	// do update: the colliding row is overwritten.
	upd := compileDML(t, provider, cat,
		`insert users [ { id = 3, email = "a@x", name = "new" } ] on conflict email do update { name = excluded.name }`)
	n, err = dml.Execute(upd)
	if err != nil {
		t.Fatalf("do update: %v", err)
	}
	if n != 1 {
		t.Fatalf("affected = %d, want 1 (updated)", n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	rows, err := table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(rows) != 1 || rows[0].Values[2] != "new" {
		t.Fatalf("rows = %v, want one row named new", rows)
	}

	// Without a clause, the same collision violates.
	plain := compileDML(t, provider, cat, `insert users [ { id: 4, email: "a@x" } ]`)
	if _, err := dml.Execute(plain); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("expected constraint violation, got %v", err)
	}
}

// TestDMLExecute_AutoIncrement confirms that an omitted identity column is
// filled with one past the current maximum, across existing and pending rows.
func TestDMLExecute_AutoIncrement(t *testing.T) {
	tableData := newSeededTable(t,
		[]string{"id", "name"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true, IsAutoIncrement: true},
			{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
		},
		[][]any{{int64(5), "existing"}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tableData}}
	dml, ws := stagedDML(provider)

	stmt := &prql.InsertStmt{
		Table:   "users",
		Columns: []string{"name"},
		Rows: [][]prql.Expr{
			{&prql.Literal{Value: "a", Type: prql.TypeText}},
			{&prql.Literal{Value: "b", Type: prql.TypeText}},
		},
	}

	n, err := dml.Execute(stmt)
	if err != nil {
		t.Fatalf("dml.Execute: %v", err)
	}
	if n != 2 {
		t.Fatalf("affected = %d, want 2", n)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	rows, err := table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	if rows[1].Values[0] != int64(6) || rows[2].Values[0] != int64(7) {
		t.Fatalf("generated ids = %v, %v; want 6, 7", rows[1].Values[0], rows[2].Values[0])
	}

	// Mixed omitted + explicit id in one batch keeps identity values monotonic.
	stmt2 := &prql.InsertStmt{
		Table:   "users",
		Columns: []string{"id", "name"},
		Rows: [][]prql.Expr{
			{nil, &prql.Literal{Value: "c", Type: prql.TypeText}},
			{&prql.Literal{Value: int64(15), Type: prql.TypeInt}, &prql.Literal{Value: "d", Type: prql.TypeText}},
			{nil, &prql.Literal{Value: "e", Type: prql.TypeText}},
		},
	}
	if _, err := dml.Execute(stmt2); err != nil {
		t.Fatalf("dml.Execute stmt2: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply stmt2: %v", err)
	}
	rows, err = table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan stmt2: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("rows after stmt2 = %d, want 6", len(rows))
	}
	if rows[3].Values[0] != int64(8) || rows[4].Values[0] != int64(15) || rows[5].Values[0] != int64(16) {
		t.Fatalf("mixed batch ids = %v, %v, %v; want 8, 15, 16",
			rows[3].Values[0], rows[4].Values[0], rows[5].Values[0])
	}
}

// TestDMLExecute_CompositePrimaryKey confirms that a composite primary key
// collides only when every key column matches.
func TestDMLExecute_CompositePrimaryKey(t *testing.T) {
	tableData := newSeededTable(t,
		[]string{"stationuuid", "tag"},
		[]table.ColumnMeta{
			{Name: "stationuuid", TypeID: encoding.TypeVarchar, IsPrimary: true},
			{Name: "tag", TypeID: encoding.TypeVarchar, IsPrimary: true},
		},
		[][]any{{"s1", "jazz"}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"station_tags": tableData}}
	dml, ws := stagedDML(provider)

	// A row sharing only one key column is not a conflict.
	partial := &prql.InsertStmt{
		Table:   "station_tags",
		Columns: []string{"stationuuid", "tag"},
		Rows: [][]prql.Expr{
			{
				&prql.Literal{Value: "s1", Type: prql.TypeText},
				&prql.Literal{Value: "rock", Type: prql.TypeText},
			},
		},
	}
	if _, err := dml.Execute(partial); err != nil {
		t.Fatalf("partial-key insert: %v", err)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tableData.RowCount(); got != 2 {
		t.Fatalf("rows = %d, want 2", got)
	}

	// A row matching both key columns is a conflict.
	dup := &prql.InsertStmt{
		Table:   "station_tags",
		Columns: []string{"stationuuid", "tag"},
		Rows: [][]prql.Expr{
			{
				&prql.Literal{Value: "s1", Type: prql.TypeText},
				&prql.Literal{Value: "jazz", Type: prql.TypeText},
			},
		},
	}
	if _, err := dml.Execute(dup); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("full-key insert err = %v, want ErrConstraintViolation", err)
	}
}

// TestDMLExecute_UndeclaredCompositeLeafRejected confirms that if an undeclared
// composite leaf reaches the executor, it returns ErrUnknownField rather than
// silently swallowing it.
func TestDMLExecute_UndeclaredCompositeLeafRejected(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false},
	})
	if err != nil {
		t.Fatalf("AddCompositeType: %v", err)
	}

	tableData := newTestTable(t,
		[]string{"id", "location"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{
				Name:            "location",
				TypeID:          addrType.TypeID,
				IsNullable:      true,
				CompositeFields: addrType.Fields,
			},
		},
	)

	provider := &MockTableProvider{
		tables: map[string]*table.Table{"users": tableData},
	}
	dml, _ := stagedDML(provider)

	stmt := &prql.InsertStmt{
		Table:   "users",
		Columns: []string{"id", "location.bogus"},
		Rows: [][]prql.Expr{
			{
				&prql.Literal{Value: int64(1), Type: prql.TypeInt},
				&prql.Literal{Value: "nowhere", Type: prql.TypeText},
			},
		},
	}

	_, err = dml.Execute(stmt)
	if !errors.Is(err, prql.ErrUnknownField) {
		t.Fatalf("dml.Execute err = %v, want ErrUnknownField", err)
	}
}

func TestInsertOnConflictUpdate_SkipReadFastPathAndFallbacks(t *testing.T) {
	attachUniqueIndex := func(tbl *table.Table, idxName, colName string, root uint32) {
		nextID := root
		tree := index.NewTree(nextID, func() (uint32, error) {
			nextID++
			return nextID, nil
		})
		meta := table.IndexMeta{Name: idxName, Columns: []string{colName}, IsUnique: true}
		rows, err := table.ScanAll(tbl)
		if err != nil {
			t.Fatalf("ScanAll(%s): %v", idxName, err)
		}
		for _, r := range rows {
			key, ok, kerr := table.IndexKeyForRow(tbl, nil, meta, r.Values)
			if kerr != nil || !ok {
				t.Fatalf("IndexKeyForRow(%s): ok=%v err=%v", idxName, ok, kerr)
			}
			if err := tree.Insert(key, r.RowID); err != nil {
				t.Fatalf("tree.Insert(%s): %v", idxName, err)
			}
		}
		tbl.RegisterIndex(meta, tree)
	}

	readByID := func(tbl *table.Table) map[int64][]any {
		rows, err := table.ScanAll(tbl)
		if err != nil {
			t.Fatalf("ScanAll: %v", err)
		}
		out := make(map[int64][]any, len(rows))
		for _, r := range rows {
			out[r.Values[0].(int64)] = r.Values
		}
		return out
	}

	// 1. Fast path: conflict update touches only non-indexed columns from
	// excluded.*, including two rows colliding on the same committed PK (id=1)
	// in one batch where the second update wins.
	schema := []string{"id", "k", "v"}
	meta := []table.ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "k", TypeID: encoding.TypeVarchar},
		{Name: "v", TypeID: encoding.TypeInt},
	}
	tbl := newSeededTable(t, schema, meta, [][]any{
		{int64(1), "k1-old", int64(10)},
		{int64(2), "k2-old", int64(20)},
	})
	attachUniqueIndex(tbl, "pk_tbl", "id", 500)
	prov := &MockTableProvider{tables: map[string]*table.Table{"items": tbl}}

	dml, ws := stagedDML(prov)
	upserts := compileDML(t, prov, nil, `insert items [
		{ id = 1, k = "k1-first", v = 100 },
		{ id = 2, k = "k2-new", v = 200 },
		{ id = 1, k = "k1-second", v = 300 }
	] on conflict id do update { k = excluded.k, v = excluded.v }`)
	affected, err := dml.Execute(upserts)
	if err != nil {
		t.Fatalf("fast-path upsert: %v", err)
	}
	if affected != 3 {
		t.Fatalf("affected = %d, want 3", affected)
	}
	if _, err := ws.Apply(); err != nil {
		t.Fatalf("ws.Apply: %v", err)
	}
	got := readByID(tbl)
	if !slices.Equal(got[1], []any{int64(1), "k1-second", int64(300)}) {
		t.Fatalf("row 1 = %v, want [1 k1-second 300]", got[1])
	}
	if !slices.Equal(got[2], []any{int64(2), "k2-new", int64(200)}) {
		t.Fatalf("row 2 = %v, want [2 k2-new 200]", got[2])
	}

	// 2. Fallback: existing column read + where guard.
	dml2, ws2 := stagedDML(prov)
	guarded := compileDML(t, prov, nil, `insert items [
		{ id = 1, k = "ignored", v = 50 },
		{ id = 2, k = "ignored", v = 0 }
	] on conflict id do update { v = v + excluded.v } where excluded.v > 0`)
	affected2, err := dml2.Execute(guarded)
	if err != nil {
		t.Fatalf("guarded upsert: %v", err)
	}
	if affected2 != 1 {
		t.Fatalf("guarded affected = %d, want 1", affected2)
	}
	if _, err := ws2.Apply(); err != nil {
		t.Fatalf("ws2.Apply: %v", err)
	}
	got2 := readByID(tbl)
	if got2[1][2].(int64) != 350 || got2[2][2].(int64) != 200 {
		t.Fatalf("post-guarded rows = (%v, %v), want v=(350, 200)", got2[1], got2[2])
	}

	// Fallback: returning clause must force full row projection back to caller.
	dmlRet, wsRet := stagedDML(prov)
	retStmt := compileDML(t, prov, nil, `insert items [
		{ id = 1, k = "k1-ret", v = 400 }
	] on conflict id do update { k = excluded.k, v = excluded.v } returning { id, k, v }`)
	affectedRet, err := dmlRet.Execute(retStmt)
	if err != nil {
		t.Fatalf("returning upsert: %v", err)
	}
	if affectedRet != 1 || len(dmlRet.ReturningRows) != 1 ||
		!slices.Equal(dmlRet.ReturningRows[0], []any{int64(1), "k1-ret", int64(400)}) {
		t.Fatalf("ReturningRows = %v (affected=%d), want [[1 k1-ret 400]]", dmlRet.ReturningRows, affectedRet)
	}
	if _, err := wsRet.Apply(); err != nil {
		t.Fatalf("wsRet.Apply: %v", err)
	}

	// 3. Fallback: CHECK constraint must still reject invalid excluded updates.
	checkedMeta := []table.ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
		{Name: "k", TypeID: encoding.TypeVarchar},
		{Name: "v", TypeID: encoding.TypeInt, Check: "v >= 0"},
	}
	checkedTbl := newSeededTable(t, schema, checkedMeta, [][]any{{int64(1), "ok", int64(1)}})
	attachUniqueIndex(checkedTbl, "pk_checked", "id", 600)
	checkedProv := &MockTableProvider{tables: map[string]*table.Table{"items": checkedTbl}}
	dmlCheck, _ := stagedDML(checkedProv)
	badUpsert := compileDML(t, checkedProv, nil,
		`insert items [ { id = 1, k = "ok", v = -1 } ] on conflict id do update { k = excluded.k, v = excluded.v }`)
	if _, err := dmlCheck.Execute(badUpsert); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("check violation err = %v, want ErrConstraintViolation", err)
	}

	// 4. Fallback: unique target column must still reject duplicate key collisions.
	attachUniqueIndex(tbl, "uq_items_k", "k", 700)
	dmlUq, _ := stagedDML(prov)
	dupUpsert := compileDML(t, prov, nil,
		`insert items [ { id = 1, k = "k2-new", v = 99 } ] on conflict id do update { k = excluded.k, v = excluded.v }`)
	if _, err := dmlUq.Execute(dupUpsert); !errors.Is(err, table.ErrConstraintViolation) {
		t.Fatalf("unique violation err = %v, want ErrConstraintViolation", err)
	}
}
