package db

import (
	"reflect"
	"sync"
	"testing"
)

func TestStructPlanCache_BoundedLRUAndConcurrency(t *testing.T) {
	ctx := t.Context()
	d, err := Open(ctx, ":memory:", Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table kv { id = int primary_key, v = int not_null }
		insert kv [{ id = 1, v = 42 }]
	`); err != nil {
		t.Fatalf("setup: %v", err)
	}

	baseType := reflect.TypeFor[int64]()
	totalDistinct := maxStructPlanCacheEntries + 64
	for i := range totalDistinct {
		st := reflect.StructOf([]reflect.StructField{
			{
				Name: "ID",
				Type: baseType,
				Tag:  `ghala:"id"`,
			},
			{
				Name: "Val",
				Type: baseType,
				Tag:  `ghala:"v"`,
			},
			{
				// Unique extra field so every StructOf produces a distinct reflect.Type.
				Name: "Pad",
				Type: reflect.ArrayOf(i+1, reflect.TypeFor[byte]()),
				Tag:  `ghala:"-"`,
			},
		})
		dst := reflect.New(st).Interface()
		rows, qerr := d.Query(ctx, `from kv | filter id == 1`)
		if qerr != nil {
			t.Fatalf("Query dynamic %d: %v", i, qerr)
		}
		if !rows.Next() {
			_ = rows.Close()
			t.Fatalf("Next dynamic %d: expected row, err=%v", i, rows.Err())
		}
		if err := rows.ScanStruct(dst); err != nil {
			_ = rows.Close()
			t.Fatalf("ScanStruct dynamic %d: %v", i, err)
		}
		_ = rows.Close()
		rv := reflect.ValueOf(dst).Elem()
		if rv.Field(0).Int() != 1 || rv.Field(1).Int() != 42 {
			t.Fatalf("dynamic %d got (%d,%d), want (1,42)", i, rv.Field(0).Int(), rv.Field(1).Int())
		}
	}

	if got := structPlanCacheLen(); got > maxStructPlanCacheEntries {
		t.Fatalf("structPlanCacheLen() = %d, want <= %d", got, maxStructPlanCacheEntries)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			type row struct {
				ID int64 `ghala:"id"`
				V  int64 `ghala:"v"`
			}
			for range 25 {
				rows, qerr := d.Query(ctx, `from kv | filter id == 1`)
				if qerr != nil {
					t.Errorf("goroutine %d Query: %v", g, qerr)
					return
				}
				if !rows.Next() {
					_ = rows.Close()
					t.Errorf("goroutine %d Next: err=%v", g, rows.Err())
					return
				}
				var r row
				if err := rows.ScanStruct(&r); err != nil {
					_ = rows.Close()
					t.Errorf("goroutine %d ScanStruct: %v", g, err)
					return
				}
				_ = rows.Close()
				if r.ID != 1 || r.V != 42 {
					t.Errorf("goroutine %d unexpected row: %+v", g, r)
					return
				}
			}
		})
	}
	wg.Wait()
}
