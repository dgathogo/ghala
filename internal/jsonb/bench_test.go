package jsonb

import "testing"

func BenchmarkEncode(b *testing.B) {
	raw := []byte(
		`{"id": 42, "name": "ZenithDB", "active": true, "tags": ["db", "storage", "sql"], "meta": {"v": 1}}`,
	)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := Encode(raw)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkToJSON(b *testing.B) {
	raw := []byte(
		`{"id": 42, "name": "ZenithDB", "active": true, "tags": ["db", "storage", "sql"], "meta": {"v": 1}}`,
	)
	bin, err := Encode(raw)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := ToJSON(bin)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGet(b *testing.B) {
	raw := []byte(
		`{"active": true, "id": 42, "meta": {"v": 1}, "name": "ZenithDB", "tags": ["db", "storage", "sql"]}`,
	)
	bin, err := Encode(raw)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		val, err := Get(bin, "name")
		if err != nil || len(val) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkGetIndex(b *testing.B) {
	raw := []byte(`["one", "two", "three", "four", "five", "six", "seven", "eight"]`)
	bin, err := Encode(raw)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		val, err := GetIndex(bin, 4)
		if err != nil || len(val) == 0 {
			b.Fatal(err)
		}
	}
}
