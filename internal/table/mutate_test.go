package table

import (
	"errors"
	"fmt"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/composite"
	"ghala.dev/internal/encoding"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
)

// Contract tests for row serialization of composite columns:
// - A populated composite flattens into one physical leaf per declared field,
//   in declaration order, and decodes back into an equivalent composite.Record.
// - A NULL composite serializes with a parent-null flag and NULL leaves, and
//   decodes back to a nil column value (parent-NULL, not leaf-NULL).
// - Individual NULL leaves round-trip as nil field values inside a non-null parent.
// - Enum columns serialize as EnumValue with the declaration-order index.
// - Rows whose value count does not match the column metadata fall back to
//   inferred types rather than failing.

func serializeThenDecode(t *testing.T, tbl *Table, values []any) ([]any, []bool, error) {
	t.Helper()
	payload, err := SerializeRow(tbl, values)
	if err != nil {
		return nil, nil, err
	}

	var leafTypes []encoding.TypeID
	parentCount := 0
	for _, cm := range tbl.ColumnMeta() {
		if len(cm.CompositeFields) > 0 {
			for _, f := range cm.CompositeFields {
				leafTypes = append(leafTypes, f.TypeID)
			}
			parentCount++
			continue
		}
		leafTypes = append(leafTypes, cm.TypeID)
	}
	schema := encoding.RowSchema{Columns: leafTypes, ParentCount: parentCount}
	return encoding.DecodeRow(payload, schema)
}

func TestSerializeRow_CompositeRoundTrip(t *testing.T) {
	addrType, err := catalog.NewCatalog().AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType failed: %v", err)
	}

	tbl := NewTableWithMeta(
		[]string{"id", "location"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{
				Name:            "location",
				TypeID:          addrType.TypeID,
				IsNullable:      true,
				CompositeFields: addrType.Fields,
			},
		},
	)

	fnMap := map[string]catalog.FieldID{}
	for _, f := range addrType.Fields {
		fnMap[f.Name] = f.ID
	}

	t.Run("populated composite flattens and reassembles", func(t *testing.T) {
		cv := &composite.Record{
			TypeID: addrType.TypeID,
			Fields: map[catalog.FieldID]any{
				addrType.Fields[0].ID: "Main St",
				addrType.Fields[1].ID: int64(95110),
			},
			FieldNames: fnMap,
		}
		leaves, parents, err := serializeThenDecode(t, tbl, []any{int64(1), cv})
		if err != nil {
			t.Fatalf("round trip failed: %v", err)
		}
		if len(parents) != 1 || parents[0] {
			t.Fatalf("expected non-null parent flag, got %v", parents)
		}
		// Leaves: id, street, zip — declaration order preserved.
		if leaves[0] != int64(1) || leaves[1] != "Main St" || leaves[2] != int64(95110) {
			t.Fatalf("leaf mismatch: %v", leaves)
		}
	})

	t.Run("null composite sets parent flag and null leaves", func(t *testing.T) {
		leaves, parents, err := serializeThenDecode(t, tbl, []any{int64(1), nil})
		if err != nil {
			t.Fatalf("round trip failed: %v", err)
		}
		if len(parents) != 1 || !parents[0] {
			t.Fatalf("expected null parent flag, got %v", parents)
		}
		if leaves[1] != nil || leaves[2] != nil {
			t.Fatalf("expected null leaves for null parent, got %v", leaves)
		}
	})

	t.Run("explicit null composite value sets parent flag", func(t *testing.T) {
		cv := &composite.Record{TypeID: addrType.TypeID, Null: true}
		_, parents, err := serializeThenDecode(t, tbl, []any{int64(1), cv})
		if err != nil {
			t.Fatalf("round trip failed: %v", err)
		}
		if len(parents) != 1 || !parents[0] {
			t.Fatalf("expected null parent flag for Null composite, got %v", parents)
		}
	})

	t.Run("null leaf inside non-null parent", func(t *testing.T) {
		cv := &composite.Record{
			TypeID: addrType.TypeID,
			Fields: map[catalog.FieldID]any{
				addrType.Fields[0].ID: "Main St",
				addrType.Fields[1].ID: nil,
			},
			FieldNames: fnMap,
		}
		leaves, parents, err := serializeThenDecode(t, tbl, []any{int64(1), cv})
		if err != nil {
			t.Fatalf("round trip failed: %v", err)
		}
		if parents[0] {
			t.Fatal("parent must not be null when only a leaf is null")
		}
		if leaves[1] != "Main St" || leaves[2] != nil {
			t.Fatalf("expected street kept, zip null: %v", leaves)
		}
	})
}

func TestSerializeRow_EnumAndFallback(t *testing.T) {
	cat := catalog.NewCatalog()
	priority, err := cat.AddEnumType("priority", []string{"low", "high"})
	if err != nil {
		t.Fatalf("AddEnumType failed: %v", err)
	}
	tbl := NewTableWithMeta(
		[]string{"id", "level"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{
				Name:             "level",
				TypeID:           priority.TypeID,
				EnumValues:       priority.Values(),
				EnumMemberValues: []int16{0, 1}, // positional registration declares 0..n-1
			},
		},
	)

	t.Run("enum string converts to the declared member value", func(t *testing.T) {
		payload, err := SerializeRow(tbl, []any{int64(1), "high"})
		if err != nil {
			t.Fatalf("SerializeRow failed: %v", err)
		}
		schema := encoding.RowSchema{Columns: []encoding.TypeID{encoding.TypeInt, priority.TypeID}}
		leaves, _, err := encoding.DecodeRow(payload, schema)
		if err != nil {
			t.Fatalf("DecodeRow failed: %v", err)
		}
		ev, ok := leaves[1].(encoding.EnumValue)
		if !ok {
			t.Fatalf("expected EnumValue, got %T", leaves[1])
		}
		if ev.TypeID != priority.TypeID || ev.Value != 1 {
			t.Fatalf("enum identity mismatch: %+v", ev)
		}
	})

	t.Run("column meta count mismatch falls back to inferred types", func(t *testing.T) {
		// Three values against two columns takes the inferred-type fallback path.
		payload, err := SerializeRow(tbl, []any{int64(7), "extra", true})
		if err != nil {
			t.Fatalf("SerializeRow failed: %v", err)
		}
		if len(payload) == 0 {
			t.Fatal("expected non-empty payload")
		}
	})

	t.Run("oversized row fails with ErrRowTooLarge", func(t *testing.T) {
		bigTable := NewTableWithMeta(
			[]string{"body"},
			[]ColumnMeta{{Name: "body", TypeID: encoding.TypeVarchar}},
		)
		huge := make([]byte, encoding.MaxRowSize)
		_, err := SerializeRow(bigTable, []any{string(huge)})
		if !errors.Is(err, encoding.ErrRowTooLarge) {
			t.Fatalf("expected ErrRowTooLarge, got: %v", err)
		}
	})
}

func TestInferTypeID(t *testing.T) {
	cases := []struct {
		name string
		val  any
		want encoding.TypeID
	}{
		{"int64", int64(1), encoding.TypeInt},
		{"int", int(1), encoding.TypeInt},
		{"uint64", uint64(1), encoding.TypeInt},
		{"float64", 1.5, encoding.TypeDouble},
		{"bool", true, encoding.TypeBoolean},
		{"string", "s", encoding.TypeVarchar},
		{"bytes", []byte{1}, encoding.TypeJSONB},
		{"uuid", encoding.UUID{}, encoding.TypeUUID},
		{"timestamptz", encoding.TimestampTZ{}, encoding.TypeTimestampTZ},
		{"enum", encoding.EnumValue{}, encoding.TypeEnum},
		{"unknown", struct{}{}, encoding.TypeVarchar},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inferTypeID(tc.val); got != tc.want {
				t.Fatalf("inferTypeID(%T) = %d, want %d", tc.val, got, tc.want)
			}
		})
	}
}

func TestTable_BatchSortedInsertUpdateDeleteIndexes(t *testing.T) {
	tbl := NewTableWithMeta(
		[]string{"id", "code", "tag", "title", "body"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "code", TypeID: encoding.TypeVarchar},
			{Name: "tag", TypeID: encoding.TypeVarchar, IsNullable: true},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "body", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	tbl.SetPool(newTestPool(t))
	next := uint32(11)
	alloc := func() (uint32, error) {
		id := next
		next++
		return id, nil
	}
	tbl.SetHeapAllocator(alloc)
	tbl.RegisterIndex(IndexMeta{Name: "pk", Columns: []string{"id"}, IsUnique: true}, index.NewTree(1, alloc))
	tbl.RegisterIndex(IndexMeta{Name: "uq_code", Columns: []string{"code"}, IsUnique: true}, index.NewTree(2, alloc))
	tbl.RegisterIndex(IndexMeta{Name: "idx_tag", Columns: []string{"tag"}}, index.NewTree(3, alloc))
	tbl.RegisterIndex(IndexMeta{Name: "fts", Columns: []string{"title", "body"}, IsText: true}, index.NewTree(4, alloc))

	cat := catalog.NewCatalog()

	// 1. Bulk insert >= batchSortThreshold into fresh-empty trees (reverse PK order).
	const total = 120
	rows := make([][]any, total)
	for i := range total {
		id := total - i
		var tag any = fmt.Sprintf("tag_%d", id%5)
		if id%7 == 0 {
			tag = nil
		}
		rows[i] = []any{
			int64(id),
			fmt.Sprintf("C%04d", id),
			tag,
			fmt.Sprintf("Track %03d", id),
			"ambient soundscape",
		}
	}
	rowIDs, _, _, err := tbl.InsertRows(rows, cat)
	if err != nil {
		t.Fatalf("bulk InsertRows #1: %v", err)
	}
	if err := tbl.VerifyIndexes(cat); err != nil {
		t.Fatalf("VerifyIndexes after bulk insert #1: %v", err)
	}

	// 2. Second bulk insert into populated trees.
	more := make([][]any, 40)
	for i := range more {
		id := total + 40 - i
		more[i] = []any{
			int64(id),
			fmt.Sprintf("C%04d", id),
			"extra",
			fmt.Sprintf("Extra %03d", id),
			"live session",
		}
	}
	moreIDs, _, _, err := tbl.InsertRows(more, cat)
	if err != nil {
		t.Fatalf("bulk InsertRows #2: %v", err)
	}
	if err := tbl.VerifyIndexes(cat); err != nil {
		t.Fatalf("VerifyIndexes after bulk insert #2: %v", err)
	}

	// 3. Unique constraint violation mid-batch must leave trees untouched.
	badBatch := make([][]any, 20)
	for i := range badBatch {
		badBatch[i] = []any{int64(1000 + i), fmt.Sprintf("BAD%03d", i), "x", "bad", "row"}
	}
	badBatch[15][1] = "C0001"
	if _, _, _, err := tbl.InsertRows(badBatch, cat); !errors.Is(err, ErrConstraintViolation) {
		t.Fatalf("expected ErrConstraintViolation, got %v", err)
	}
	if err := tbl.VerifyIndexes(cat); err != nil {
		t.Fatalf("VerifyIndexes after rejected insert: %v", err)
	}

	// 4. Bulk update >= batchSortThreshold across unique, non-unique, and text cols.
	cells := make([]CellUpdate, 0, 120)
	for i := range 40 {
		cells = append(cells,
			CellUpdate{RowID: rowIDs[i], ColIdx: 1, NewVal: fmt.Sprintf("U%04d", i)},
			CellUpdate{RowID: rowIDs[i], ColIdx: 2, NewVal: fmt.Sprintf("tag_u_%d", i%3)},
			CellUpdate{RowID: rowIDs[i], ColIdx: 3, NewVal: fmt.Sprintf("Updated %03d", i)},
		)
	}
	if _, _, err := tbl.UpdateRows(cells, cat); err != nil {
		t.Fatalf("bulk UpdateRows: %v", err)
	}
	if err := tbl.VerifyIndexes(cat); err != nil {
		t.Fatalf("VerifyIndexes after bulk update: %v", err)
	}

	// 5. Bulk delete >= batchSortThreshold.
	delIDs := make([]page.RowID, 0, 50)
	delIDs = append(delIDs, moreIDs[:30]...)
	delIDs = append(delIDs, rowIDs[:20]...)
	if _, _, err := tbl.DeleteRows(delIDs, cat); err != nil {
		t.Fatalf("bulk DeleteRows: %v", err)
	}
	if err := tbl.VerifyIndexes(cat); err != nil {
		t.Fatalf("VerifyIndexes after bulk delete: %v", err)
	}
}
