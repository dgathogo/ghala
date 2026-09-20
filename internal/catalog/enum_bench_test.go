package catalog

import (
	"testing"
)

func BenchmarkEnumType_AddEnumType(b *testing.B) {
	values := []string{"red", "green", "blue", "yellow", "purple"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		c := NewCatalog()
		if _, err := c.AddEnumType("color", values); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEnumType_EnumValueIndex(b *testing.B) {
	c := NewCatalog()
	enum, err := c.AddEnumType("status", []string{"active", "inactive", "pending", "archived"})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		idx, err := c.EnumValueIndex(enum.EnumID, "pending")
		if err != nil || idx != 2 {
			b.Fatal(err)
		}
	}
}

func BenchmarkEnumType_EnumValueByIndex(b *testing.B) {
	c := NewCatalog()
	enum, err := c.AddEnumType("status", []string{"active", "inactive", "pending", "archived"})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		val, err := c.EnumValueByIndex(enum.EnumID, 2)
		if err != nil || val != "pending" {
			b.Fatal(err)
		}
	}
}

func BenchmarkEnumType_EncodeDecode(b *testing.B) {
	buf := make([]byte, EnumSize)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := EncodeEnum(buf, 42, 7); err != nil {
			b.Fatal(err)
		}
		enumID, valueIndex, err := DecodeEnum(buf)
		if err != nil || enumID != 42 || valueIndex != 7 {
			b.Fatal(err)
		}
	}
}
