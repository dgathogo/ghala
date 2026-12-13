package ghala

import (
	"database/sql/driver"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"
)

type testUUIDScanner struct {
	raw   string
	calls int
}

func (s *testUUIDScanner) Scan(src any) error {
	s.calls++
	switch v := src.(type) {
	case string:
		s.raw = v
		return nil
	case []byte:
		s.raw = string(v)
		return nil
	case nil:
		s.raw = ""
		return nil
	default:
		return ErrInvalidArgument
	}
}

func TestStructPlanCache_BoundedLRUAndConcurrency(t *testing.T) {
	ctx := t.Context()
	d, err := Open(":memory:")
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
		if err := d.QueryRow(ctx, `from kv | filter id == 1`).ScanStruct(dst); err != nil {
			t.Fatalf("ScanStruct dynamic %d: %v", i, err)
		}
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
				var r row
				if err := d.QueryRow(ctx, `from kv | filter id == 1`).ScanStruct(&r); err != nil {
					t.Errorf("goroutine %d ScanStruct: %v", g, err)
					return
				}
				if r.ID != 1 || r.V != 42 {
					t.Errorf("goroutine %d unexpected row: %+v", g, r)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestScanStruct_DirectVectorParityAllTypesAndEdgeCases(t *testing.T) {
	ctx := t.Context()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create enum Status { draft = 0, active = 1, archived = 2 }
		create type Meta = { note = text, score = float }
		create table items {
			id = int primary_key,
			ok = bool not_null,
			ratio = float not_null,
			name = text,
			raw = blob,
			doc = json,
			uid = uuid,
			day = date,
			tod = time,
			ts = timestamp,
			status = Status not_null,
			meta = Meta
		}
		insert items [
			{
				id = 1,
				ok = true,
				ratio = 3.25,
				name = "alpha",
				raw = x"616263",
				doc = "{\"k\":7}",
				uid = "550e8400-e29b-41d4-a716-446655440000",
				day = "2026-04-05",
				tod = "12:30:45",
				ts = "2026-04-05T12:30:45Z",
				status = Status.active,
				meta.note = "first",
				meta.score = 9.5
			},
			{
				id = 2,
				ok = false,
				ratio = 1.5,
				name = null,
				raw = null,
				doc = null,
				uid = null,
				day = null,
				tod = null,
				ts = null,
				status = Status.archived,
				meta = null
			}
		]
	`); err != nil {
		t.Fatalf("DDL/insert: %v", err)
	}

	type meta struct {
		Note  string  `ghala:"note"`
		Score float64 `ghala:"score"`
	}
	type full struct {
		ID     int64          `ghala:"id"`
		OK     bool           `ghala:"ok"`
		Ratio  float64        `ghala:"ratio"`
		Name   *string        `ghala:"name"`
		Raw    []byte         `ghala:"raw"`
		Doc    any            `ghala:"doc"`
		UID    *[16]byte      `ghala:"uid"`
		Day    *time.Time     `ghala:"day"`
		TOD    *time.Duration `ghala:"tod"`
		TS     *time.Time     `ghala:"ts"`
		Status int16          `ghala:"status"`
		Meta   *meta          `ghala:"meta"`
		extra  int
	}

	rows, err := d.Query(ctx, `from items | sort id`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		t.Fatalf("row 1 missing: %v", rows.Err())
	}
	var r1 full
	r1.extra = 99
	if err := rows.ScanStruct(&r1); err != nil {
		t.Fatalf("ScanStruct row 1: %v", err)
	}
	if r1.ID != 1 || !r1.OK || r1.Ratio != 3.25 || r1.Name == nil || *r1.Name != "alpha" {
		t.Fatalf("row 1 scalar mismatch: %+v", r1)
	}
	if string(r1.Raw) != "abc" {
		t.Fatalf("row 1 raw = %q, want abc", r1.Raw)
	}
	docBytes, ok := r1.Doc.([]byte)
	if !ok || string(docBytes) != `{"k": 7}` {
		t.Fatalf("row 1 json doc = %#v (%T)", r1.Doc, r1.Doc)
	}
	wantUID := [16]byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}
	if r1.UID == nil || *r1.UID != wantUID {
		t.Fatalf("row 1 UID = %v, want %x", r1.UID, wantUID)
	}
	if r1.Day == nil || !r1.Day.Equal(time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("row 1 Day = %v", r1.Day)
	}
	wantTOD := 12*time.Hour + 30*time.Minute + 45*time.Second
	if r1.TOD == nil || *r1.TOD != wantTOD {
		t.Fatalf("row 1 TOD = %v, want %v", r1.TOD, wantTOD)
	}
	wantTS := time.Date(2026, 4, 5, 12, 30, 45, 0, time.UTC)
	if r1.TS == nil || !r1.TS.Equal(wantTS) {
		t.Fatalf("row 1 TS = %v, want %v", r1.TS, wantTS)
	}
	if r1.Status != 1 || r1.Meta == nil || r1.Meta.Note != "first" || r1.Meta.Score != 9.5 || r1.extra != 99 {
		t.Fatalf("row 1 meta/status mismatch: %+v", r1)
	}

	// Mutating scanned Raw slice must not affect engine state; advancing Next must keep r1.Raw valid.
	savedRaw := slices.Clone(r1.Raw)
	r1.Raw[0] = 'X'

	if !rows.Next() {
		t.Fatalf("row 2 missing: %v", rows.Err())
	}
	var r2 full
	if err := rows.ScanStruct(&r2); err != nil {
		t.Fatalf("ScanStruct row 2: %v", err)
	}
	if r2.ID != 2 || r2.OK ||
		r2.Name != nil || r2.Raw != nil || r2.Doc != nil ||
		r2.UID != nil || r2.Day != nil || r2.TOD != nil ||
		r2.TS != nil || r2.Meta != nil || r2.Status != 2 {
		t.Fatalf("row 2 mismatch: %+v", r2)
	}
	if string(savedRaw) != "abc" {
		t.Fatalf("unexpected savedRaw mutation: %q", savedRaw)
	}
	// Verify Row()/ScanDriverRow() still work lazily after Next() without prior Scan/ScanStruct.
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}

	drvRows, err := d.Query(ctx, `from items | sort id | select { id, name, raw, doc, uid, status }`)
	if err != nil {
		t.Fatalf("Query drvRows: %v", err)
	}
	defer func() { _ = drvRows.Close() }()
	if !drvRows.Next() {
		t.Fatalf("drvRows row 1 missing")
	}
	drvVals := make([]driver.Value, 6)
	if err := drvRows.rows.ScanDriverRow(drvVals); err != nil {
		t.Fatalf("ScanDriverRow: %v", err)
	}
	if drvVals[0] != int64(1) || drvVals[1] != "alpha" || string(drvVals[2].([]byte)) != "abc" {
		t.Fatalf("ScanDriverRow vals = %#v", drvVals)
	}
	if b, ok := drvVals[3].([]byte); !ok || string(b) != `{"k": 7}` {
		t.Fatalf("ScanDriverRow json = %#v", drvVals[3])
	}
	if _, ok := drvVals[4].([]byte); !ok || len(drvVals[4].([]byte)) != 16 {
		t.Fatalf("ScanDriverRow uuid = %#v", drvVals[4])
	}
	if drvVals[5] != int64(1) {
		t.Fatalf("ScanDriverRow enum = %#v", drvVals[5])
	}

	// Verify Scan() direct-vector path for non-nullable + nullable scalars + unbound projections.
	scanRows, err := d.Query(ctx, `from items | filter id == 1 | select { id, name, uid, day, tod, ts, status }`)
	if err != nil {
		t.Fatalf("Query scanRows: %v", err)
	}
	defer func() { _ = scanRows.Close() }()
	if !scanRows.Next() {
		t.Fatal("scanRows missing")
	}
	var (
		sID     int64
		sName   string
		sUID    [16]byte
		sDay    time.Time
		sTOD    time.Duration
		sTS     time.Time
		sStatus int16
	)
	if err := scanRows.Scan(&sID, &sName, &sUID, &sDay, &sTOD, &sTS, &sStatus); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if sID != 1 || sName != "alpha" || sUID != wantUID ||
		!sDay.Equal(*r1.Day) || sTOD != wantTOD || !sTS.Equal(wantTS) || sStatus != 1 {
		t.Fatalf("Scan mismatch: id=%d name=%q status=%d", sID, sName, sStatus)
	}

	// Verify sql.Scanner via both ScanStruct and Scan for UUID.
	var uidStruct struct {
		UID testUUIDScanner `ghala:"uid"`
	}
	if err := d.QueryRow(ctx, `from items | filter id == 1 | select { uid }`).ScanStruct(&uidStruct); err != nil {
		t.Fatalf("ScanStruct sql.Scanner: %v", err)
	}
	if uidStruct.UID.calls != 1 || len(uidStruct.UID.raw) != 16 {
		t.Fatalf("ScanStruct sql.Scanner got calls=%d len=%d", uidStruct.UID.calls, len(uidStruct.UID.raw))
	}
	var uidScan testUUIDScanner
	if err := d.QueryRow(ctx, `from items | filter id == 1 | select { uid }`).Scan(&uidScan); err != nil {
		t.Fatalf("Scan sql.Scanner: %v", err)
	}
	if uidScan.calls != 1 || len(uidScan.raw) != 16 {
		t.Fatalf("Scan sql.Scanner got calls=%d len=%d", uidScan.calls, len(uidScan.raw))
	}

	// Verify NULL into non-pointer struct still errors cleanly via direct-vector path.
	var nonPtrMeta struct {
		Meta meta `ghala:"meta"`
	}
	err = d.QueryRow(ctx, `from items | filter id == 2 | select { meta }`).ScanStruct(&nonPtrMeta)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected error scanning NULL into non-pointer struct")
	}
}

func TestScanStruct_LowAllocCompositeUUIDAndDirectScan(t *testing.T) {
	ctx := t.Context()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create enum Kind { a = 0, b = 1 }
		create type Vec = { x = float, y = float }
		create table events {
			id = int primary_key,
			ok = bool not_null,
			uid = uuid not_null,
			kind = Kind not_null,
			vec = Vec not_null,
			unused = text not_null
		}
		insert events [
			{ id = 1, ok = true, uid = "550e8400-e29b-41d4-a716-446655440001", kind = Kind.a, vec.x = 1.5, vec.y = 2.5, unused = "skip-me-1" },
			{ id = 2, ok = false, uid = "550e8400-e29b-41d4-a716-446655440002", kind = Kind.b, vec.x = 3.5, vec.y = 4.5, unused = "skip-me-2" }
		]
	`); err != nil {
		t.Fatalf("setup: %v", err)
	}

	type vec2 struct {
		X float64 `ghala:"x"`
		Y float64 `ghala:"y"`
	}
	type eventRow struct {
		ID   int64    `ghala:"id"`
		OK   bool     `ghala:"ok"`
		UID  [16]byte `ghala:"uid"`
		Kind int16    `ghala:"kind"`
		Vec  vec2     `ghala:"vec"`
	}

	// Select all columns including unused text column; ScanStruct into eventRow skips unused column completely.
	rows, err := d.Query(ctx, `from events | sort id`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		t.Fatal("missing row 1")
	}
	var out eventRow
	if err := rows.ScanStruct(&out); err != nil {
		t.Fatalf("warmup ScanStruct: %v", err)
	}
	if !rows.Next() {
		t.Fatal("missing row 2")
	}

	allocs := testing.AllocsPerRun(100, func() {
		if err := rows.ScanStruct(&out); err != nil {
			t.Fatalf("steady ScanStruct: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ScanStruct UUID+composite+unbound-text allocs = %.1f, want 0", allocs)
	}
	if out.ID != 2 || out.OK || out.Kind != 1 || out.Vec.X != 3.5 || out.Vec.Y != 4.5 || out.UID[15] != 0x02 {
		t.Fatalf("unexpected eventRow: %+v", out)
	}

	// Verify Context / Rows.Scan zero-alloc steady state on scalar + [16]byte columns.
	var (
		sid   int64
		sok   bool
		suid  [16]byte
		skind int16
	)
	srows, err := d.Query(ctx, `from events | filter id == 2 | select { id, ok, uid, kind }`)
	if err != nil {
		t.Fatalf("Query srows: %v", err)
	}
	defer func() { _ = srows.Close() }()
	if !srows.Next() {
		t.Fatal("missing srows")
	}
	if err := srows.Scan(&sid, &sok, &suid, &skind); err != nil {
		t.Fatalf("warmup Scan: %v", err)
	}
	scanAllocs := testing.AllocsPerRun(100, func() {
		if err := srows.Scan(&sid, &sok, &suid, &skind); err != nil {
			t.Fatalf("steady Scan: %v", err)
		}
	})
	if scanAllocs != 0 {
		t.Fatalf("Rows.Scan scalar+UUID allocs = %.1f, want 0", scanAllocs)
	}
	// Multi-row in-chunk Next() + ScanStruct() must not allocate per row via lazy rowBufValid.
	for id := 3; id <= 34; id++ {
		if _, err := d.Exec(
			ctx,
			`insert events [{ id = $1, ok = true, uid = "550e8400-e29b-41d4-a716-446655440003", kind = Kind.a, vec.x = 1.0, vec.y = 2.0, unused = "skip" }]`,
			id,
		); err != nil {
			t.Fatalf("insert %d: %v", id, err)
		}
	}
	var curs [2]*Rows
	for i := range curs {
		cr, qerr := d.Query(ctx, `from events | sort id`)
		if qerr != nil {
			t.Fatalf("Query loopRows %d: %v", i, qerr)
		}
		defer func() { _ = cr.Close() }()
		// Pull first chunk and warm up plan cache on row 1.
		if !cr.Next() {
			t.Fatalf("missing first loop row %d", i)
		}
		if serr := cr.ScanStruct(&out); serr != nil {
			t.Fatalf("warmup loop ScanStruct %d: %v", i, serr)
		}
		curs[i] = cr
	}
	curIdx := 0
	loopAllocs := testing.AllocsPerRun(1, func() {
		r := curs[curIdx]
		curIdx++
		count := 0
		for r.Next() {
			if serr := r.ScanStruct(&out); serr != nil {
				t.Fatalf("loop ScanStruct: %v", serr)
			}
			count++
		}
		if serr := r.Err(); serr != nil {
			t.Fatalf("loop Err: %v", serr)
		}
		if count < 32 {
			t.Fatalf("scanned %d remaining rows, want >= 32", count)
		}
	})
	if loopAllocs > 0 {
		t.Fatalf("in-chunk Next()+ScanStruct allocated %.1f objects across 33 rows, want 0", loopAllocs)
	}
}
