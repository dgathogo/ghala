package index

import (
	"bytes"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract: date index keys are 4-byte big-endian day counts with the sign
// bit flipped, so byte order preserves chronological order across the epoch
// (pre-1970 dates order before post-1970 dates).

func TestEncodeIndexKey_DateOrdering(t *testing.T) {
	meta := KeyMeta{Name: "day", TypeID: encoding.TypeDate}

	encode := func(days int32) []byte {
		t.Helper()
		key, _, err := EncodeIndexKey(meta, encoding.Date{Days: days})
		if err != nil {
			t.Fatalf("EncodeIndexKey(%d): %v", days, err)
		}
		if len(key) != 4 {
			t.Fatalf("key length = %d, want 4", len(key))
		}
		return key
	}

	preEpoch := encode(-719528) // 0001-01-01-ish
	epoch := encode(0)
	post := encode(20711) // 2026-09-15

	if bytes.Compare(preEpoch, epoch) >= 0 {
		t.Error("pre-epoch date must order before the epoch")
	}
	if bytes.Compare(epoch, post) >= 0 {
		t.Error("epoch must order before a later date")
	}

	// Equal days produce equal keys; a non-temporal value is a loud error.
	if !bytes.Equal(encode(20711), post) {
		t.Error("equal days must produce equal keys")
	}
	if _, _, err := EncodeIndexKey(meta, "2026-09-15"); err == nil {
		t.Error("string value must be rejected: the caller converts, not the key encoder")
	}
}

// Cross-type coercion at the key seam: a timestamp column's key accepts a
// Date operand (the date means midnight UTC), and a date column's key
// accepts a TimestampTZ operand (truncated to its UTC day).
func TestEncodeIndexKey_TemporalCoercion(t *testing.T) {
	tsMeta := KeyMeta{Name: "at", TypeID: encoding.TypeTimestampTZ}
	midnight := encoding.TimestampTZFromTime(
		time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC),
	)

	fromDate, _, err := EncodeIndexKey(tsMeta, encoding.Date{Days: 20711})
	if err != nil {
		t.Fatalf("timestamp key from Date: %v", err)
	}
	fromTS, _, err := EncodeIndexKey(tsMeta, midnight)
	if err != nil {
		t.Fatalf("timestamp key from TimestampTZ: %v", err)
	}
	if !bytes.Equal(fromDate, fromTS) {
		t.Error("a Date operand must key as its midnight-UTC instant")
	}

	dayMeta := KeyMeta{Name: "day", TypeID: encoding.TypeDate}
	fromTS2, _, err := EncodeIndexKey(dayMeta, encoding.TimestampTZFromTime(
		time.Date(2026, 9, 15, 23, 0, 0, 0, time.UTC),
	))
	if err != nil {
		t.Fatalf("date key from TimestampTZ: %v", err)
	}
	fromDay, _, err := EncodeIndexKey(dayMeta, encoding.Date{Days: 20711})
	if err != nil {
		t.Fatalf("date key from Date: %v", err)
	}
	if !bytes.Equal(fromTS2, fromDay) {
		t.Error("a TimestampTZ operand must key as its own calendar day")
	}

	// An offset timestamp keys as the wall-clock day its offset declares:
	// 00:30 +02:00 on the 16th is the 16th, though its UTC instant is the
	// 15th.
	fromParis, _, err := EncodeIndexKey(dayMeta, encoding.TimestampTZ{
		Nanos:         encoding.TimestampTZFromTime(time.Date(2026, 9, 15, 22, 30, 0, 0, time.UTC)).Nanos,
		OffsetMinutes: 120,
	})
	if err != nil {
		t.Fatalf("date key from offset TimestampTZ: %v", err)
	}
	fromParisDay, _, err := EncodeIndexKey(dayMeta, encoding.Date{Days: 20712})
	if err != nil {
		t.Fatalf("date key from Date: %v", err)
	}
	if !bytes.Equal(fromParis, fromParisDay) {
		t.Error("an offset timestamp must key as its own wall-clock day")
	}
}
