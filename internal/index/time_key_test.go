package index

import (
	"bytes"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract: time-of-day index keys are 8-byte big-endian nanos-since-midnight
// with the sign bit flipped (mirroring the int64 encoding), so byte order
// preserves clock order.

func TestEncodeIndexKey_TimeOfDayOrdering(t *testing.T) {
	meta := KeyMeta{Name: "t", TypeID: encoding.TypeTime}

	encode := func(nanos int64) []byte {
		t.Helper()
		key, _, err := EncodeIndexKey(meta, encoding.TimeOfDay{Nanos: nanos})
		if err != nil {
			t.Fatalf("EncodeIndexKey(%d): %v", nanos, err)
		}
		if len(key) != 8 {
			t.Fatalf("key length = %d, want 8", len(key))
		}
		return key
	}

	dawn := encode(6 * 3600e9)
	noon := encode(12 * 3600e9)
	dusk := encode(18 * 3600e9)

	if bytes.Compare(dawn, noon) >= 0 {
		t.Error("dawn must order before noon")
	}
	if bytes.Compare(noon, dusk) >= 0 {
		t.Error("noon must order before dusk")
	}
	if !bytes.Equal(encode(12*3600e9), noon) {
		t.Error("equal times must produce equal keys")
	}
	if _, _, err := EncodeIndexKey(meta, "12:00:00"); err == nil {
		t.Error("string value must be rejected: the caller converts, not the key encoder")
	}
}

// Cross-type coercion at the key seam: a time column's key accepts a
// time.Time operand (the clock the value itself carries).
func TestEncodeIndexKey_TimeOfDayCoercion(t *testing.T) {
	meta := KeyMeta{Name: "t", TypeID: encoding.TypeTime}

	fromTime, _, err := EncodeIndexKey(meta, time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("time key from time.Time: %v", err)
	}
	fromTod, _, err := EncodeIndexKey(meta, encoding.TimeOfDay{Nanos: 12 * 3600e9})
	if err != nil {
		t.Fatalf("time key from TimeOfDay: %v", err)
	}
	if !bytes.Equal(fromTime, fromTod) {
		t.Error("a time.Time operand must key as the clock it carries")
	}

	// An offset value keys as its own wall clock.
	fromParis, _, err := EncodeIndexKey(meta, time.Date(2026, 9, 15, 14, 0, 0, 0, time.FixedZone("", 2*3600)))
	if err != nil {
		t.Fatalf("time key from offset time.Time: %v", err)
	}
	fromParisTod, _, err := EncodeIndexKey(meta, encoding.TimeOfDay{Nanos: 14 * 3600e9})
	if err != nil {
		t.Fatalf("time key from TimeOfDay: %v", err)
	}
	if !bytes.Equal(fromParis, fromParisTod) {
		t.Error("an offset time.Time must key as its own wall clock")
	}
}
