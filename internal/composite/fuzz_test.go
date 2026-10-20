package composite

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
)

// FuzzRecordRoundTrip asserts the flatten/assemble property: a Record built
// from arbitrary field values must survive Flatten -> Assemble -> Flatten with
// identical leaf values, and ToMap on the assembled record must expose every
// leaf under its schema name. Hostile schemas (duplicate field IDs, paths
// deeper than the schema, empty paths) must be handled without panics.
func FuzzRecordRoundTrip(f *testing.F) {
	// Seed: a two-level schema (street, zip, plus a nested point) with values.
	f.Add(int64(1), "main st", int64(9), int64(3), int64(4), false)
	// Null parent.
	f.Add(int64(1), "x", int64(0), int64(0), int64(0), true)
	// Zero values.
	f.Add(int64(0), "", int64(0), int64(0), int64(0), false)

	f.Fuzz(func(t *testing.T, typeID int64, street string, zip, px, py int64, null bool) {
		// Schema: address { street varchar, zip int, point { x int, y int } }.
		// Field IDs 1..4; the nested point leaves carry two-segment paths.
		schema := &catalog.CompositeTypeSchema{
			TypeID: encoding.TypeID(typeID % 1000),
			Name:   "address",
			Fields: []catalog.CompositeField{
				{ID: 1, Name: "street", TypeID: encoding.TypeVarchar},
				{ID: 2, Name: "zip", TypeID: encoding.TypeInt},
				{ID: 3, Name: "point", TypeID: encoding.TypeID(100)},
			},
		}
		leaves := []catalog.LeafColumnSchema{
			{FieldPath: []catalog.FieldID{1}, TypeID: encoding.TypeVarchar},
			{FieldPath: []catalog.FieldID{2}, TypeID: encoding.TypeInt},
			{FieldPath: []catalog.FieldID{3, 4}, TypeID: encoding.TypeInt},
			{FieldPath: []catalog.FieldID{3, 5}, TypeID: encoding.TypeInt},
		}

		point := &Record{
			TypeID: encoding.TypeID(100),
			Fields: map[catalog.FieldID]any{
				4: px,
				5: py,
			},
		}
		orig := &Record{
			TypeID: schema.TypeID,
			Null:   null,
			Fields: map[catalog.FieldID]any{
				1: street,
				2: zip,
				3: point,
			},
		}

		// 1. Flatten of the original must produce exactly len(leaves) values.
		flat1, parentNull, err := Flatten(orig, schema, leaves)
		if err != nil {
			t.Fatalf("Flatten: %v", err)
		}
		if len(flat1) != len(leaves) {
			t.Fatalf("Flatten produced %d leaves, want %d", len(flat1), len(leaves))
		}
		if parentNull != null {
			t.Fatalf("Flatten parentNull = %v, want %v", parentNull, null)
		}

		// 2. Assemble -> Flatten must reproduce the same leaf values.
		rebuilt, err := Assemble(flat1, schema, leaves, parentNull)
		if err != nil {
			t.Fatalf("Assemble: %v", err)
		}
		if (rebuilt == nil) != null {
			t.Fatalf("Assemble null mismatch: got %v, want %v", rebuilt == nil, null)
		}
		if null {
			return
		}

		flat2, parentNull2, err := Flatten(rebuilt, schema, leaves)
		if err != nil {
			t.Fatalf("Flatten of rebuilt: %v", err)
		}
		if parentNull2 != parentNull {
			t.Fatalf("rebuilt parentNull = %v, want %v", parentNull2, parentNull)
		}
		for i := range flat1 {
			if !leafEqual(flat1[i], flat2[i]) {
				t.Fatalf("leaf %d diverged: %#v -> %#v", i, flat1[i], flat2[i])
			}
		}

		// 3. ToMap must expose every scalar leaf under its schema name. Nested
		// records project with field_<id> fallback names (ToMap recurses with a
		// nil schema), so only the top level asserts schema names.
		m := rebuilt.ToMap(schema)
		if m == nil {
			t.Fatal("ToMap returned nil for a non-null record")
		}
		if m["street"] != street {
			t.Fatalf("ToMap street = %#v, want %#v", m["street"], street)
		}
		if m["zip"] != zip {
			t.Fatalf("ToMap zip = %#v, want %#v", m["zip"], zip)
		}
		pointMap, ok := m["point"].(map[string]any)
		if !ok {
			t.Fatalf("ToMap point = %#v, want a nested map", m["point"])
		}
		if pointMap["field_4"] != px || pointMap["field_5"] != py {
			t.Fatalf("ToMap point = %#v, want field_4=%d field_5=%d", pointMap, px, py)
		}
	})
}

// leafEqual compares two leaf values with the type-aware equality the round
// trip must preserve (records compare recursively; scalars compare directly).
func leafEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ar, aok := a.(*Record)
	br, bok := b.(*Record)
	if aok || bok {
		if !aok || !bok {
			return false
		}
		if ar.Null != br.Null || len(ar.Fields) != len(br.Fields) {
			return false
		}
		for fid, av := range ar.Fields {
			bv, ok := br.Fields[fid]
			if !ok || !leafEqual(av, bv) {
				return false
			}
		}
		return true
	}
	return fmt.Sprintf("%#v", a) == fmt.Sprintf("%#v", b)
}
