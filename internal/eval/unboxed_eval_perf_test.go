package eval

import (
	"errors"
	"math"
	"sync"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const aggHashSeed uint64 = 0x9e3779b97f4a7c15

func TestMemoryBatcher_TightBudgetConcurrencyAndRelease(t *testing.T) {
	parent := NewMemoryAccount(8192, nil)
	var b MemoryBatcher
	b.Init(parent)

	// Tight budget must never false-fail even when parent has limited slack.
	for range 100 {
		if err := b.Reserve(64); err != nil {
			t.Fatalf("Reserve(64) unexpected error at used=%d: %v", b.Used(), err)
		}
	}
	if b.Used() != 6400 {
		t.Fatalf("b.Used() = %d, want 6400", b.Used())
	}

	// Reserving up to exact remaining limit succeeds after FlushUnused.
	b.FlushUnused()
	if parent.Used() != 6400 {
		t.Fatalf("after FlushUnused parent.Used() = %d, want 6400", parent.Used())
	}
	for range 28 {
		if err := b.Reserve(64); err != nil {
			t.Fatalf("exact tail Reserve(64) failed: %v", err)
		}
	}
	if err := b.Reserve(1); !errors.Is(err, ErrMemoryLimitExceeded) {
		t.Fatalf("expected ErrMemoryLimitExceeded, got %v", err)
	}
	b.ReleaseAll()
	if parent.Used() != 0 || b.Used() != 0 {
		t.Fatalf("leak after ReleaseAll: parent=%d batch=%d", parent.Used(), b.Used())
	}

	// Concurrent sibling batchers under shared parent account.
	shared := NewMemoryAccount(256<<10, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var lb MemoryBatcher
			lb.Init(shared)
			for i := range 200 {
				if err := lb.Reserve(128); err != nil {
					t.Errorf("concurrent Reserve %d: %v", i, err)
					return
				}
			}
			if err := lb.Reallocate(200*128, 1024); err != nil {
				t.Errorf("concurrent Reallocate shrink: %v", err)
			}
			lb.ReleaseAll()
		})
	}
	wg.Wait()
	if shared.Used() != 0 {
		t.Fatalf("concurrent shared leak: %d", shared.Used())
	}
}

func TestVectorOps_HashAndCompareParityAllTypes(t *testing.T) {
	mem := NewMemoryAccount(DefaultWorkMemBytes, nil)
	ts1, _ := record.TimestampValue(1700000000, 123)
	ts2, _ := record.TimestampValue(1700000000, 456)
	tm1, _ := record.TimeValue(1000)
	tm2, _ := record.TimeValue(2000)
	jb1, _ := jsonb.Encode([]byte(`{"a":1}`))
	jb2, _ := jsonb.Encode([]byte(`{"a":2}`))
	j1, _ := record.JSONBValue(jb1)
	j2, _ := record.JSONBValue(jb2)
	s1 := record.StructValue([]record.Value{record.NullValue(), record.IntValue(1)})
	s2 := record.StructValue([]record.Value{record.NullValue(), record.IntValue(2)})

	schema := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeFloat, Nullable: true},
		{Type: record.TypeBool, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeBlob, Nullable: true},
		{Type: record.TypeDate, Nullable: true},
		{Type: record.TypeTime, Nullable: true},
		{Type: record.TypeTimestamp, Nullable: true},
		{Type: record.TypeUUID, Nullable: true},
		{Type: record.TypeEnum, Nullable: true, EnumID: 7},
		{Type: record.TypeJSON, Nullable: true},
		{Type: record.TypeStruct, Nullable: true, StructFields: []ColumnType{
			{Type: record.TypeInt, Nullable: true},
			{Type: record.TypeInt, Nullable: true},
		}},
	}
	ch, err := NewChunk(schema, 4, mem)
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()

	rows := [][]record.Value{
		{
			record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue(),
			record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue(),
			record.NullValue(), record.NullValue(), record.NullValue(), record.NullValue(),
		},
		{
			record.IntValue(10), record.FloatValue(math.Copysign(0, -1)), record.BoolValue(false),
			record.TextValue("alpha"), record.BlobValue([]byte{1, 2}), record.DateValue(10),
			tm1, ts1, record.UUIDValue([16]byte{1}), record.EnumValue(1), j1, s1,
		},
		{
			record.IntValue(20), record.FloatValue(math.NaN()), record.BoolValue(true),
			record.TextValue("beta"), record.BlobValue([]byte{1, 3}), record.DateValue(20),
			tm2, ts2, record.UUIDValue([16]byte{2}), record.EnumValue(2), j2, s2,
		},
	}
	for _, r := range rows {
		if err := ch.AppendRow(r); err != nil {
			t.Fatal(err)
		}
	}

	optsList := []valcmp.OrderOptions{
		{NullsFirst: false, Desc: false, LeftEnumID: 7, RightEnumID: 7},
		{NullsFirst: false, Desc: true, LeftEnumID: 7, RightEnumID: 7},
		{NullsFirst: true, Desc: false, LeftEnumID: 7, RightEnumID: 7},
		{NullsFirst: true, Desc: true, LeftEnumID: 7, RightEnumID: 7},
	}
	for c, vec := range ch.Cols {
		for i := range rows {
			hvWant, err := valcmp.HashValue(aggHashSeed, vec.GetValue(i))
			if err != nil {
				t.Fatal(err)
			}
			hvGot, err := HashVectorRow(aggHashSeed, vec, i)
			if err != nil {
				t.Fatalf("col %d row %d hashVectorRow: %v", c, i, err)
			}
			if hvGot != hvWant {
				t.Fatalf("col %d row %d hash=%#x, want %#x", c, i, hvGot, hvWant)
			}

			for j := range rows {
				for _, opts := range optsList {
					want, werr := valcmp.CompareOrder(vec.GetValue(i), vec.GetValue(j), opts)
					got, gerr := CompareVectorRows(vec, i, vec, j, opts)
					if (werr != nil) != (gerr != nil) || got != want {
						t.Fatalf("compareVectorRows col %d (%d vs %d, %+v) = (%d,%v), want (%d,%v)",
							c, i, j, opts, got, gerr, want, werr)
					}
					gotVal, vErr := CompareVectorRowToValue(vec, i, vec.GetValue(j), opts)
					if (werr != nil) != (vErr != nil) || gotVal != want {
						t.Fatalf("compareVectorRowToValue col %d (%d vs %d, %+v) = (%d,%v), want (%d,%v)",
							c, i, j, opts, gotVal, vErr, want, werr)
					}
				}
			}
		}
	}

	// Cross-type Int vs Float comparison parity and Enum mismatch rejection.
	iv, fv := ch.Cols[0], ch.Cols[1]
	for i := range rows {
		for j := range rows {
			for _, opts := range optsList {
				want, _ := valcmp.CompareOrder(iv.GetValue(i), fv.GetValue(j), opts)
				got, err := CompareVectorRows(iv, i, fv, j, opts)
				if err != nil || got != want {
					t.Fatalf("cross Int/Float (%d vs %d, %+v) = (%d,%v), want %d", i, j, opts, got, err, want)
				}
			}
		}
	}
	if _, err := CompareVectorRows(ch.Cols[9], 1, ch.Cols[9], 2, valcmp.OrderOptions{
		LeftEnumID: 1, RightEnumID: 2,
	}); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("expected ErrTypeMismatch on mismatched enum IDs, got %v", err)
	}
}
