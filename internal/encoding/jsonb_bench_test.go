package encoding

import (
	"testing"
)

func BenchmarkEncodeJSONB(b *testing.B) {
	raw := []byte(`{"id": 42, "name": "ZenithDB", "active": true, "tags": ["db", "storage", "sql"], "meta": {"v": 1}}`)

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
	raw := []byte(`{"id": 42, "name": "ZenithDB", "active": true, "tags": ["db", "storage", "sql"], "meta": {"v": 1}}`)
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
	raw := []byte(`{"active": true, "id": 42, "meta": {"v": 1}, "name": "ZenithDB", "tags": ["db", "storage", "sql"]}`)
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
