package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
)

func tornBytes(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func mustSchema(t *testing.T, cols []ColumnSpec) *Schema {
	t.Helper()
	s, err := NewSchema(cols)
	if err != nil {
		t.Fatalf("NewSchema failed: %v", err)
	}
	return s
}

func TestAllTypesRoundTripAndCompactEncodings(t *testing.T) {
	structSchema := mustSchema(t, []ColumnSpec{
		{Name: "zip", Type: TypeInt, Nullable: false},
		{Name: "city", Type: TypeText, Nullable: true},
	})

	schema := mustSchema(t, []ColumnSpec{
		{Name: "c_null", Type: TypeNull + 1 /* dummy replaced below */, Nullable: true},
	})
	_ = schema

	// Build a schema covering all 12 storable column types plus NULL handling.
	fullSchema := mustSchema(t, []ColumnSpec{
		{Name: "nullable_int", Type: TypeInt, Nullable: true},
		{Name: "b_false", Type: TypeBool, Nullable: false},
		{Name: "b_true", Type: TypeBool, Nullable: false},
		{Name: "i_zero", Type: TypeInt, Nullable: false},
		{Name: "i_1b", Type: TypeInt, Nullable: false},
		{Name: "i_2b", Type: TypeInt, Nullable: false},
		{Name: "i_4b", Type: TypeInt, Nullable: false},
		{Name: "i_8b", Type: TypeInt, Nullable: false},
		{Name: "f_neg_zero", Type: TypeFloat, Nullable: false},
		{Name: "f_nan", Type: TypeFloat, Nullable: false},
		{Name: "f_normal", Type: TypeFloat, Nullable: false},
		{Name: "txt", Type: TypeText, Nullable: false},
		{Name: "raw", Type: TypeBlob, Nullable: false},
		{Name: "d_zero", Type: TypeDate, Nullable: false},
		{Name: "d_pos", Type: TypeDate, Nullable: false},
		{Name: "t_zero", Type: TypeTime, Nullable: false},
		{Name: "t_max", Type: TypeTime, Nullable: false},
		{Name: "ts", Type: TypeTimestamp, Nullable: false},
		{Name: "id", Type: TypeUUID, Nullable: false},
		{Name: "status", Type: TypeEnum, Nullable: false, EnumID: 7},
		{Name: "doc", Type: TypeJSON, Nullable: false},
		{Name: "addr", Type: TypeStruct, Nullable: false, StructSchema: structSchema},
	})

	tMaxVal, err := TimeValue(MaxTimeNanos - 1)
	if err != nil {
		t.Fatalf("TimeValue max failed: %v", err)
	}
	tsVal, err := ParseTimestamp("2026-12-09T07:40:03.123456789+02:30")
	if err != nil {
		t.Fatalf("ParseTimestamp failed: %v", err)
	}
	jsonVal, err := JSONTextValue([]byte(`{"a":1,"b":[true,false,null,"hi",1.5,9223372036854775807]}`))
	if err != nil {
		t.Fatalf("JSONTextValue failed: %v", err)
	}
	uuidVal := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	vals := []Value{
		NullValue(),
		BoolValue(false),
		BoolValue(true),
		IntValue(0),
		IntValue(-128),
		IntValue(32767),
		IntValue(-2147483648),
		IntValue(math.MaxInt64),
		FloatValue(math.Copysign(0, -1)),
		FloatValue(math.Float64frombits(0x7ff0000000000001)), // signaling NaN
		FloatValue(3.141592653589793),
		TextValue("hello\x00world 🌍"),
		BlobValue([]byte{0x00, 0xfe, 0xff, 0x01}),
		DateValue(0),
		DateValue(20432),
		mustTime(t, 0),
		tMaxVal,
		tsVal,
		UUIDValue(uuidVal),
		EnumValue(-32768),
		jsonVal,
		StructValue([]Value{IntValue(94107), TextValue("SF")}),
	}

	raw, err := EncodeRow(nil, fullSchema, vals)
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}

	// Verify compact payload lengths directly via ProjectColumn.
	expectLens := map[int]int{
		0:  0, // NULL
		1:  0, // Bool false
		2:  1, // Bool true
		3:  0, // Int 0
		4:  1, // Int -128
		5:  2, // Int 32767
		6:  4, // Int -2147483648
		7:  8, // Int MaxInt64
		8:  8, // Float -0.0 canonicalized
		9:  8, // Float NaN canonicalized
		13: 0, // Date 0
		14: 4, // Date 20432
		15: 0, // Time 0
		17: 12,
		18: 16,
		19: 2,
	}
	for idx, wantLen := range expectLens {
		cell, err := ProjectColumn(tornBytes(raw), fullSchema, idx)
		if err != nil {
			t.Fatalf("ProjectColumn(%d) failed: %v", idx, err)
		}
		if len(cell.RawBytes) != wantLen {
			t.Fatalf("col %d compact len = %d, want %d", idx, len(cell.RawBytes), wantLen)
		}
	}
	// Time(MaxTimeNanos-1) fits in <= 8 bytes (specifically 6 bytes).
	timeCell, err := ProjectColumn(tornBytes(raw), fullSchema, 16)
	if err != nil {
		t.Fatalf("ProjectColumn(16) failed: %v", err)
	}
	if len(timeCell.RawBytes) == 0 || len(timeCell.RawBytes) > 8 {
		t.Fatalf("compact time len = %d, want in [1..8]", len(timeCell.RawBytes))
	}

	// Verify float canonicalization bits (-0.0 -> +0.0, signaling NaN -> CanonicalNaNBits).
	fZeroCell, _ := ProjectColumn(tornBytes(raw), fullSchema, 8)
	if gotBits := binary.LittleEndian.Uint64(fZeroCell.RawBytes); gotBits != 0 {
		t.Fatalf("-0.0 encoded bits = %#x, want 0", gotBits)
	}
	fNaNCell, _ := ProjectColumn(tornBytes(raw), fullSchema, 9)
	if gotBits := binary.LittleEndian.Uint64(fNaNCell.RawBytes); gotBits != CanonicalNaNBits {
		t.Fatalf("NaN encoded bits = %#x, want %#x", gotBits, CanonicalNaNBits)
	}

	decoded, err := DecodeRow(tornBytes(raw), fullSchema, nil)
	if err != nil {
		t.Fatalf("DecodeRow failed: %v", err)
	}
	if len(decoded) != fullSchema.NumColumns() {
		t.Fatalf("decoded len = %d, want %d", len(decoded), fullSchema.NumColumns())
	}
	if !decoded[0].IsNull() || decoded[0].Type() != TypeNull {
		t.Fatalf("col 0 = %#v, want Null", decoded[0])
	}
	if decoded[1].Bool() || !decoded[2].Bool() {
		t.Fatalf("bool mismatch: %v, %v", decoded[1].Bool(), decoded[2].Bool())
	}
	if decoded[3].Int64() != 0 || decoded[4].Int64() != -128 || decoded[5].Int64() != 32767 ||
		decoded[6].Int64() != -2147483648 || decoded[7].Int64() != math.MaxInt64 {
		t.Fatalf("int mismatch")
	}
	if math.Float64bits(decoded[8].Float64()) != 0 {
		t.Fatalf("decoded -0.0 bits = %#x, want 0", math.Float64bits(decoded[8].Float64()))
	}
	if math.Float64bits(decoded[9].Float64()) != CanonicalNaNBits {
		t.Fatalf("decoded NaN bits = %#x, want %#x", math.Float64bits(decoded[9].Float64()), CanonicalNaNBits)
	}
	if decoded[11].Text() != "hello\x00world 🌍" {
		t.Fatalf("text mismatch: %q", decoded[11].Text())
	}
	if !bytes.Equal(decoded[12].Bytes(), []byte{0x00, 0xfe, 0xff, 0x01}) {
		t.Fatalf("blob mismatch: %x", decoded[12].Bytes())
	}
	if decoded[13].DateDays() != 0 || decoded[14].DateDays() != 20432 {
		t.Fatalf("date mismatch: %d, %d", decoded[13].DateDays(), decoded[14].DateDays())
	}
	if decoded[15].TimeNanos() != 0 || decoded[16].TimeNanos() != MaxTimeNanos-1 {
		t.Fatalf("time mismatch: %d, %d", decoded[15].TimeNanos(), decoded[16].TimeNanos())
	}
	gotSec, gotNsec := decoded[17].Timestamp()
	wantSec, wantNsec := tsVal.Timestamp()
	if gotSec != wantSec || gotNsec != wantNsec {
		t.Fatalf("timestamp mismatch: (%d,%d) vs (%d,%d)", gotSec, gotNsec, wantSec, wantNsec)
	}
	if decoded[18].UUID() != uuidVal {
		t.Fatalf("uuid mismatch")
	}
	if decoded[19].Enum() != -32768 {
		t.Fatalf("enum mismatch: %d", decoded[19].Enum())
	}
	if !bytes.Equal(decoded[20].Bytes(), jsonVal.Bytes()) {
		t.Fatalf("jsonb mismatch")
	}
	sf := decoded[21].StructFields()
	if len(sf) != 2 || sf[0].Int64() != 94107 || sf[1].Text() != "SF" {
		t.Fatalf("struct mismatch: %#v", sf)
	}
}

func mustTime(t *testing.T, nanos int64) Value {
	t.Helper()
	v, err := TimeValue(nanos)
	if err != nil {
		t.Fatalf("TimeValue(%d) failed: %v", nanos, err)
	}
	return v
}

func TestValidationDomainAndUTF8AndJSONB(t *testing.T) {
	// Time & Timestamp domain errors.
	if _, err := TimeValue(-1); !errors.Is(err, ErrValueOutOfRange) {
		t.Fatalf("TimeValue(-1) err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := TimeValue(MaxTimeNanos); !errors.Is(err, ErrValueOutOfRange) {
		t.Fatalf("TimeValue(MaxTimeNanos) err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := TimestampValue(100, MaxTimestampNanos+1); !errors.Is(err, ErrValueOutOfRange) {
		t.Fatalf("TimestampValue overflow nanos err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := ParseTimestamp("2026-12-09T00:00:00+24:00"); !errors.Is(err, ErrValueOutOfRange) {
		t.Fatalf("ParseTimestamp +24:00 err = %v, want ErrValueOutOfRange", err)
	}

	// UTF-8 validation on encode and decode.
	txtSchema := mustSchema(t, []ColumnSpec{{Name: "s", Type: TypeText}})
	if _, err := EncodeRow(nil, txtSchema, []Value{TextValue("bad\xffutf8")}); !errors.Is(err, ErrInvalidUTF8) {
		t.Fatalf("EncodeRow invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}
	validRow, err := EncodeRow(nil, txtSchema, []Value{TextValue("good")})
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}
	corruptUTF8Row := tornBytes(validRow)
	corruptUTF8Row[len(corruptUTF8Row)-1] = 0xff
	if _, err := DecodeRow(corruptUTF8Row, txtSchema, nil); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("DecodeRow invalid UTF-8 err = %v, want ErrCorruptRecord", err)
	}

	// JSONB validation across all tags and hostile inputs.
	if _, err := JSONTextValue([]byte(`{bad json`)); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONTextValue bad json err = %v, want ErrInvalidJSONB", err)
	}
	// Unsorted object keys in JSONB binary must fail.
	unsortedObj := make([]byte, 9+32+4)
	unsortedObj[0] = byte(jsonb.TypeObject)
	binary.LittleEndian.PutUint32(unsortedObj[1:5], uint32(len(unsortedObj)))
	binary.LittleEndian.PutUint32(unsortedObj[5:9], 2)
	// Pair 0: key "b" (off 41, len 1), val null (off 42, len 1)
	binary.LittleEndian.PutUint32(unsortedObj[9:13], 41)
	binary.LittleEndian.PutUint32(unsortedObj[13:17], 1)
	binary.LittleEndian.PutUint32(unsortedObj[17:21], 42)
	binary.LittleEndian.PutUint32(unsortedObj[21:25], 1)
	// Pair 1: key "a" (off 43, len 1), val null (off 44, len 1)
	binary.LittleEndian.PutUint32(unsortedObj[25:29], 43)
	binary.LittleEndian.PutUint32(unsortedObj[29:33], 1)
	binary.LittleEndian.PutUint32(unsortedObj[33:37], 44)
	binary.LittleEndian.PutUint32(unsortedObj[37:41], 1)
	unsortedObj[41] = 'b'
	unsortedObj[42] = byte(jsonb.TypeNull)
	unsortedObj[43] = 'a'
	unsortedObj[44] = byte(jsonb.TypeNull)
	if _, err := JSONBValue(unsortedObj); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue unsorted keys err = %v, want ErrInvalidJSONB", err)
	}

	// Overlapping intervals in JSONB array must fail.
	overlapArr := make([]byte, 9+16+1)
	overlapArr[0] = byte(jsonb.TypeArray)
	binary.LittleEndian.PutUint32(overlapArr[1:5], uint32(len(overlapArr)))
	binary.LittleEndian.PutUint32(overlapArr[5:9], 2)
	binary.LittleEndian.PutUint32(overlapArr[9:13], 25)
	binary.LittleEndian.PutUint32(overlapArr[13:17], 1)
	binary.LittleEndian.PutUint32(overlapArr[17:21], 25)
	binary.LittleEndian.PutUint32(overlapArr[21:25], 1)
	overlapArr[25] = byte(jsonb.TypeNull)
	if _, err := JSONBValue(overlapArr); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue overlapping array err = %v, want ErrInvalidJSONB", err)
	}

	// Oversized JSONB string (> jsonb.MaxVarLength) maps to ErrValueTooLarge.
	bigStr := make([]byte, 5+jsonb.MaxVarLength+1)
	bigStr[0] = byte(jsonb.TypeString)
	binary.LittleEndian.PutUint32(bigStr[1:5], jsonb.MaxVarLength+1)
	if _, err := JSONBValue(bigStr); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("JSONBValue oversized string err = %v, want ErrValueTooLarge", err)
	}
}

func TestMaxColumnsAndMaxPayloadLimits(t *testing.T) {
	cols2048 := make([]ColumnSpec, MaxColumns)
	vals2048 := make([]Value, MaxColumns)
	for i := range cols2048 {
		cols2048[i] = ColumnSpec{Name: "c", Type: TypeInt, Nullable: false}
		vals2048[i] = IntValue(int64(i))
	}
	s2048, err := NewSchema(cols2048)
	if err != nil {
		t.Fatalf("NewSchema(2048) failed: %v", err)
	}
	raw, err := EncodeRow(nil, s2048, vals2048)
	if err != nil {
		t.Fatalf("EncodeRow(2048) failed: %v", err)
	}
	cell, err := ProjectColumn(raw, s2048, 2047)
	if err != nil {
		t.Fatalf("ProjectColumn(2047) failed: %v", err)
	}
	v, err := DecodeCell(cell, s2048.Column(2047))
	if err != nil || v.Int64() != 2047 {
		t.Fatalf("col 2047 = (%v, %v), want 2047", v, err)
	}

	cols2049 := make([]ColumnSpec, MaxColumns+1)
	for i := range cols2049 {
		cols2049[i] = ColumnSpec{Name: "c", Type: TypeInt}
	}
	if _, err := NewSchema(cols2049); !errors.Is(err, ErrTooManyColumns) {
		t.Fatalf("NewSchema(2049) err = %v, want ErrTooManyColumns", err)
	}

	// Inline payload > 65535 must fail with ErrValueTooLarge.
	blobSchema := mustSchema(t, []ColumnSpec{{Name: "b", Type: TypeBlob}})
	if _, err := EncodeRow(nil, blobSchema, []Value{BlobValue(make([]byte, 65535))}); err != nil {
		t.Fatalf("EncodeRow(65535 B) failed: %v", err)
	}
	if _, err := EncodeRow(
		nil,
		blobSchema,
		[]Value{BlobValue(make([]byte, 65536))},
	); !errors.Is(
		err,
		ErrValueTooLarge,
	) {
		t.Fatalf("EncodeRow(65536 B) err = %v, want ErrValueTooLarge", err)
	}
}

func TestO1ProjectionAllocations(t *testing.T) {
	cols := make([]ColumnSpec, MaxColumns)
	vals := make([]Value, MaxColumns)
	for i := range cols {
		cols[i] = ColumnSpec{Name: "c", Type: TypeInt, Nullable: true}
		vals[i] = IntValue(int64(i + 1))
	}
	schema := mustSchema(t, cols)
	raw, err := EncodeRow(nil, schema, vals)
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}

	allocs := testing.AllocsPerRun(100, func() {
		cell, err := ProjectColumn(raw, schema, 2047)
		if err != nil || cell.IsNull || len(cell.RawBytes) == 0 {
			t.Fatalf("ProjectColumn unexpected result: %+v, %v", cell, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ProjectColumn allocs = %v, want 0", allocs)
	}

	dst := make([]Value, 0, 4)
	idxs := []int{0, 500, 1500, 2047}
	allocsMulti := testing.AllocsPerRun(100, func() {
		var err error
		dst, err = ProjectColumns(raw, schema, idxs, dst[:0])
		if err != nil || len(dst) != 4 {
			t.Fatalf("ProjectColumns unexpected result: len=%d, err=%v", len(dst), err)
		}
	})
	if allocsMulti != 0 {
		t.Fatalf("ProjectColumns scalar allocs = %v, want 0", allocsMulti)
	}
}

func TestSchemaEvolutionTrailingInitialDefaultIsolation(t *testing.T) {
	v1Schema := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
	})
	rowV1, err := EncodeRow(nil, v1Schema, []Value{IntValue(42)})
	if err != nil {
		t.Fatalf("EncodeRow v1 failed: %v", err)
	}

	innerSchema := mustSchema(t, []ColumnSpec{
		{Name: "code", Type: TypeInt},
		{Name: "tag", Type: TypeBlob},
	})
	defaultBlob := []byte{0xaa, 0xbb, 0xcc}
	defaultStruct := StructValue([]Value{IntValue(7), BlobValue([]byte{0x11, 0x22})})

	v2Schema := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
		{Name: "extra_blob", Type: TypeBlob, Nullable: false, InitialDefault: BlobValue(defaultBlob)},
		{
			Name:           "extra_struct",
			Type:           TypeStruct,
			Nullable:       false,
			StructSchema:   innerSchema,
			InitialDefault: defaultStruct,
		},
		{Name: "extra_null", Type: TypeText, Nullable: true, InitialDefault: NullValue()},
	})

	// Mutate caller's input slice after NewSchema to prove NewSchema cloned it.
	defaultBlob[0] = 0x00

	cell1, err := ProjectColumn(tornBytes(rowV1), v2Schema, 1)
	if err != nil {
		t.Fatalf("ProjectColumn trailing default failed: %v", err)
	}
	if !cell1.UsedDefault || !bytes.Equal(cell1.Default.Bytes(), []byte{0xaa, 0xbb, 0xcc}) {
		t.Fatalf("trailing blob default mismatch: %+v", cell1)
	}
	// Mutating returned Bytes() must not affect Schema.
	cell1.Default.Bytes()[0] ^= 0xff

	decoded, err := DecodeRow(tornBytes(rowV1), v2Schema, nil)
	if err != nil {
		t.Fatalf("DecodeRow v2 on v1 row failed: %v", err)
	}
	if !bytes.Equal(decoded[1].Bytes(), []byte{0xaa, 0xbb, 0xcc}) {
		t.Fatalf("Schema InitialDefault was mutated! got %x", decoded[1].Bytes())
	}
	decoded[2].StructFields()[1].Bytes()[0] ^= 0xff

	projected, err := ProjectColumns(tornBytes(rowV1), v2Schema, []int{2, 3}, nil)
	if err != nil {
		t.Fatalf("ProjectColumns trailing failed: %v", err)
	}
	if projected[0].StructFields()[1].Bytes()[0] != 0x11 || !projected[1].IsNull() {
		t.Fatalf("trailing struct/null default corrupted: %#v", projected)
	}

	// Non-nullable trailing column with Null InitialDefault on short row must fail decode.
	badV2 := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
		{Name: "required_no_default", Type: TypeInt, Nullable: false},
	})
	if _, err := ProjectColumn(tornBytes(rowV1), badV2, 1); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("missing NOT NULL column err = %v, want ErrCorruptRecord", err)
	}
}

func TestNestedStructLimitsAndForbiddenToast(t *testing.T) {
	inner := mustSchema(t, []ColumnSpec{
		{Name: "payload", Type: TypeBlob, Nullable: false},
	})
	outer := mustSchema(t, []ColumnSpec{
		{Name: "s", Type: TypeStruct, Nullable: false, StructSchema: inner},
	})

	// MaxStructBytes = 65535 overflow -> ErrStructTooLarge.
	tooBigStruct := StructValue([]Value{BlobValue(make([]byte, 65530))}) // header(4+1+2=7) + 65530 > 65535
	if _, err := EncodeRow(nil, outer, []Value{tooBigStruct}); !errors.Is(err, ErrStructTooLarge) {
		t.Fatalf("oversized struct err = %v, want ErrStructTooLarge", err)
	}

	// TOAST pointer inside nested Struct is forbidden.
	ptr := ToastPointer{FirstPageID: 5, TotalByteLen: 100, ChunkCount: 1, PlainCRC32C: 0xdeadbeef}
	toastVal, err := ToastValue(TypeBlob, ptr)
	if err != nil {
		t.Fatalf("ToastValue failed: %v", err)
	}
	if _, err := EncodeRow(nil, outer, []Value{StructValue([]Value{toastVal})}); !errors.Is(err, ErrToastInStruct) {
		t.Fatalf("TOAST inside struct err = %v, want ErrToastInStruct", err)
	}

	// Depth cap MaxStructDepth = 32: 32 succeeds, 33 fails.
	cur := mustSchema(t, []ColumnSpec{{Name: "leaf", Type: TypeInt}}) // depth 1
	for d := 2; d <= MaxStructDepth; d++ {
		cur = mustSchema(t, []ColumnSpec{{Name: "n", Type: TypeStruct, StructSchema: cur}})
	}
	if _, err := NewSchema(
		[]ColumnSpec{{Name: "too_deep", Type: TypeStruct, StructSchema: cur}},
	); !errors.Is(
		err,
		ErrSchemaMismatch,
	) {
		t.Fatalf("depth 33 schema err = %v, want ErrSchemaMismatch", err)
	}

	// Corrupt FlagHasToast inside encoded struct bytes must fail decode.
	goodRow, err := EncodeRow(nil, outer, []Value{StructValue([]Value{BlobValue([]byte("ok"))})})
	if err != nil {
		t.Fatalf("EncodeRow valid struct failed: %v", err)
	}
	// Outer row: [Tag:1][Flags:1][ColCount=1:2][NullBitmap:1][EndOffset=9:2][StructBytes...]
	// Struct starts at offset 7. Its Flags byte is at offset 8.
	badStructRow := tornBytes(goodRow)
	badStructRow[8] = FlagHasToast
	if _, err := DecodeRow(badStructRow, outer, nil); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("FlagHasToast inside struct decode err = %v, want ErrCorruptRecord", err)
	}
}

func TestToastPointerHooksAndReplaceRawColumn(t *testing.T) {
	schema := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt, Nullable: false},
		{Name: "body", Type: TypeText, Nullable: true},
	})
	ptr := ToastPointer{FirstPageID: 12, TotalByteLen: 9000, ChunkCount: 2, PlainCRC32C: 0x12345678}
	ptrBytes, err := EncodeToastPointer(nil, ptr)
	if err != nil {
		t.Fatalf("EncodeToastPointer failed: %v", err)
	}
	if len(ptrBytes) != ToastPointerSize {
		t.Fatalf("ToastPointerSize = %d, want 20", len(ptrBytes))
	}
	decodedPtr, err := DecodeToastPointer(tornBytes(ptrBytes))
	if err != nil || decodedPtr != ptr {
		t.Fatalf("DecodeToastPointer = (%+v, %v), want %+v", decodedPtr, err, ptr)
	}

	tv, err := ToastValue(TypeText, ptr)
	if err != nil {
		t.Fatalf("ToastValue failed: %v", err)
	}
	rowWithToast, err := EncodeRow(nil, schema, []Value{IntValue(1), tv})
	if err != nil {
		t.Fatalf("EncodeRow with ToastValue failed: %v", err)
	}

	ptrs, err := InspectToastPointers(tornBytes(rowWithToast), schema)
	if err != nil {
		t.Fatalf("InspectToastPointers failed: %v", err)
	}
	if len(ptrs) != 1 || ptrs[0].ColIdx != 1 || ptrs[0].Pointer != ptr {
		t.Fatalf("InspectToastPointers = %+v, want col 1 -> %+v", ptrs, ptr)
	}

	cell, err := ProjectColumn(tornBytes(rowWithToast), schema, 1)
	if err != nil {
		t.Fatalf("ProjectColumn toast failed: %v", err)
	}
	if !cell.IsToast || len(cell.RawBytes) != ToastPointerSize {
		t.Fatalf("ProjectColumn toast cell = %+v", cell)
	}
	gotPtr, err := cell.ToastPointer()
	if err != nil || gotPtr != ptr {
		t.Fatalf("cell.ToastPointer = (%+v, %v)", gotPtr, err)
	}

	// Replace TOAST column with inline text -> FlagHasToast cleared!
	detoastedRow, err := ReplaceRawColumn(nil, tornBytes(rowWithToast), schema, 1, RawCell{
		Type:     TypeText,
		RawBytes: []byte("inline"),
	})
	if err != nil {
		t.Fatalf("ReplaceRawColumn inline failed: %v", err)
	}
	if detoastedRow[1]&FlagHasToast != 0 {
		t.Fatalf("FlagHasToast not cleared after replacing last toast column")
	}
	vals, err := DecodeRow(tornBytes(detoastedRow), schema, nil)
	if err != nil || vals[0].Int64() != 1 || vals[1].Text() != "inline" {
		t.Fatalf("DecodeRow after ReplaceRawColumn = (%#v, %v)", vals, err)
	}
}

func TestHostileDecoderAndSliceRollback(t *testing.T) {
	schema := mustSchema(t, []ColumnSpec{
		{Name: "a", Type: TypeInt, Nullable: true},
		{Name: "b", Type: TypeText, Nullable: true},
	})
	valid, err := EncodeRow(nil, schema, []Value{IntValue(5), TextValue("hi")})
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}

	cases := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"short_header", func(b []byte) []byte { return tornBytes(b[:3]) }},
		{"bad_version", func(b []byte) []byte { c := tornBytes(b); c[0] = 2; return c }},
		{"unknown_flag", func(b []byte) []byte { c := tornBytes(b); c[1] = 0x02; return c }},
		{"colcount_exceeds_schema", func(b []byte) []byte {
			c := tornBytes(b)
			binary.LittleEndian.PutUint16(c[2:4], 3)
			return c
		}},
		{"colcount_exceeds_max", func(b []byte) []byte {
			c := tornBytes(b)
			binary.LittleEndian.PutUint16(c[2:4], uint16(MaxColumns+1))
			return c
		}},
		{"unused_null_padding_bits", func(b []byte) []byte {
			c := tornBytes(b)
			c[4] |= 0x80
			return c
		}},
		{"null_with_nonzero_len", func(b []byte) []byte {
			c := tornBytes(b)
			c[4] |= 0x01 // mark col 0 NULL while endOffset[0] == 1
			return c
		}},
		{"non_monotonic_offsets", func(b []byte) []byte {
			c := tornBytes(b)
			binary.LittleEndian.PutUint16(c[5:7], 3)
			binary.LittleEndian.PutUint16(c[7:9], 2)
			return c
		}},
		{"trailing_junk", func(b []byte) []byte {
			return tornBytes(append(tornBytes(b), 0x00))
		}},
		{"truncated_payload", func(b []byte) []byte {
			return tornBytes(b[:len(b)-1])
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			corrupt := tc.mutate(valid)
			sentinel := []Value{IntValue(999)}
			out, err := DecodeRow(corrupt, schema, sentinel)
			if !errors.Is(err, ErrCorruptRecord) {
				t.Fatalf("DecodeRow(%s) err = %v, want ErrCorruptRecord", tc.name, err)
			}
			if len(out) != 1 || out[0].Int64() != 999 {
				t.Fatalf("DecodeRow did not rollback dst on error")
			}
		})
	}

	// Upfront parameter guards.
	if _, err := ProjectColumn(valid, nil, 0); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("nil schema err = %v, want ErrSchemaMismatch", err)
	}
	if _, err := ProjectColumn(valid, schema, -1); !errors.Is(err, ErrInvalidColumnIndex) {
		t.Fatalf("neg colIdx err = %v, want ErrInvalidColumnIndex", err)
	}
	if _, err := ProjectColumn(valid, schema, 2); !errors.Is(err, ErrInvalidColumnIndex) {
		t.Fatalf("oob colIdx err = %v, want ErrInvalidColumnIndex", err)
	}
}

func TestConcurrentSharedSchemaRace(t *testing.T) {
	v1 := mustSchema(t, []ColumnSpec{{Name: "id", Type: TypeInt}})
	shortRow, err := EncodeRow(nil, v1, []Value{IntValue(1)})
	if err != nil {
		t.Fatalf("EncodeRow v1 failed: %v", err)
	}
	v2 := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt},
		{Name: "def_blob", Type: TypeBlob, InitialDefault: BlobValue([]byte{1, 2, 3, 4})},
	})

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 50 {
				col := v2.Column(1)
				col.InitialDefault.Bytes()[0] ^= 0xff

				cell, err := ProjectColumn(shortRow, v2, 1)
				if err != nil {
					t.Errorf("goroutine %d ProjectColumn failed: %v", id, err)
					return
				}
				cell.Default.Bytes()[1] ^= 0xff

				vals, err := DecodeRow(shortRow, v2, nil)
				if err != nil {
					t.Errorf("goroutine %d DecodeRow failed: %v", id, err)
					return
				}
				if !bytes.Equal(vals[1].Bytes(), []byte{1, 2, 3, 4}) {
					t.Errorf("goroutine %d saw mutated default: %x", id, vals[1].Bytes())
					return
				}
				vals[1].Bytes()[2] ^= 0xff

				proj, err := ProjectColumns(shortRow, v2, []int{0, 1}, nil)
				if err != nil {
					t.Errorf("goroutine %d ProjectColumns failed: %v", id, err)
					return
				}
				if proj[0].Int64() != 1 || !bytes.Equal(proj[1].Bytes(), []byte{1, 2, 3, 4}) {
					t.Errorf("goroutine %d ProjectColumns mismatch", id)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestTypeMethodsAndValueHelpersAndClamping(t *testing.T) {
	allTypes := []Type{
		TypeNull, TypeBool, TypeInt, TypeFloat, TypeText, TypeBlob,
		TypeDate, TypeTime, TypeTimestamp, TypeUUID, TypeEnum, TypeJSON, TypeStruct, Type(99),
	}
	for _, typ := range allTypes {
		if typ.String() == "" {
			t.Fatalf("Type(%d).String() empty", typ)
		}
		if typ >= TypeBool && typ <= TypeEnum {
			if !typ.KeyOrderable() {
				t.Fatalf("Type(%s) should be KeyOrderable", typ)
			}
		} else if typ.KeyOrderable() {
			t.Fatalf("Type(%s) should not be KeyOrderable", typ)
		}
	}

	// Empty BlobValue is non-NULL and 3-index capacity-clamped.
	emptyBlob := BlobValue(nil)
	if emptyBlob.IsNull() || emptyBlob.Type() != TypeBlob || len(emptyBlob.Bytes()) != 0 {
		t.Fatalf("empty BlobValue mismatch: %+v", emptyBlob)
	}
	b := BlobValue([]byte{1, 2, 3})
	bs := b.Bytes()
	if cap(bs) != len(bs) {
		t.Fatalf("BlobValue Bytes() cap=%d != len=%d", cap(bs), len(bs))
	}
	if b.Clone().Bytes()[0] != 1 {
		t.Fatalf("BlobValue Clone failed")
	}

	// StructFields 3-index capacity clamping and non-struct accessors.
	sv := StructValue([]Value{IntValue(1), BlobValue(nil)})
	sf := sv.StructFields()
	if cap(sf) != len(sf) {
		t.Fatalf("StructFields cap=%d != len=%d", cap(sf), len(sf))
	}
	if IntValue(5).Bytes() != nil || IntValue(5).StructFields() != nil || IntValue(5).Toast() != (ToastPointer{}) {
		t.Fatalf("non-matching Value accessors should return zero")
	}

	// ParseTimestamp error cases and valid negative offset.
	if _, err := ParseTimestamp("not-a-timestamp"); !errors.Is(err, ErrValueOutOfRange) {
		t.Fatalf("ParseTimestamp invalid err = %v", err)
	}
	tsNeg, err := ParseTimestamp("2026-12-09T07:40:03-05:00")
	if err != nil {
		t.Fatalf("ParseTimestamp -05:00 failed: %v", err)
	}
	sec, nsec := tsNeg.Timestamp()
	if sec == 0 || nsec != 0 {
		t.Fatalf("tsNeg = (%d, %d)", sec, nsec)
	}

	// ToastValue & ToastPointer boundary rejections.
	if _, err := ToastValue(
		TypeInt,
		ToastPointer{FirstPageID: 1, TotalByteLen: 10, ChunkCount: 1},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("ToastValue(TypeInt) err = %v", err)
	}
	if _, err := ToastValue(
		TypeStruct,
		ToastPointer{FirstPageID: 2, TotalByteLen: uint32(MaxStructBytes + 1), ChunkCount: 9},
	); !errors.Is(
		err,
		ErrStructTooLarge,
	) {
		t.Fatalf("ToastValue(TypeStruct > 65535) err = %v", err)
	}
	badPtrs := []ToastPointer{
		{FirstPageID: page.SuperblockPageID, TotalByteLen: 10, ChunkCount: 1},
		{FirstPageID: page.ControlPageID, TotalByteLen: 10, ChunkCount: 1},
		{FirstPageID: 2, TotalByteLen: 0, ChunkCount: 1},
		{FirstPageID: 2, TotalByteLen: 10, ChunkCount: 0},
		{FirstPageID: 2, TotalByteLen: 5, ChunkCount: 6},
		{FirstPageID: 2, TotalByteLen: uint32(MaxOverflowChunkBytes + 1), ChunkCount: 1},
	}
	for i, bp := range badPtrs {
		if err := ValidateToastPointer(bp); !errors.Is(err, ErrCorruptToast) {
			t.Fatalf("badPtrs[%d] err = %v, want ErrCorruptToast", i, err)
		}
		if _, err := EncodeToastPointer(nil, bp); !errors.Is(err, ErrCorruptToast) {
			t.Fatalf("EncodeToastPointer(badPtrs[%d]) err = %v", i, err)
		}
	}
	if _, err := DecodeToastPointer([]byte{1, 2, 3}); !errors.Is(err, ErrCorruptToast) {
		t.Fatalf("DecodeToastPointer short err = %v", err)
	}
	goodPtrBytes, _ := EncodeToastPointer(
		nil,
		ToastPointer{FirstPageID: 3, TotalByteLen: 100, ChunkCount: 1, PlainCRC32C: 42},
	)
	goodPtrBytes[0] ^= 0xff // corrupt FirstPageID without updating PointerCRC32C
	if _, err := DecodeToastPointer(goodPtrBytes); !errors.Is(err, ErrCorruptToast) {
		t.Fatalf("DecodeToastPointer CRC mismatch err = %v", err)
	}
	if _, err := (RawCell{IsToast: false}).ToastPointer(); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("non-toast RawCell.ToastPointer err = %v", err)
	}
}

func TestSchemaValidationEdgeCasesAndEmptySchema(t *testing.T) {
	// nil *Schema behavior.
	var nilSchema *Schema
	if nilSchema.NumColumns() != 0 {
		t.Fatalf("nilSchema.NumColumns() = %d, want 0", nilSchema.NumColumns())
	}
	if _, err := EncodeRow(nil, nil, nil); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("EncodeRow(nil) err = %v", err)
	}
	if _, err := DecodeRow([]byte{1, 0, 0, 0}, nil, nil); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("DecodeRow(nil) err = %v", err)
	}

	// Zero-column schema round-trip and hostile non-zero flags with 0 cols.
	emptySchema := mustSchema(t, nil)
	emptyRow, err := EncodeRow(nil, emptySchema, nil)
	if err != nil || len(emptyRow) != 4 {
		t.Fatalf("EncodeRow(empty) = (%x, %v)", emptyRow, err)
	}
	if _, err := DecodeRow(emptyRow, emptySchema, nil); err != nil {
		t.Fatalf("DecodeRow(empty) err = %v", err)
	}
	badEmpty := tornBytes(emptyRow)
	badEmpty[1] = FlagHasToast
	if _, err := DecodeRow(badEmpty, emptySchema, nil); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("empty row with flags err = %v", err)
	}

	// Schema.Column panics out of bounds.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic on Column(-1)")
			}
		}()
		emptySchema.Column(0)
	}()

	// NewSchema rejection cases.
	leaf := mustSchema(t, []ColumnSpec{{Name: "x", Type: TypeInt}})
	ptr := ToastPointer{FirstPageID: 2, TotalByteLen: 100, ChunkCount: 1}
	tv, _ := ToastValue(TypeText, ptr)
	badSchemas := [][]ColumnSpec{
		{{Name: "bad_type", Type: TypeNull}},
		{{Name: "struct_no_schema", Type: TypeStruct}},
		{{Name: "int_with_schema", Type: TypeInt, StructSchema: leaf}},
		{{Name: "empty_struct", Type: TypeStruct, StructSchema: emptySchema}},
		{{Name: "toast_default", Type: TypeText, InitialDefault: tv}},
		{{Name: "mismatch_default", Type: TypeInt, InitialDefault: TextValue("hi")}},
		{{Name: "bad_utf8_default", Type: TypeText, InitialDefault: TextValue("\xff")}},
		{
			{
				Name:           "bad_struct_default",
				Type:           TypeStruct,
				StructSchema:   leaf,
				InitialDefault: StructValue([]Value{BlobValue(nil)}),
			},
		},
	}
	for i, cols := range badSchemas {
		if _, err := NewSchema(cols); !errors.Is(err, ErrSchemaMismatch) {
			t.Fatalf("badSchemas[%d] err = %v, want ErrSchemaMismatch", i, err)
		}
	}
}

func TestJSONBAllTagsAndCorruptJSONBAndHostileCells(t *testing.T) {
	// Test all 8 JSONB tags through JSONBValue, EncodeRow, DecodeRow, and O(1) root framing.
	badJSONBs := [][]byte{
		{},
		{byte(jsonb.TypeNull), 0x00},
		{byte(jsonb.TypeTrue), 0x00},
		{byte(jsonb.TypeInt64), 1, 2},
		{byte(jsonb.TypeNumber), 1, 2},
		func() []byte {
			b := make([]byte, 9)
			b[0] = byte(jsonb.TypeNumber)
			binary.LittleEndian.PutUint64(b[1:9], math.Float64bits(math.NaN()))
			return b
		}(),
		func() []byte {
			b := make([]byte, 9)
			b[0] = byte(jsonb.TypeNumber)
			binary.LittleEndian.PutUint64(b[1:9], math.Float64bits(math.Inf(1)))
			return b
		}(),
		{byte(jsonb.TypeString), 1, 0, 0},
		{byte(jsonb.TypeArray), 1, 0, 0},
		func() []byte { // array bad elemCount
			b := make([]byte, 9)
			b[0] = byte(jsonb.TypeArray)
			binary.LittleEndian.PutUint32(b[1:5], 9)
			binary.LittleEndian.PutUint32(b[5:9], 1)
			return b
		}(),
		{byte(jsonb.TypeObject), 1, 0, 0},
		func() []byte { // object bad numPairs
			b := make([]byte, 9)
			b[0] = byte(jsonb.TypeObject)
			binary.LittleEndian.PutUint32(b[1:5], 9)
			binary.LittleEndian.PutUint32(b[5:9], 1)
			return b
		}(),
		{0x08}, // unknown tag
	}
	for i, raw := range badJSONBs {
		if _, err := JSONBValue(raw); !errors.Is(err, ErrInvalidJSONB) {
			t.Fatalf("JSONBValue(bad[%d]) err = %v", i, err)
		}
		if err := validateJSONBRootO1(raw); !errors.Is(err, ErrInvalidJSONB) {
			t.Fatalf("validateJSONBRootO1(bad[%d]) err = %v", i, err)
		}
	}
	// Invalid UTF-8 in TypeString and object key is rejected by JSONBValue.
	if _, err := JSONBValue([]byte{byte(jsonb.TypeString), 1, 0, 0, 0, 0xff}); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue invalid UTF-8 string err = %v", err)
	}
	badObjKey := make([]byte, 9+16+2)
	badObjKey[0] = byte(jsonb.TypeObject)
	binary.LittleEndian.PutUint32(badObjKey[1:5], uint32(len(badObjKey)))
	binary.LittleEndian.PutUint32(badObjKey[5:9], 1)
	binary.LittleEndian.PutUint32(badObjKey[9:13], 25)
	binary.LittleEndian.PutUint32(badObjKey[13:17], 1)
	binary.LittleEndian.PutUint32(badObjKey[17:21], 26)
	binary.LittleEndian.PutUint32(badObjKey[21:25], 1)
	badObjKey[25] = 0xff
	badObjKey[26] = byte(jsonb.TypeNull)
	if _, err := JSONBValue(badObjKey); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue invalid UTF-8 key err = %v", err)
	}
	// Overlapping value/key intervals in JSONB object.
	overlapObj := make([]byte, 9+32+3)
	overlapObj[0] = byte(jsonb.TypeObject)
	binary.LittleEndian.PutUint32(overlapObj[1:5], uint32(len(overlapObj)))
	binary.LittleEndian.PutUint32(overlapObj[5:9], 2)
	binary.LittleEndian.PutUint32(overlapObj[9:13], 41)
	binary.LittleEndian.PutUint32(overlapObj[13:17], 1)
	binary.LittleEndian.PutUint32(overlapObj[17:21], 43)
	binary.LittleEndian.PutUint32(overlapObj[21:25], 1)
	binary.LittleEndian.PutUint32(overlapObj[25:29], 42)
	binary.LittleEndian.PutUint32(overlapObj[29:33], 1)
	binary.LittleEndian.PutUint32(overlapObj[33:37], 43) // overlaps pair 0 val
	binary.LittleEndian.PutUint32(overlapObj[37:41], 1)
	overlapObj[41] = 'a'
	overlapObj[42] = 'b'
	overlapObj[43] = byte(jsonb.TypeNull)
	if _, err := JSONBValue(overlapObj); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue overlapping object err = %v", err)
	}
	// JSONB depth > MaxJSONBDepth rejected.
	deepJSON := []byte{byte(jsonb.TypeNull)}
	for range MaxJSONBDepth + 2 {
		next := make([]byte, 9+8+len(deepJSON))
		next[0] = byte(jsonb.TypeArray)
		binary.LittleEndian.PutUint32(next[1:5], uint32(len(next)))
		binary.LittleEndian.PutUint32(next[5:9], 1)
		binary.LittleEndian.PutUint32(next[9:13], 17)
		binary.LittleEndian.PutUint32(next[13:17], uint32(len(deepJSON)))
		copy(next[17:], deepJSON)
		deepJSON = next
	}
	if _, err := JSONBValue(deepJSON); !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue excessive depth err = %v", err)
	}
	// Valid O(1) framing for scalar JSONB tags.
	for _, good := range [][]byte{
		{byte(jsonb.TypeNull)},
		{byte(jsonb.TypeTrue)},
		{byte(jsonb.TypeFalse)},
		{byte(jsonb.TypeInt64), 1, 0, 0, 0, 0, 0, 0, 0},
		{byte(jsonb.TypeNumber), 0, 0, 0, 0, 0, 0, 0, 0},
		{byte(jsonb.TypeString), 1, 0, 0, 0, 'a'},
	} {
		if err := validateJSONBRootO1(good); err != nil {
			t.Fatalf("validateJSONBRootO1(%x) failed: %v", good, err)
		}
	}

	// Out-of-order but non-overlapping JSONB array elements should pass checkDisjointSpans.
	unorderedArr := make([]byte, 9+16+2)
	unorderedArr[0] = byte(jsonb.TypeArray)
	binary.LittleEndian.PutUint32(unorderedArr[1:5], uint32(len(unorderedArr)))
	binary.LittleEndian.PutUint32(unorderedArr[5:9], 2)
	binary.LittleEndian.PutUint32(unorderedArr[9:13], 26)
	binary.LittleEndian.PutUint32(unorderedArr[13:17], 1)
	binary.LittleEndian.PutUint32(unorderedArr[17:21], 25)
	binary.LittleEndian.PutUint32(unorderedArr[21:25], 1)
	unorderedArr[25] = byte(jsonb.TypeTrue)
	unorderedArr[26] = byte(jsonb.TypeFalse)
	if _, err := JSONBValue(unorderedArr); err != nil {
		t.Fatalf("unordered non-overlapping JSONB array failed: %v", err)
	}

	// EncodeRow rollback & error checks across scalar/composite types.
	schema := mustSchema(t, []ColumnSpec{
		{Name: "b", Type: TypeBool, Nullable: true},
		{Name: "i", Type: TypeInt, Nullable: false},
		{Name: "f", Type: TypeFloat, Nullable: true},
		{Name: "d", Type: TypeDate, Nullable: true},
		{Name: "t", Type: TypeTime, Nullable: true},
		{Name: "ts", Type: TypeTimestamp, Nullable: true},
		{Name: "u", Type: TypeUUID, Nullable: true},
		{Name: "e", Type: TypeEnum, Nullable: true},
		{Name: "j", Type: TypeJSON, Nullable: true},
	})
	prefix := []byte{0xca, 0xfe}
	out, err := EncodeRow(prefix, schema, []Value{NullValue(), NullValue()}) // wrong col count
	if !errors.Is(err, ErrSchemaMismatch) || !bytes.Equal(out, prefix) {
		t.Fatalf("EncodeRow wrong count = (%x, %v)", out, err)
	}
	out, err = EncodeRow(prefix, schema, []Value{
		BoolValue(true), NullValue(), NullValue(), NullValue(), NullValue(),
		NullValue(), NullValue(), NullValue(), NullValue(),
	})
	if !errors.Is(err, ErrNullConstraint) || !bytes.Equal(out, prefix) {
		t.Fatalf("EncodeRow null violation = (%x, %v)", out, err)
	}
	out, err = EncodeRow(prefix, schema, []Value{
		IntValue(1), IntValue(2), NullValue(), NullValue(), NullValue(),
		NullValue(), NullValue(), NullValue(), NullValue(),
	})
	if !errors.Is(err, ErrTypeMismatch) || !bytes.Equal(out, prefix) {
		t.Fatalf("EncodeRow type mismatch = (%x, %v)", out, err)
	}

	// Corrupt per-type raw byte lengths on DecodeCell.
	badCells := []struct {
		col ColumnSpec
		raw []byte
	}{
		{ColumnSpec{Type: TypeBool}, []byte{2}},
		{ColumnSpec{Type: TypeBool}, []byte{0, 1}},
		{ColumnSpec{Type: TypeInt}, []byte{1, 2, 3}},
		{ColumnSpec{Type: TypeFloat}, []byte{1, 2, 3}},
		{ColumnSpec{Type: TypeDate}, []byte{1, 2}},
		{ColumnSpec{Type: TypeTime}, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}},
		{ColumnSpec{Type: TypeTime}, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00}}, // >= MaxTimeNanos
		{ColumnSpec{Type: TypeTimestamp}, []byte{1, 2}},
		{ColumnSpec{Type: TypeTimestamp}, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0xca, 0x9a, 0x3b}}, // 1_000_000_000 ns
		{ColumnSpec{Type: TypeUUID}, []byte{1, 2}},
		{ColumnSpec{Type: TypeEnum}, []byte{1}},
		{ColumnSpec{Type: TypeJSON}, []byte{0x08}},
	}
	for i, bc := range badCells {
		if _, err := DecodeCell(
			RawCell{Type: bc.col.Type, RawBytes: bc.raw},
			bc.col,
		); !errors.Is(
			err,
			ErrCorruptRecord,
		) {
			t.Fatalf("badCells[%d] err = %v, want ErrCorruptRecord", i, err)
		}
	}
}

func TestInspectAndReplaceRawColumnEdges(t *testing.T) {
	v1 := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt},
		{Name: "a", Type: TypeText, Nullable: true},
		{Name: "b", Type: TypeBlob, Nullable: true},
	})
	ptrA := ToastPointer{FirstPageID: 10, TotalByteLen: 5000, ChunkCount: 1, PlainCRC32C: 11}
	ptrB := ToastPointer{FirstPageID: 11, TotalByteLen: 6000, ChunkCount: 1, PlainCRC32C: 22}
	tvA, _ := ToastValue(TypeText, ptrA)
	tvB, _ := ToastValue(TypeBlob, ptrB)

	row, err := EncodeRow(nil, v1, []Value{IntValue(1), tvA, tvB})
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}
	ptrs, err := InspectToastPointers(row, v1)
	if err != nil || len(ptrs) != 2 {
		t.Fatalf("InspectToastPointers = (%+v, %v)", ptrs, err)
	}

	// Replace col 1 with NULL; col 2 remains TOASTed so FlagHasToast stays set.
	r1, err := ReplaceRawColumn(nil, row, v1, 1, RawCell{Type: TypeText, IsNull: true})
	if err != nil {
		t.Fatalf("ReplaceRawColumn(null) failed: %v", err)
	}
	ptrs1, err := InspectToastPointers(r1, v1)
	if err != nil || len(ptrs1) != 1 || ptrs1[0].ColIdx != 2 {
		t.Fatalf("after col 1 null, InspectToastPointers = (%+v, %v)", ptrs1, err)
	}

	// Replace col 2 with inline bytes -> no TOAST pointers remain.
	r2, err := ReplaceRawColumn(nil, r1, v1, 2, RawCell{Type: TypeBlob, RawBytes: []byte("tiny")})
	if err != nil {
		t.Fatalf("ReplaceRawColumn(inline) failed: %v", err)
	}
	ptrs2, err := InspectToastPointers(r2, v1)
	if err != nil || len(ptrs2) != 0 {
		t.Fatalf("after col 2 inline, InspectToastPointers = (%+v, %v)", ptrs2, err)
	}

	// Replace col 1 back with TOAST pointer on non-TOAST row -> FlagHasToast re-enabled!
	ptrBytes, _ := EncodeToastPointer(nil, ptrA)
	r3, err := ReplaceRawColumn(nil, r2, v1, 1, RawCell{Type: TypeText, IsToast: true, RawBytes: ptrBytes})
	if err != nil {
		t.Fatalf("ReplaceRawColumn(re-toast) failed: %v", err)
	}
	ptrs3, err := InspectToastPointers(r3, v1)
	if err != nil || len(ptrs3) != 1 || ptrs3[0].Pointer != ptrA {
		t.Fatalf("after re-toast, InspectToastPointers = (%+v, %v)", ptrs3, err)
	}

	// Replace trailing column added by ALTER TABLE.
	v2 := mustSchema(t, []ColumnSpec{
		{Name: "id", Type: TypeInt},
		{Name: "a", Type: TypeText, Nullable: true},
		{Name: "b", Type: TypeBlob, Nullable: true},
		{Name: "c", Type: TypeInt, Nullable: true, InitialDefault: IntValue(99)},
	})
	r4, err := ReplaceRawColumn(nil, r3, v2, 3, RawCell{Type: TypeInt, RawBytes: []byte{7}})
	if err != nil {
		t.Fatalf("ReplaceRawColumn(trailing) failed: %v", err)
	}
	vals4, err := DecodeRow(r4, v2, nil)
	if err != nil || vals4[3].Int64() != 7 {
		t.Fatalf("DecodeRow after trailing replace = (%#v, %v)", vals4, err)
	}

	// ReplaceRawColumn error guards and rollback.
	prefix := []byte{1, 2}
	if out, err := ReplaceRawColumn(
		prefix,
		r3,
		v2,
		99,
		RawCell{},
	); !errors.Is(err, ErrInvalidColumnIndex) ||
		!bytes.Equal(out, prefix) {
		t.Fatalf("oob ReplaceRawColumn = (%x, %v)", out, err)
	}
	if out, err := ReplaceRawColumn(
		prefix,
		r3,
		v2,
		0,
		RawCell{IsNull: true},
	); !errors.Is(err, ErrNullConstraint) ||
		!bytes.Equal(out, prefix) {
		t.Fatalf("null constraint ReplaceRawColumn = (%x, %v)", out, err)
	}
	if out, err := ReplaceRawColumn(
		prefix,
		r3,
		v2,
		0,
		RawCell{Type: TypeInt, IsToast: true, RawBytes: ptrBytes},
	); !errors.Is(err, ErrTypeMismatch) ||
		!bytes.Equal(out, prefix) {
		t.Fatalf("toast non-eligible ReplaceRawColumn = (%x, %v)", out, err)
	}

	// Hostile ToastBitmap checks: ToastBitmap & NullBitmap != 0, and unused ToastBitmap padding bit.
	badToast := tornBytes(row)
	badToast[4] |= 0x02 // col 1 is both null and toast
	if _, err := DecodeRow(badToast, v1, nil); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("Null & Toast bit overlap err = %v", err)
	}
	badToastPad := tornBytes(row)
	badToastPad[5] |= 0x80 // unused high bit in ToastBitmap
	if _, err := ProjectColumn(badToastPad, v1, 0); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("unused ToastBitmap padding err = %v", err)
	}
	// ProjectColumns upfront bounds validation & rollback.
	sentinel := []Value{IntValue(123)}
	if got, err := ProjectColumns(
		row,
		v1,
		[]int{0, 5},
		sentinel,
	); !errors.Is(err, ErrInvalidColumnIndex) ||
		len(got) != 1 {
		t.Fatalf("ProjectColumns oob rollback = (%v, %v)", got, err)
	}
}

func TestRegressionJSONBOverlappingDAGLinearTime(t *testing.T) {
	// Valid 8,000-element child array (~72 KiB).
	const childCount = 8000
	childPayloadStart := 9 + childCount*8
	child := make([]byte, childPayloadStart+childCount)
	child[0] = byte(jsonb.TypeArray)
	binary.LittleEndian.PutUint32(child[1:5], uint32(len(child)))
	binary.LittleEndian.PutUint32(child[5:9], childCount)
	for i := range childCount {
		dirPos := 9 + i*8
		off := childPayloadStart + i
		binary.LittleEndian.PutUint32(child[dirPos:dirPos+4], uint32(off))
		binary.LittleEndian.PutUint32(child[dirPos+4:dirPos+8], 1)
		child[off] = byte(jsonb.TypeNull)
	}

	// Parent array with 40,000 entries all pointing to the same valid 72 KiB child.
	// Without pre-recursion disjoint-span checks, validation performs 40,000 * 8,000 = 320M visits!
	const fanout = 20000
	parentPayloadStart := 9 + fanout*8
	parent := make([]byte, parentPayloadStart+len(child))
	parent[0] = byte(jsonb.TypeArray)
	binary.LittleEndian.PutUint32(parent[1:5], uint32(len(parent)))
	binary.LittleEndian.PutUint32(parent[5:9], fanout)
	for i := range fanout {
		dirPos := 9 + i*8
		binary.LittleEndian.PutUint32(parent[dirPos:dirPos+4], uint32(parentPayloadStart))
		binary.LittleEndian.PutUint32(parent[dirPos+4:dirPos+8], uint32(len(child)))
	}
	copy(parent[parentPayloadStart:], child)

	start := time.Now()
	_, err := JSONBValue(parent)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue(DAG) err = %v, want ErrInvalidJSONB", err)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("JSONBValue(DAG) took %v (> 50ms), overlapping spans were not rejected before recursion", elapsed)
	}

	// Also test overlapping object DAG: 20,000 sorted keys pointing to the same 72 KiB child.
	const objFanout = 10000
	objPayloadStart := 9 + objFanout*16
	keyBytesTotal := objFanout * 4 // 4-byte unique big-endian ASCII-hex keys
	valOff := objPayloadStart + keyBytesTotal
	obj := make([]byte, valOff+len(child))
	obj[0] = byte(jsonb.TypeObject)
	binary.LittleEndian.PutUint32(obj[1:5], uint32(len(obj)))
	binary.LittleEndian.PutUint32(obj[5:9], objFanout)
	for i := range objFanout {
		dirPos := 9 + i*16
		kOff := objPayloadStart + i*4
		// Write strictly sorted 4-byte ASCII key in ['0'..'9','a'..'f'].
		const hex = "0123456789abcdef"
		obj[kOff] = hex[(i>>12)&0xf]
		obj[kOff+1] = hex[(i>>8)&0xf]
		obj[kOff+2] = hex[(i>>4)&0xf]
		obj[kOff+3] = hex[i&0xf]
		binary.LittleEndian.PutUint32(obj[dirPos:dirPos+4], uint32(kOff))
		binary.LittleEndian.PutUint32(obj[dirPos+4:dirPos+8], 4)
		binary.LittleEndian.PutUint32(obj[dirPos+8:dirPos+12], uint32(valOff))
		binary.LittleEndian.PutUint32(obj[dirPos+12:dirPos+16], uint32(len(child)))
	}
	copy(obj[valOff:], child)

	start = time.Now()
	_, err = JSONBValue(obj)
	elapsed = time.Since(start)
	if !errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("JSONBValue(obj DAG) err = %v, want ErrInvalidJSONB", err)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("JSONBValue(obj DAG) took %v (> 50ms)", elapsed)
	}
}

func TestRegressionReplaceRawColumnValidationAndDefaults(t *testing.T) {
	inner := mustSchema(t, []ColumnSpec{{Name: "n", Type: TypeInt}})
	schema := mustSchema(t, []ColumnSpec{
		{Name: "b", Type: TypeBool},
		{Name: "t", Type: TypeText},
		{Name: "s", Type: TypeStruct, StructSchema: inner},
	})
	row, err := EncodeRow(nil, schema, []Value{
		BoolValue(true),
		TextValue("ok"),
		StructValue([]Value{IntValue(7)}),
	})
	if err != nil {
		t.Fatalf("EncodeRow failed: %v", err)
	}

	// (a) TypeNull with IsNull=false and non-empty RawBytes must fail with ErrTypeMismatch.
	if _, err := ReplaceRawColumn(nil, row, schema, 1, RawCell{
		Type:     TypeNull,
		IsNull:   false,
		RawBytes: []byte{1, 2},
	}); !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("TypeNull non-null ReplaceRawColumn err = %v, want ErrTypeMismatch", err)
	}

	// (b) Invalid raw payloads for stored columns must be rejected before splicing.
	if _, err := ReplaceRawColumn(nil, row, schema, 1, RawCell{
		Type:     TypeText,
		RawBytes: []byte{0xff, 0xfe},
	}); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("invalid UTF-8 ReplaceRawColumn err = %v, want ErrCorruptRecord", err)
	}
	if _, err := ReplaceRawColumn(nil, row, schema, 0, RawCell{
		Type:     TypeBool,
		RawBytes: []byte{0x02},
	}); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("invalid bool ReplaceRawColumn err = %v, want ErrCorruptRecord", err)
	}
	badStructBytes, _ := EncodeRow(nil, inner, []Value{IntValue(1)})
	badStructBytes[1] = FlagHasToast // forbidden inside struct
	if _, err := ReplaceRawColumn(nil, row, schema, 2, RawCell{
		Type:     TypeStruct,
		RawBytes: badStructBytes,
	}); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("FlagHasToast struct ReplaceRawColumn err = %v, want ErrCorruptRecord", err)
	}

	// (c) RawCell projected from trailing InitialDefault (UsedDefault: true) splices cleanly.
	v1 := mustSchema(t, []ColumnSpec{{Name: "a", Type: TypeInt}})
	v1Row, err := EncodeRow(nil, v1, []Value{IntValue(10)})
	if err != nil {
		t.Fatalf("EncodeRow v1 failed: %v", err)
	}
	v2 := mustSchema(t, []ColumnSpec{
		{Name: "a", Type: TypeInt},
		{Name: "b", Type: TypeText, InitialDefault: TextValue("default-txt")},
	})
	v2Row, err := EncodeRow(nil, v2, []Value{IntValue(10), TextValue("other")})
	if err != nil {
		t.Fatalf("EncodeRow v2 failed: %v", err)
	}
	defCell, err := ProjectColumn(v1Row, v2, 1)
	if err != nil || !defCell.UsedDefault {
		t.Fatalf("ProjectColumn trailing default = (%+v, %v)", defCell, err)
	}
	spliced, err := ReplaceRawColumn(nil, v2Row, v2, 1, defCell)
	if err != nil {
		t.Fatalf("ReplaceRawColumn(UsedDefault) failed: %v", err)
	}
	gotVals, err := DecodeRow(spliced, v2, nil)
	if err != nil || gotVals[1].Text() != "default-txt" {
		t.Fatalf("DecodeRow after ReplaceRawColumn(UsedDefault) = (%#v, %v)", gotVals, err)
	}

	// (d) len(cell.RawBytes) > MaxStructBytes rejected cleanly before payload arithmetic.
	if _, err := ReplaceRawColumn(nil, row, schema, 1, RawCell{
		Type:     TypeText,
		RawBytes: make([]byte, MaxStructBytes+1),
	}); !errors.Is(err, ErrValueTooLarge) {
		t.Fatalf("oversized ReplaceRawColumn err = %v, want ErrValueTooLarge", err)
	}
}

func TestRegressionInspectToastStructLimitAndAllZeroToastBitmap(t *testing.T) {
	inner := mustSchema(t, []ColumnSpec{{Name: "x", Type: TypeInt}})
	schema := mustSchema(t, []ColumnSpec{
		{Name: "s", Type: TypeStruct, Nullable: true, StructSchema: inner},
		{Name: "t", Type: TypeText, Nullable: true},
	})

	oversizedPtr := ToastPointer{
		FirstPageID:  5,
		TotalByteLen: uint32(MaxStructBytes + 1),
		ChunkCount:   9,
		PlainCRC32C:  0x11223344,
	}
	ptrRaw, err := EncodeToastPointer(nil, oversizedPtr)
	if err != nil {
		t.Fatalf("EncodeToastPointer failed: %v", err)
	}
	crafted := make([]byte, 4+1+1+4+20+2)
	crafted[0] = RowFormatVersion
	crafted[1] = FlagHasToast
	binary.LittleEndian.PutUint16(crafted[2:4], 2)
	crafted[4] = 0x00 // NullBitmap
	crafted[5] = 0x01 // ToastBitmap: col 0 toasted
	binary.LittleEndian.PutUint16(crafted[6:8], 20)
	binary.LittleEndian.PutUint16(crafted[8:10], 22)
	copy(crafted[10:30], ptrRaw)
	copy(crafted[30:32], "hi")

	if _, err := InspectToastPointers(crafted, schema); !errors.Is(err, ErrStructTooLarge) {
		t.Fatalf("InspectToastPointers(struct > 65535) err = %v, want ErrStructTooLarge", err)
	}

	// FlagHasToast set with all-zero ToastBitmap must fail decode.
	allZeroToast := tornBytes(crafted)
	allZeroToast[5] = 0x00
	binary.LittleEndian.PutUint16(allZeroToast[6:8], 0)
	if _, err := DecodeRow(allZeroToast, schema, nil); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("DecodeRow(FlagHasToast with zero ToastBitmap) err = %v, want ErrCorruptRecord", err)
	}

	// DecodeCell with UsedDefault validates cell.Default against col.
	if _, err := DecodeCell(RawCell{
		Type:        TypeInt,
		UsedDefault: true,
		Default:     TextValue("wrong-type"),
	}, schema.Column(0)); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("DecodeCell(mismatched UsedDefault) err = %v, want ErrCorruptRecord", err)
	}
}
