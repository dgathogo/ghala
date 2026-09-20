package encoding

import (
	"strings"
	"testing"
)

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
		if !strings.HasPrefix(s, "Wm") {
			b.Fatal("unexpected base64 output")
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
