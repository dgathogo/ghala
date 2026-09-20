package page

import (
	"testing"
)

func BenchmarkVarTuple_Encode(b *testing.B) {
	vt := NewVarTuple(10)
	for i := range 10 {
		vt.SetEndOffset(i, uint16((i+1)*10))
	}
	buf := make([]byte, vt.HeaderSize())

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := vt.Encode(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVarTuple_Decode(b *testing.B) {
	vt := NewVarTuple(10)
	for i := range 10 {
		vt.SetEndOffset(i, uint16((i+1)*10))
	}
	buf := make([]byte, vt.HeaderSize())
	_ = vt.Encode(buf)

	var decoded VarTuple
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := decoded.Decode(buf, 10); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVarTuple_FieldLength(b *testing.B) {
	vt := NewVarTuple(10)
	for i := range 10 {
		vt.SetEndOffset(i, uint16((i+1)*10))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = vt.FieldLength(5)
	}
}
