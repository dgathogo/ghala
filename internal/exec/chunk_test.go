package exec_test

import (
	"errors"
	"math"
	"testing"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/record"
)

func TestChunkVector_All12TypesAndNestedStruct(t *testing.T) {
	colTypes := []exec.ColumnType{
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeBlob, Nullable: true},
		{Type: record.TypeDate, Nullable: true},
		{Type: record.TypeTime, Nullable: true},
		{Type: record.TypeTimestamp, Nullable: true},
		{Type: record.TypeUUID, Nullable: true},
		{Type: record.TypeEnum, Nullable: true, EnumID: 7},
		{Type: record.TypeJSON, Nullable: true},
		{
			Type:     record.TypeStruct,
			Nullable: true,
			StructFields: []exec.ColumnType{
				{Type: record.TypeInt, Nullable: true},
				{Type: record.TypeText, Nullable: true},
			},
		},
	}

	tm, _ := record.TimeValue(123456789)
	ts, _ := record.TimestampValue(1700000000, 987654321)
	js, _ := record.JSONTextValue([]byte(`{"k":[1,true,"hi"]}`))
	u := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	row0 := []record.Value{
		record.BoolValue(true),
		record.IntValue(1<<53 + 1),
		record.FloatValue(math.Copysign(0, -1)),
		record.TextValue("hello ghala"),
		record.BlobValue([]byte{0x00, 0xFF, 0x42}),
		record.DateValue(19500),
		tm,
		ts,
		record.UUIDValue(u),
		record.EnumValue(42),
		js,
		record.StructValue([]record.Value{record.IntValue(99), record.TextValue("nested")}),
	}
	row1 := make([]record.Value, len(colTypes))
	for i := range row1 {
		row1[i] = record.NullValue()
	}
	row2 := []record.Value{
		record.BoolValue(false),
		record.IntValue(-7),
		record.FloatValue(math.NaN()),
		record.TextValue(""),
		record.BlobValue(nil),
		record.DateValue(-10),
		tm,
		ts,
		record.UUIDValue(u),
		record.EnumValue(-3),
		js,
		record.StructValue([]record.Value{record.NullValue(), record.TextValue("partial")}),
	}

	chunk, err := exec.NewChunk(colTypes, 2, nil)
	if err != nil {
		t.Fatalf("NewChunk err: %v", err)
	}
	for _, r := range [][]record.Value{row0, row1, row2} {
		if err := chunk.AppendRow(r); err != nil {
			t.Fatalf("AppendRow err: %v", err)
		}
	}
	if chunk.Len != 3 || chunk.LogicalLen() != 3 {
		t.Fatalf("Len/LogicalLen = %d/%d, want 3/3", chunk.Len, chunk.LogicalLen())
	}

	got := make([]record.Value, len(colTypes))
	for rowIdx, wantRow := range [][]record.Value{row0, row1, row2} {
		if err := chunk.GetRow(rowIdx, got); err != nil {
			t.Fatalf("GetRow(%d) err: %v", rowIdx, err)
		}
		for colIdx := range wantRow {
			assertValueEqual(t, rowIdx, colIdx, got[colIdx], wantRow[colIdx])
		}
	}

	// Verify SetValue updates fixed, variable-length, and struct columns cleanly.
	if err := chunk.Cols[0].SetValue(0, record.BoolValue(false)); err != nil {
		t.Fatalf("SetValue bool err: %v", err)
	}
	if err := chunk.Cols[1].SetValue(0, record.IntValue(777)); err != nil {
		t.Fatalf("SetValue int err: %v", err)
	}
	if err := chunk.Cols[2].SetValue(0, record.FloatValue(3.5)); err != nil {
		t.Fatalf("SetValue float err: %v", err)
	}
	if err := chunk.Cols[3].SetValue(0, record.TextValue("updated text")); err != nil {
		t.Fatalf("SetValue text err: %v", err)
	}
	if err := chunk.Cols[3].SetValue(0, record.TextValue("short")); err != nil {
		t.Fatalf("SetValue text shrink err: %v", err)
	}
	if v := chunk.Cols[3].GetValue(0); v.Text() != "short" {
		t.Fatalf("SetValue text = %q, want %q", v.Text(), "short")
	}
	if err := chunk.Cols[5].SetValue(0, record.DateValue(100)); err != nil {
		t.Fatalf("SetValue date err: %v", err)
	}
	if err := chunk.Cols[6].SetValue(0, tm); err != nil {
		t.Fatalf("SetValue time err: %v", err)
	}
	if err := chunk.Cols[7].SetValue(0, ts); err != nil {
		t.Fatalf("SetValue ts err: %v", err)
	}
	if err := chunk.Cols[8].SetValue(0, record.UUIDValue(u)); err != nil {
		t.Fatalf("SetValue uuid err: %v", err)
	}
	if err := chunk.Cols[9].SetValue(0, record.EnumValue(9)); err != nil {
		t.Fatalf("SetValue enum err: %v", err)
	}
	if err := chunk.Cols[11].SetValue(
		0,
		record.StructValue([]record.Value{record.IntValue(12), record.TextValue("s2")}),
	); err != nil {
		t.Fatalf("SetValue struct err: %v", err)
	}
	if err := chunk.Cols[11].SetValue(1, record.NullValue()); err != nil {
		t.Fatalf("SetValue struct null err: %v", err)
	}
	if err := chunk.Cols[4].SetValue(0, record.BlobValue([]byte{0xAB, 0xCD})); err != nil {
		t.Fatalf("SetValue blob err: %v", err)
	}
	vStandalone, err := exec.NewVector(exec.ColumnType{Type: record.TypeInt, Nullable: true}, 4, nil)
	if err != nil {
		t.Fatalf("NewVector err: %v", err)
	}
	if err := vStandalone.AppendNull(); err != nil {
		t.Fatalf("AppendNull err: %v", err)
	}
	if !vStandalone.IsNull(0) {
		t.Fatal("expected IsNull(0) == true after AppendNull")
	}
	vMem, err := exec.NewVector(exec.ColumnType{Type: record.TypeText}, 2, exec.NewMemoryAccount(128, nil))
	if err != nil {
		t.Fatalf("NewVector err: %v", err)
	}
	vMem.Close()
	if err := chunk.CompactInto(nil); err == nil {
		t.Fatal("expected error for CompactInto(nil)")
	}
	if err := chunk.CompactInto(chunk); !errors.Is(err, exec.ErrInvalidArgument) {
		t.Fatalf("CompactInto(self) = %v, want ErrInvalidArgument", err)
	}

	// Fast typed accessors and error paths.
	if chunk.Cols[0].Bools()[0] != false || chunk.Cols[1].Ints()[0] != 777 || chunk.Cols[2].Floats()[0] != 3.5 ||
		chunk.Cols[7].Nanos()[0] != 987654321 {
		t.Fatalf("typed slice accessor mismatch")
	}
	if string(chunk.Cols[3].BytesAt(0)) != "short" || len(chunk.Cols[8].BytesAt(0)) != 16 {
		t.Fatalf("BytesAt mismatch")
	}
	if chunk.Cols[1].Type() != record.TypeInt || chunk.Cols[1].Cap() < 3 ||
		chunk.Cols[1].ColumnType().Type != record.TypeInt {
		t.Fatalf("Vector metadata mismatch")
	}
	if err := chunk.Cols[1].SetValue(99, record.IntValue(1)); !errors.Is(err, exec.ErrRowOutOfBounds) {
		t.Fatalf("SetValue OOB = %v, want ErrRowOutOfBounds", err)
	}
	if err := chunk.Cols[1].AppendValue(record.TextValue("bad")); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("AppendValue type mismatch = %v, want ErrTypeMismatch", err)
	}

	// Selection vector filtering and CompactInto.
	if err := chunk.SetSelection([]uint32{2, 0}); err != nil {
		t.Fatalf("SetSelection err: %v", err)
	}
	if chunk.LogicalLen() != 2 || chunk.RowIndex(0) != 2 || chunk.RowIndex(1) != 0 {
		t.Fatalf("unexpected selection mapping")
	}
	if err := chunk.SetSelection([]uint32{99}); !errors.Is(err, exec.ErrRowOutOfBounds) {
		t.Fatalf("SetSelection OOB = %v, want ErrRowOutOfBounds", err)
	}
	compacted, err := exec.NewChunk(colTypes, chunk.LogicalLen(), nil)
	if err != nil {
		t.Fatalf("NewChunk compacted err: %v", err)
	}
	if err := chunk.CompactInto(compacted); err != nil {
		t.Fatalf("CompactInto err: %v", err)
	}
	if compacted.Len != 2 || compacted.HasSel {
		t.Fatalf("compacted Len=%d HasSel=%v, want 2/false", compacted.Len, compacted.HasSel)
	}
	if err := compacted.GetRow(0, got); err != nil {
		t.Fatalf("compacted.GetRow(0) err: %v", err)
	}
	assertValueEqual(t, 0, 1, got[1], row2[1])
}

func TestChunk_ResetZeroAllocsAndCompactInto(t *testing.T) {
	colTypes := []exec.ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{
			Type:     record.TypeStruct,
			Nullable: true,
			StructFields: []exec.ColumnType{
				{Type: record.TypeFloat, Nullable: true},
				{Type: record.TypeBlob, Nullable: true},
			},
		},
	}

	src, err := exec.NewChunk(colTypes, 16, nil)
	if err != nil {
		t.Fatalf("NewChunk src err: %v", err)
	}
	dst, err := exec.NewChunk(colTypes, 16, nil)
	if err != nil {
		t.Fatalf("NewChunk dst err: %v", err)
	}
	row := []record.Value{
		record.IntValue(10),
		record.TextValue("abcdef"),
		record.StructValue([]record.Value{record.FloatValue(1.25), record.BlobValue([]byte{1, 2, 3})}),
	}
	for range 8 {
		if err := src.AppendRow(row); err != nil {
			t.Fatalf("AppendRow err: %v", err)
		}
	}
	src.Sel = append(src.Sel[:0], 1, 3, 5, 7)
	src.HasSel = true
	if err := src.CompactInto(dst); err != nil {
		t.Fatalf("CompactInto warmup err: %v", err)
	}

	resetAllocs := testing.AllocsPerRun(50, func() {
		dst.Reset()
	})
	if resetAllocs != 0 {
		t.Fatalf("Reset() allocated %.2f times, want 0", resetAllocs)
	}

	compactAllocs := testing.AllocsPerRun(50, func() {
		if err := src.CompactInto(dst); err != nil {
			t.Fatalf("CompactInto err: %v", err)
		}
	})
	if compactAllocs != 0 {
		t.Fatalf("CompactInto() allocated %.2f times, want 0", compactAllocs)
	}
}

func TestChunk_WorkMemAccounting(t *testing.T) {
	colTypes := []exec.ColumnType{
		{Type: record.TypeInt},
		{Type: record.TypeText},
	}
	mem := exec.NewMemoryAccount(512, nil)

	chunk, err := exec.NewChunk(colTypes, 4, mem)
	if err != nil {
		t.Fatalf("NewChunk err: %v", err)
	}
	if mem.Used() <= 0 || mem.Used() != chunk.EstimatedBytes() {
		t.Fatalf("mem.Used()=%d chunk.EstimatedBytes()=%d", mem.Used(), chunk.EstimatedBytes())
	}

	// Growing past 512 bytes must return ErrMemoryLimitExceeded cleanly.
	bigText := record.TextValue(string(make([]byte, 1024)))
	if err := chunk.AppendRow(
		[]record.Value{record.IntValue(1), bigText},
	); !errors.Is(
		err,
		exec.ErrMemoryLimitExceeded,
	) {
		t.Fatalf("AppendRow huge text = %v, want ErrMemoryLimitExceeded", err)
	}
	if chunk.Len != 0 || chunk.Cols[0].Len() != 0 || chunk.Cols[1].Len() != 0 {
		t.Fatalf(
			"partial row leaked after ErrMemoryLimitExceeded: chunk.Len=%d cols=(%d,%d)",
			chunk.Len,
			chunk.Cols[0].Len(),
			chunk.Cols[1].Len(),
		)
	}

	chunk.Close()
	if mem.Used() != 0 {
		t.Fatalf("mem.Used() = %d after Close, want 0", mem.Used())
	}

	// Nested TypeStruct accounted under WorkMem must also roll back cleanly on limit overflow.
	structSchema, err := record.NewSchema([]record.ColumnSpec{
		{Name: "id", Type: record.TypeInt, Nullable: false},
		{Name: "meta", Type: record.TypeStruct, Nullable: true, StructSchema: mustSubSchema(t)},
	})
	if err != nil {
		t.Fatalf("NewSchema err: %v", err)
	}
	structTypes := exec.ColumnTypesFromSchema(structSchema)
	memStruct := exec.NewMemoryAccount(600, nil)
	sc, err := exec.NewChunk(structTypes, 2, memStruct)
	if err != nil {
		t.Fatalf("NewChunk(struct) err: %v", err)
	}
	bigStruct := record.StructValue([]record.Value{record.IntValue(7), record.TextValue(string(make([]byte, 1024)))})
	if err := sc.AppendRow(
		[]record.Value{record.IntValue(1), bigStruct},
	); !errors.Is(
		err,
		exec.ErrMemoryLimitExceeded,
	) {
		t.Fatalf("AppendRow huge struct = %v, want ErrMemoryLimitExceeded", err)
	}
	if sc.Len != 0 || sc.Cols[0].Len() != 0 || sc.Cols[1].Len() != 0 || sc.Cols[1].Child(0).Len() != 0 {
		t.Fatalf("struct partial row leaked after ErrMemoryLimitExceeded")
	}
	if memStruct.Used() != sc.EstimatedBytes() {
		t.Fatalf("memStruct.Used()=%d != sc.EstimatedBytes()=%d", memStruct.Used(), sc.EstimatedBytes())
	}
	sc.Close()
	if memStruct.Used() != 0 {
		t.Fatalf("memStruct.Used()=%d after Close, want 0", memStruct.Used())
	}
}

func mustSubSchema(t *testing.T) *record.Schema {
	t.Helper()
	s, err := record.NewSchema([]record.ColumnSpec{
		{Name: "k", Type: record.TypeInt, Nullable: true},
		{Name: "v", Type: record.TypeText, Nullable: true},
	})
	if err != nil {
		t.Fatalf("NewSchema sub err: %v", err)
	}
	return s
}

func TestVector_ResetAppendNullNoLeak(t *testing.T) {
	mem := exec.NewMemoryAccount(128, nil)
	v, err := exec.NewVector(exec.ColumnType{Type: record.TypeInt, Nullable: true}, 4, mem)
	if err != nil {
		t.Fatalf("NewVector err: %v", err)
	}
	defer v.Close()

	if err := v.AppendNull(); err != nil {
		t.Fatalf("warmup AppendNull err: %v", err)
	}
	peakAfterWarmup := mem.Peak()
	usedAfterWarmup := mem.Used()

	for i := range 100 {
		v.Reset()
		if err := v.AppendNull(); err != nil {
			t.Fatalf("iter %d AppendNull err: %v (peak=%d limit=%d)", i, err, mem.Peak(), mem.Limit())
		}
	}
	if mem.Used() != usedAfterWarmup || mem.Peak() != peakAfterWarmup {
		t.Fatalf(
			"Reset+AppendNull leaked memory: used=%d (want %d) peak=%d (want %d)",
			mem.Used(),
			usedAfterWarmup,
			mem.Peak(),
			peakAfterWarmup,
		)
	}

	allocs := testing.AllocsPerRun(50, func() {
		v.Reset()
		if err := v.AppendNull(); err != nil {
			t.Fatalf("AppendNull err: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("Reset+AppendNull allocated %.2f times, want 0", allocs)
	}
}

func TestChunk_NestedStructRollbackAndLifecycle(t *testing.T) {
	innerType := exec.ColumnType{
		Type:     record.TypeStruct,
		Nullable: true,
		StructFields: []exec.ColumnType{
			{Type: record.TypeInt, Nullable: true},
			{Type: record.TypeText, Nullable: true},
		},
	}
	outerTypes := []exec.ColumnType{
		{Type: record.TypeInt, Nullable: false},
		{
			Type:     record.TypeStruct,
			Nullable: true,
			StructFields: []exec.ColumnType{
				{Type: record.TypeText, Nullable: true},
				innerType,
			},
		},
	}

	c, err := exec.NewChunk(outerTypes, 4, nil)
	if err != nil {
		t.Fatalf("NewChunk outer err: %v", err)
	}
	row := []record.Value{
		record.IntValue(1),
		record.StructValue([]record.Value{
			record.TextValue("outer"),
			record.StructValue([]record.Value{record.IntValue(42), record.TextValue("deep")}),
		}),
	}
	if err := c.AppendRow(row); err != nil {
		t.Fatalf("AppendRow 2-level struct err: %v", err)
	}
	got := make([]record.Value, 2)
	if err := c.GetRow(0, got); err != nil {
		t.Fatalf("GetRow err: %v", err)
	}
	assertValueEqual(t, 0, 1, got[1], row[1])

	// AppendRow rollback on ErrTypeMismatch in second column must keep col 0 intact.
	badRow := []record.Value{record.IntValue(2), record.IntValue(999)}
	if err := c.AppendRow(badRow); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("AppendRow mismatch = %v, want ErrTypeMismatch", err)
	}
	if c.Len != 1 || c.Cols[0].Len() != 1 || c.Cols[1].Len() != 1 {
		t.Fatalf("AppendRow mismatch partial append: len=%d cols=(%d,%d)", c.Len, c.Cols[0].Len(), c.Cols[1].Len())
	}

	// CompactInto OOM rollback and double Close safety.
	mem := exec.NewMemoryAccount(180, nil)
	dst, err := exec.NewChunk([]exec.ColumnType{{Type: record.TypeInt}, {Type: record.TypeText}}, 2, mem)
	if err != nil {
		t.Fatalf("NewChunk err: %v", err)
	}
	src, err := exec.NewChunk([]exec.ColumnType{{Type: record.TypeInt}, {Type: record.TypeText}}, 2, nil)
	if err != nil {
		t.Fatalf("NewChunk src err: %v", err)
	}
	_ = src.AppendRow([]record.Value{record.IntValue(1), record.TextValue(string(make([]byte, 512)))})
	if err := src.CompactInto(dst); !errors.Is(err, exec.ErrMemoryLimitExceeded) {
		t.Fatalf("CompactInto OOM = %v, want ErrMemoryLimitExceeded", err)
	}
	if dst.Len != 0 || dst.Cols[0].Len() != 0 || dst.Cols[1].Len() != 0 {
		t.Fatalf("CompactInto OOM leaked partial rows")
	}
	dst.Close()
	dst.Close()
	if mem.Used() != 0 {
		t.Fatalf("mem.Used() = %d after double Close, want 0", mem.Used())
	}

	// Atomic setStructValue rollback on child memory failure.
	memS := exec.NewMemoryAccount(260, nil)
	sv, err := exec.NewVector(innerType, 2, memS)
	if err != nil {
		t.Fatalf("NewVector(struct) err: %v", err)
	}
	defer sv.Close()
	orig := record.StructValue([]record.Value{record.IntValue(7), record.TextValue("ok")})
	if err := sv.AppendValue(orig); err != nil {
		t.Fatalf("AppendValue err: %v", err)
	}
	tooBig := record.StructValue([]record.Value{record.IntValue(99), record.TextValue(string(make([]byte, 512)))})
	if err := sv.SetValue(0, tooBig); !errors.Is(err, exec.ErrMemoryLimitExceeded) {
		t.Fatalf("SetValue OOM = %v, want ErrMemoryLimitExceeded", err)
	}
	if got0 := sv.GetValue(0); got0.StructFields()[0].Int64() != 7 || got0.StructFields()[1].Text() != "ok" {
		t.Fatalf("setStructValue partially mutated row 0 on error: %+v", got0)
	}
}

func assertValueEqual(t *testing.T, rowIdx, colIdx int, got, want record.Value) {
	t.Helper()
	if got.IsNull() != want.IsNull() || got.Type() != want.Type() {
		t.Fatalf(
			"row %d col %d type/null mismatch: got (%v, null=%v), want (%v, null=%v)",
			rowIdx,
			colIdx,
			got.Type(),
			got.IsNull(),
			want.Type(),
			want.IsNull(),
		)
	}
	if want.IsNull() {
		return
	}
	switch want.Type() {
	case record.TypeBool:
		if got.Bool() != want.Bool() {
			t.Fatalf("row %d col %d bool = %v, want %v", rowIdx, colIdx, got.Bool(), want.Bool())
		}
	case record.TypeInt:
		if got.Int64() != want.Int64() {
			t.Fatalf("row %d col %d int = %d, want %d", rowIdx, colIdx, got.Int64(), want.Int64())
		}
	case record.TypeFloat:
		if math.Float64bits(got.Float64()) != math.Float64bits(want.Float64()) {
			t.Fatalf(
				"row %d col %d float bits = %#x, want %#x",
				rowIdx,
				colIdx,
				math.Float64bits(got.Float64()),
				math.Float64bits(want.Float64()),
			)
		}
	case record.TypeText:
		if got.Text() != want.Text() {
			t.Fatalf("row %d col %d text = %q, want %q", rowIdx, colIdx, got.Text(), want.Text())
		}
	case record.TypeBlob, record.TypeJSON:
		gb, wb := got.Bytes(), want.Bytes()
		if string(gb) != string(wb) {
			t.Fatalf("row %d col %d bytes = %x, want %x", rowIdx, colIdx, gb, wb)
		}
	case record.TypeDate:
		if got.DateDays() != want.DateDays() {
			t.Fatalf("row %d col %d date = %d, want %d", rowIdx, colIdx, got.DateDays(), want.DateDays())
		}
	case record.TypeTime:
		if got.TimeNanos() != want.TimeNanos() {
			t.Fatalf("row %d col %d time = %d, want %d", rowIdx, colIdx, got.TimeNanos(), want.TimeNanos())
		}
	case record.TypeTimestamp:
		gs, gn := got.Timestamp()
		ws, wn := want.Timestamp()
		if gs != ws || gn != wn {
			t.Fatalf("row %d col %d ts = (%d,%d), want (%d,%d)", rowIdx, colIdx, gs, gn, ws, wn)
		}
	case record.TypeUUID:
		if got.UUID() != want.UUID() {
			t.Fatalf("row %d col %d uuid = %x, want %x", rowIdx, colIdx, got.UUID(), want.UUID())
		}
	case record.TypeEnum:
		if got.Enum() != want.Enum() {
			t.Fatalf("row %d col %d enum = %d, want %d", rowIdx, colIdx, got.Enum(), want.Enum())
		}
	case record.TypeStruct:
		gf, wf := got.StructFields(), want.StructFields()
		if len(gf) != len(wf) {
			t.Fatalf("row %d col %d struct len = %d, want %d", rowIdx, colIdx, len(gf), len(wf))
		}
		for i := range wf {
			assertValueEqual(t, rowIdx, colIdx, gf[i], wf[i])
		}
	}
}
