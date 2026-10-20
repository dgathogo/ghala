package stmt

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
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
