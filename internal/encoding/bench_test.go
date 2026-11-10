package encoding

import (
	"testing"
)

func BenchmarkEncodeInt(b *testing.B) {
	buf := make([]byte, IntSize)
	val := int64(9876543210123456)

	b.ReportAllocs()
	for b.Loop() {
		if err := EncodeInt(buf, val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeInt(b *testing.B) {
	buf := make([]byte, IntSize)
	_ = EncodeInt(buf, 9876543210123456)

	b.ReportAllocs()
	for b.Loop() {
		v, err := DecodeInt(buf)
		if err != nil || v != 9876543210123456 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeBoolean(b *testing.B) {
	buf := make([]byte, BooleanSize)

	b.ReportAllocs()
	for b.Loop() {
		if err := EncodeBoolean(buf, true); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeBoolean(b *testing.B) {
	buf := make([]byte, BooleanSize)
	_ = EncodeBoolean(buf, true)

	b.ReportAllocs()
	for b.Loop() {
		v, err := DecodeBoolean(buf)
		if err != nil || !v {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeDouble(b *testing.B) {
	buf := make([]byte, DoubleSize)
	val := 3.141592653589793

	b.ReportAllocs()
	for b.Loop() {
		if err := EncodeDouble(buf, val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeDouble(b *testing.B) {
	buf := make([]byte, DoubleSize)
	_ = EncodeDouble(buf, 3.141592653589793)

	b.ReportAllocs()
	for b.Loop() {
		v, err := DecodeDouble(buf)
		if err != nil || v != 3.141592653589793 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeUUID(b *testing.B) {
	buf := make([]byte, UUIDSize)
	uuid := UUID([16]byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
	})

	b.ReportAllocs()
	for b.Loop() {
		if err := EncodeUUID(buf, uuid); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeUUID(b *testing.B) {
	buf := make([]byte, UUIDSize)
	uuid := UUID([16]byte{
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
	})
	_ = EncodeUUID(buf, uuid)

	b.ReportAllocs()
	for b.Loop() {
		v, err := DecodeUUID(buf)
		if err != nil || v != uuid {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeTimestampTZ(b *testing.B) {
	buf := make([]byte, TimestampTZSize)
	tz := TimestampTZ{Nanos: 1726000000123456789, OffsetMinutes: -240}

	b.ReportAllocs()
	for b.Loop() {
		if err := EncodeTimestampTZ(buf, tz); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeTimestampTZ(b *testing.B) {
	buf := make([]byte, TimestampTZSize)
	tz := TimestampTZ{Nanos: 1726000000123456789, OffsetMinutes: -240}
	_ = EncodeTimestampTZ(buf, tz)

	b.ReportAllocs()
	for b.Loop() {
		v, err := DecodeTimestampTZ(buf)
		if err != nil || v != tz {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeJSONBColumn(b *testing.B) {
	raw := []byte(`{"id": 42, "name": "ZenithDB", "active": true}`)
	dst := make([]byte, 256)

	b.ReportAllocs()
	for b.Loop() {
		_, err := EncodeJSONBColumn(dst, raw)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeJSONBColumn(b *testing.B) {
	raw := []byte(`{"id": 42, "name": "ZenithDB", "active": true}`)
	dst := make([]byte, 256)
	n, err := EncodeJSONBColumn(dst, raw)
	if err != nil {
		b.Fatal(err)
	}
	colData := dst[:n]

	b.ReportAllocs()
	for b.Loop() {
		val, consumed, err := DecodeJSONBColumn(colData)
		if err != nil || consumed != n || len(val) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeVarchar(b *testing.B) {
	s := "ZenithDB variable-length string column benchmark"
	needed := VarcharEncodedSize(s)
	buf := make([]byte, needed)

	b.ReportAllocs()
	for b.Loop() {
		if _, err := EncodeVarchar(buf, s); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeVarchar(b *testing.B) {
	s := "ZenithDB variable-length string column benchmark"
	needed := VarcharEncodedSize(s)
	buf := make([]byte, needed)
	_, _ = EncodeVarchar(buf, s)

	b.ReportAllocs()
	for b.Loop() {
		_, _, err := DecodeVarchar(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeVarcharBytes(b *testing.B) {
	s := "ZenithDB variable-length string column benchmark"
	needed := VarcharEncodedSize(s)
	buf := make([]byte, needed)
	_, _ = EncodeVarchar(buf, s)

	b.ReportAllocs()
	for b.Loop() {
		_, _, err := DecodeVarcharBytes(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeRow(b *testing.B) {
	schema := RowSchema{
		Columns: []TypeID{TypeInt, TypeVarchar, TypeBoolean, TypeInt},
	}
	values := []any{int64(1), "Alice in Wonderland", true, int64(95110)}
	buf := make([]byte, 256)

	b.ReportAllocs()
	for b.Loop() {
		_, err := EncodeRow(buf, schema, values, nil)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeRow(b *testing.B) {
	schema := RowSchema{
		Columns: []TypeID{TypeInt, TypeVarchar, TypeBoolean, TypeInt},
	}
	values := []any{int64(1), "Alice in Wonderland", true, int64(95110)}
	buf := make([]byte, 256)
	n, _ := EncodeRow(buf, schema, values, nil)
	rowBytes := buf[:n]

	// Measure the reusable path the scan cursor uses: one values slice, threaded
	// back in on every row, instead of a fresh slice per DecodeRow call.
	var dst []any
	b.ReportAllocs()
	for b.Loop() {
		var err error
		dst, _, err = DecodeRowInto(dst, rowBytes, schema)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodeRowProjected measures the projection pushdown path: a wide row
// whose unselected columns are walked but not materialized, so a query that
// reads one column does not pay to decode the rest. BenchmarkDecodeRowWide is
// its full-decode counterpart over the same schema.
func BenchmarkDecodeRowProjected(b *testing.B) {
	schema, rowBytes := wideRowFixture(b)
	project := make([]bool, len(schema.Columns))
	project[0] = true

	var dst []any
	b.ReportAllocs()
	for b.Loop() {
		var err error
		dst, _, err = DecodeRowIntoProjected(dst, rowBytes, schema, project)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodeRowWide decodes every column of the wide fixture, the cost a
// full scan pays for the same row BenchmarkDecodeRowProjected reads one column
// of.
func BenchmarkDecodeRowWide(b *testing.B) {
	schema, rowBytes := wideRowFixture(b)

	var dst []any
	b.ReportAllocs()
	for b.Loop() {
		var err error
		dst, _, err = DecodeRowInto(dst, rowBytes, schema)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// wideRowFixture builds a 17-column all-text row, the shape of a wide catalog
// row, and returns its schema and encoded bytes.
func wideRowFixture(b *testing.B) (RowSchema, []byte) {
	b.Helper()
	cols := make([]TypeID, 17)
	values := make([]any, 17)
	for i := range cols {
		cols[i] = TypeVarchar
		values[i] = "value-0000-00"
	}
	schema := RowSchema{Columns: cols}
	buf := make([]byte, 512)
	n, err := EncodeRow(buf, schema, values, nil)
	if err != nil {
		b.Fatal(err)
	}
	return schema, buf[:n]
}
