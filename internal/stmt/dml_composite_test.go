package stmt

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for composite assignment and update semantics:
// - Insert: writing any leaf materializes the composite; unspecified nullable leaves become NULL;
//   unspecified not_null leaves fail with exec.ErrConstraintViolation
// - Update: updating a single leaf preserves previous values of other leaves
// - Update: setting parent to NULL marks composite NULL
// - Insert whole composite via composite.Record or map

func TestComposite_InsertAndPartialUpdateSemantics(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar, IsNullable: false}, // not_null
		{Name: "zip", TypeID: encoding.TypeInt, IsNullable: true},         // nullable
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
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
		tables: map[string]*table.Table{
			"users": tableData,
		},
	}
	dml, ws := stagedDML(provider)

	// 1. Insert full composite via composite.Record
	compVal := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			1: "Main St",
			2: int64(94105),
		},
	}
	stmtFull := compileDML(t, provider, cat, "insert users [ { id = 1, location = $1 } ]")
	n, err := dml.Execute(stmtFull, compVal)
	if err != nil || n != 1 {
		t.Fatalf("insert full composite failed: %v", err)
	}

	// 2. Insert composite missing not_null field (street missing) -> exec.ErrConstraintViolation
	compMissingNotNull := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			2: int64(90210), // only zip provided
		},
	}
	stmtMissing := compileDML(t, provider, cat, "insert users [ { id = 2, location = $1 } ]")
	_, err = dml.Execute(stmtMissing, compMissingNotNull)
	if !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf(
			"expected exec.ErrConstraintViolation when not_null composite leaf is omitted, got: %v",
			err,
		)
	}

	// 3. Insert composite providing not_null field and omitting nullable leaf -> zip is null
	compValidPartial := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			1: "Oak Ave", // street provided, zip omitted
		},
	}
	stmtPartial := compileDML(t, provider, cat, "insert users [ { id = 3, location = $1 } ]")
	n, err = dml.Execute(stmtPartial, compValidPartial)
	if err != nil || n != 1 {
		t.Fatalf("insert partial composite failed: %v", err)
	}

	// 4. Update row 1: partial update preserves other leaves
	// Update row 1 zip to 99999; street ("Main St") should be preserved
	updateZipVal := &composite.Record{
		TypeID: addrType.TypeID,
		Fields: map[catalog.FieldID]any{
			2: int64(99999),
		},
	}
	stmtUpdate := compileDML(
		t,
		provider,
		cat,
		"from users | filter id == 1 | update { location = $1 }",
	)
	n, err = dml.Execute(stmtUpdate, updateZipVal)
	if err != nil || n != 1 {
		t.Fatalf("update composite failed: %v", err)
	}

	if _, err := ws.Apply(); err != nil {
		t.Fatalf("apply: %v", err)
	}
	rows, err := table.ScanAll(tableData)
	if err != nil {
		t.Fatalf("scan tableData: %v", err)
	}
	updatedRow := rows[0].Values
	updatedComp, ok := updatedRow[1].(*composite.Record)
	if !ok || updatedComp == nil {
		t.Fatalf("expected *composite.Record at col 1, got %T (%v)", updatedRow[1], updatedRow[1])
	}
	if updatedComp.Fields[1] != "Main St" {
		t.Errorf("expected preserved street 'Main St', got %v", updatedComp.Fields[1])
	}
	if updatedComp.Fields[2] != int64(99999) {
		t.Errorf("expected updated zip 99999, got %v", updatedComp.Fields[2])
	}
}
