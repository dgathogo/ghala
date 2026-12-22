package exec

import (
	"errors"
	"testing"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/record"
)

func TestSortHelpers_WideningAndMigration(t *testing.T) {
	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	defer func() {
		if used := mem.Used(); used != 0 {
			t.Fatalf("mem leak: used=%d", used)
		}
	}()

	intCol := eval.ColumnType{Type: record.TypeInt}
	floatCol := eval.ColumnType{Type: record.TypeFloat}
	textCol := eval.ColumnType{Type: record.TypeText}

	srcCh, err := eval.NewChunk([]eval.ColumnType{intCol}, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer srcCh.Close()
	if err := srcCh.AppendRow([]record.Value{record.IntValue(42)}); err != nil {
		t.Fatal(err)
	}
	if err := srcCh.AppendRow([]record.Value{record.NullValue()}); err != nil {
		t.Fatal(err)
	}

	// copyWidenedOrNullColumn: int -> float with null preservation.
	dstVec, err := eval.NewVector(floatCol, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer dstVec.Close()
	if err := copyWidenedOrNullColumn(srcCh, srcCh.Cols[0], dstVec, floatCol, srcCh.LogicalLen()); err != nil {
		t.Fatalf("copyWidenedOrNullColumn int->float: %v", err)
	}
	if dstVec.Len() != 2 {
		t.Fatalf("dstVec.Len() = %d, want 2", dstVec.Len())
	}
	if v := dstVec.GetValue(0); v.Type() != record.TypeFloat || v.Float64() != 42.0 {
		t.Fatalf("widened row 0 = %+v, want 42.0", v)
	}
	if !dstVec.IsNull(1) {
		t.Fatal("widened row 1 should be null")
	}

	// Non-identity selection vector reverses logical row order [1, 0].
	if err := srcCh.SetSelection([]uint32{1, 0}); err != nil {
		t.Fatal(err)
	}
	selVec, err := eval.NewVector(floatCol, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer selVec.Close()
	if err := copyWidenedOrNullColumn(srcCh, srcCh.Cols[0], selVec, floatCol, srcCh.LogicalLen()); err != nil {
		t.Fatalf("copyWidenedOrNullColumn with selection: %v", err)
	}
	if selVec.Len() != 2 || !selVec.IsNull(0) ||
		selVec.GetValue(1).Type() != record.TypeFloat || selVec.GetValue(1).Float64() != 42.0 {
		t.Fatalf("selected widened vec unexpected: len=%d r0=%v r1=%v",
			selVec.Len(), selVec.GetValue(0), selVec.GetValue(1))
	}
	srcCh.Sel = srcCh.Sel[:0]
	srcCh.HasSel = false

	// copyWidenedOrNullColumn: incompatible target type returns ErrTypeMismatch.
	badDst, err := eval.NewVector(textCol, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer badDst.Close()
	if err := copyWidenedOrNullColumn(
		srcCh,
		srcCh.Cols[0],
		badDst,
		textCol,
		srcCh.LogicalLen(),
	); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("incompatible widening err = %v, want ErrTypeMismatch", err)
	}

	// populateMigratedSortVec: int -> float and all-null int -> text.
	migFloat, err := eval.NewVector(floatCol, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer migFloat.Close()
	if err := populateMigratedSortVec(srcCh.Cols[0], migFloat, 2, intCol, floatCol); err != nil {
		t.Fatalf("populateMigratedSortVec int->float: %v", err)
	}
	if migFloat.Len() != 2 || migFloat.GetValue(0).Type() != record.TypeFloat ||
		migFloat.GetValue(0).Float64() != 42.0 || !migFloat.IsNull(1) {
		t.Fatalf("migrated float vec unexpected: len=%d r0=%v r1=%v",
			migFloat.Len(), migFloat.GetValue(0), migFloat.IsNull(1))
	}

	nullSrc, err := eval.NewVector(intCol, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer nullSrc.Close()
	if err := nullSrc.AppendNull(); err != nil {
		t.Fatal(err)
	}
	if err := nullSrc.AppendNull(); err != nil {
		t.Fatal(err)
	}
	migText, err := eval.NewVector(textCol, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer migText.Close()
	if err := populateMigratedSortVec(nullSrc, migText, 2, intCol, textCol); err != nil {
		t.Fatalf("populateMigratedSortVec null->text: %v", err)
	}
	if migText.Len() != 2 || !migText.IsNull(0) || !migText.IsNull(1) {
		t.Fatalf("expected 2 migrated null rows, got len=%d r0=%v r1=%v",
			migText.Len(), migText.IsNull(0), migText.IsNull(1))
	}
}
