package page

import (
	"testing"
)

func TestBufferPool(t *testing.T) {
	buf := GetBuffer()
	if len(buf) != PageSize {
		t.Fatalf("expected buffer length %d, got %d", PageSize, len(buf))
	}
	// Zero out check
	buf[0] = 0xFF
	PutBuffer(buf)

	buf2 := GetBuffer()
	defer PutBuffer(buf2)
	if len(buf2) != PageSize {
		t.Fatalf("expected buffer length %d, got %d", PageSize, len(buf2))
	}
	if buf2[0] != 0 {
		t.Fatalf("expected buffer to be zero-cleared on get, got %d", buf2[0])
	}

	// Test nil PutBuffer
	PutBuffer(nil)
}
