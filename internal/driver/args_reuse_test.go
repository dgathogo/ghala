package driver

import (
	"database/sql/driver"
	"errors"
	"testing"

	"ghala.dev/internal/db"
)

func TestConvertNamedValuesInto(t *testing.T) {
	var buf [8]any

	// Zero args.
	if got, err := convertNamedValuesInto(nil, &buf); err != nil || got != nil {
		t.Fatalf("nil args: got=%v err=%v, want nil, nil", got, err)
	}

	// <= 8 sequential positional reuses buf without allocating.
	seq := make([]driver.NamedValue, 5)
	for i := range seq {
		seq[i] = driver.NamedValue{Ordinal: i + 1, Value: int64(i * 10)}
	}
	got, err := convertNamedValuesInto(seq, &buf)
	if err != nil {
		t.Fatalf("sequential <=8: %v", err)
	}
	if len(got) != 5 || &got[0] != &buf[0] {
		t.Fatalf("expected stack buffer reuse for 5 sequential args")
	}
	for i := range 5 {
		if got[i] != int64(i*10) {
			t.Fatalf("got[%d] = %v, want %d", i, got[i], i*10)
		}
	}

	// <= 8 out-of-order positional reuses buf and sorts by ordinal.
	ooo := []driver.NamedValue{
		{Ordinal: 3, Value: "c"},
		{Ordinal: 1, Value: "a"},
		{Ordinal: 2, Value: "b"},
	}
	got, err = convertNamedValuesInto(ooo, &buf)
	if err != nil {
		t.Fatalf("out-of-order <=8: %v", err)
	}
	if &got[0] != &buf[0] || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("unexpected out-of-order result: %v", got)
	}

	// > 8 positional allocates cleanly for both sequential and out-of-order.
	large := make([]driver.NamedValue, 10)
	for i := range large {
		large[i] = driver.NamedValue{Ordinal: i + 1, Value: int64(i)}
	}
	got, err = convertNamedValuesInto(large, &buf)
	if err != nil || len(got) != 10 || got[9] != int64(9) {
		t.Fatalf("sequential >8: got=%v err=%v", got, err)
	}
	large[0], large[9] = large[9], large[0]
	got, err = convertNamedValuesInto(large, &buf)
	if err != nil || len(got) != 10 || got[0] != int64(0) || got[9] != int64(9) {
		t.Fatalf("out-of-order >8: got=%v err=%v", got, err)
	}

	// Duplicate, mixed Ordinal 0, sparse, negative, overflow, and named cases.
	mixed, err := convertNamedValuesInto([]driver.NamedValue{
		{Ordinal: 1, Value: "a"},
		{Ordinal: 0, Value: "b"},
		{Ordinal: 3, Value: "c"},
	}, &buf)
	if err != nil || len(mixed) != 3 || mixed[0] != "a" || mixed[1] != "b" || mixed[2] != "c" {
		t.Fatalf("mixed zero ordinal valid: got=%v err=%v", mixed, err)
	}
	if _, err := convertNamedValuesInto([]driver.NamedValue{
		{Ordinal: 0, Value: 1},
		{Ordinal: 1, Value: 2},
	}, &buf); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("mixed zero ordinal duplicate err = %v, want ErrInvalidArgument", err)
	}
	if _, err := convertNamedValuesInto([]driver.NamedValue{
		{Ordinal: -1, Value: 1},
	}, &buf); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("negative ordinal err = %v, want ErrInvalidArgument", err)
	}
	if _, err := convertNamedValuesInto([]driver.NamedValue{
		{Ordinal: db.MaxParamIndex + 1, Value: 1},
	}, &buf); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("overflow ordinal err = %v, want ErrInvalidArgument", err)
	}
	if _, err := convertNamedValuesInto([]driver.NamedValue{
		{Ordinal: 2, Value: 1},
		{Ordinal: 2, Value: 2},
	}, &buf); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("duplicate ordinal err = %v, want ErrInvalidArgument", err)
	}
	if _, err := convertNamedValuesInto([]driver.NamedValue{
		{Ordinal: 3, Value: 1},
	}, &buf); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("sparse ordinal err = %v, want ErrInvalidArgument", err)
	}
	named, err := convertNamedValuesInto([]driver.NamedValue{
		{Name: "id", Value: int64(42)},
	}, &buf)
	if err != nil || len(named) != 1 {
		t.Fatalf("named args: got=%v err=%v", named, err)
	}
	if np, ok := named[0].(db.NamedParam); !ok || np.Name != "id" || np.Value != int64(42) {
		t.Fatalf("unexpected named param: %#v", named[0])
	}
}
