package encoding

import (
	"testing"
)

func BenchmarkEncodeInt(b *testing.B) {
	buf := make([]byte, IntSize)
	val := int64(9876543210123456)

	b.ReportAllocs()
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeTimestampTZ(buf)
		if err != nil || v != tz {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeDecimal(b *testing.B) {
	buf := make([]byte, DecimalSize)
	dec := Decimal{Unscaled: 1234567890, Scale: 4}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeDecimal(buf, dec); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeDecimal(b *testing.B) {
	buf := make([]byte, DecimalSize)
	dec := Decimal{Unscaled: 1234567890, Scale: 4}
	_ = EncodeDecimal(buf, dec)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		v, err := DecodeDecimal(buf)
		if err != nil || v != dec {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeJSONB(b *testing.B) {
	raw := []byte(
		`{"id": 42, "name": "ZenithDB", "active": true, "tags": ["db", "storage", "sql"], "meta": {"v": 1}}`,
	)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := EncodeJSONB(raw)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSONBToJSON(b *testing.B) {
	raw := []byte(
		`{"id": 42, "name": "ZenithDB", "active": true, "tags": ["db", "storage", "sql"], "meta": {"v": 1}}`,
	)
	bin, err := EncodeJSONB(raw)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := JSONBToJSON(bin)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSONBGet(b *testing.B) {
	raw := []byte(
		`{"active": true, "id": 42, "meta": {"v": 1}, "name": "ZenithDB", "tags": ["db", "storage", "sql"]}`,
	)
	bin, err := EncodeJSONB(raw)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		val, err := JSONBGet(bin, "name")
		if err != nil || len(val) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSONBGetIndex(b *testing.B) {
	raw := []byte(`["one", "two", "three", "four", "five", "six", "seven", "eight"]`)
	bin, err := EncodeJSONB(raw)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		val, err := JSONBGetIndex(bin, 4)
		if err != nil || len(val) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeJSONBColumn(b *testing.B) {
	raw := []byte(`{"id": 42, "name": "ZenithDB", "active": true}`)
	dst := make([]byte, 256)

	b.ReportAllocs()
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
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
	b.ResetTimer()
	for b.Loop() {
		_, _, err := DecodeVarcharBytes(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeBlob(b *testing.B) {
	data := []byte("ZenithDB raw binary blob benchmark payload 1234567890")
	needed := BlobEncodedSize(data)
	buf := make([]byte, needed)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := EncodeBlob(buf, data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeBlob(b *testing.B) {
	data := []byte("ZenithDB raw binary blob benchmark payload 1234567890")
	needed := BlobEncodedSize(data)
	buf := make([]byte, needed)
	_, _ = EncodeBlob(buf, data)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, err := DecodeBlob(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeBlobZeroCopy(b *testing.B) {
	data := []byte("ZenithDB raw binary blob benchmark payload 1234567890")
	needed := BlobEncodedSize(data)
	buf := make([]byte, needed)
	_, _ = EncodeBlob(buf, data)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, err := DecodeBlobZeroCopy(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBlobToBase64(b *testing.B) {
	data := []byte("ZenithDB raw binary blob benchmark payload 1234567890")

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s := BlobToBase64(data)
		if len(s) == 0 {
			b.Fatal("unexpected empty base64 output")
		}
	}
}

func BenchmarkDecodeBlobBase64(b *testing.B) {
	b64 := "WmVuaXRoREIgcmF3IGJpbmFyeSBibG9iIGJlbmNobWFyayBwYXlsb2FkIDEyMzQ1Njc4OTA="

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := DecodeBlobBase64(b64)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeBlobBase64To(b *testing.B) {
	b64 := "WmVuaXRoREIgcmF3IGJpbmFyeSBibG9iIGJlbmNobWFyayBwYXlsb2FkIDEyMzQ1Njc4OTA="
	dst := make([]byte, Base64DecodedLen(b64))

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := DecodeBlobBase64To(dst, b64)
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
	b.ResetTimer()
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

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, err := DecodeRow(rowBytes, schema)
		if err != nil {
			b.Fatal(err)
		}
	}
}
