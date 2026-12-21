package jsonb

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestJSONB_CompilePathAndGetCompiledPath(t *testing.T) {
	doc := []byte(`{
		"kind": "alpha",
		"short": "ab",
		"empty": "",
		"count": 42,
		"ratio": 1.25,
		"flag": true,
		"flagf": false,
		"nil": null,
		"meta": {"tags": ["x", "y"]},
		"matrix": [[10, 20], [30, 40]]
	}`)
	bin, err := Encode(doc)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	paths := []string{
		"$",
		"$.kind",
		"kind",
		"$.count",
		"$.ratio",
		"$.flag",
		"$.nil",
		"$.meta.tags[1]",
		"matrix[1][0]",
		"$.missing",
		"$.items[99].val",
		"$.kind.nested",
		"$.short.x",
		"$.short[0]",
		"$.empty.x",
		"$.empty[0]",
		"$.flag.nested",
		"$.flag[0]",
		"$.flagf.nested",
		"$.flagf[0]",
		"$.meta[0]",
		"$.nil.x",
		"$.nil[0]",
	}

	for _, path := range paths {
		cp, err := CompilePath(path)
		if err != nil {
			t.Fatalf("CompilePath(%q) error = %v", path, err)
		}
		got, gerr := GetCompiledPath(bin, cp)
		want, werr := GetPath(bin, path)
		if !errors.Is(gerr, werr) {
			t.Fatalf("GetCompiledPath(%q) err = %v, want %v", path, gerr, werr)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("GetCompiledPath(%q) = %x, want %x", path, got, want)
		}

		emptyGot, emptyErr := GetCompiledPath(nil, cp)
		emptyWant, emptyWErr := GetPath(nil, path)
		if !errors.Is(emptyErr, emptyWErr) || !bytes.Equal(emptyGot, emptyWant) {
			t.Fatalf(
				"GetCompiledPath(nil, %q) = (%x, %v), want (%x, %v)",
				path, emptyGot, emptyErr, emptyWant, emptyWErr,
			)
		}
	}

	invalidPaths := []string{
		"",
		"$.",
		"$foo",
		"a..b",
		"$.a.",
		"items[]",
		"items[abc]",
		"$[-1]",
		"items[0]x",
		"$.items[99999999999999999999999999].val",
	}
	for _, bad := range invalidPaths {
		if _, err := CompilePath(bad); !errors.Is(err, ErrInvalidJSONPath) {
			t.Fatalf("CompilePath(%q) = %v, want ErrInvalidJSONPath", bad, err)
		}
		if _, err := GetPath(nil, bad); !errors.Is(err, ErrInvalidJSONPath) {
			t.Fatalf("GetPath(nil, %q) = %v, want ErrInvalidJSONPath", bad, err)
		}
	}

	// Zero-value CompiledPath must fail closed.
	var zero CompiledPath
	if _, err := GetCompiledPath(bin, zero); !errors.Is(err, ErrInvalidJSONPath) {
		t.Fatalf("GetCompiledPath(zero) = %v, want ErrInvalidJSONPath", err)
	}

	// Short valid non-container scalars (< 9 bytes) must return ErrNotAnObject/ErrNotAnArray.
	for _, rawScalar := range []string{`null`, `true`, `false`, `""`, `"ab"`} {
		sb, err := Encode([]byte(rawScalar))
		if err != nil {
			t.Fatalf("Encode(%s): %v", rawScalar, err)
		}
		if _, err := Get(sb, "x"); !errors.Is(err, ErrNotAnObject) {
			t.Fatalf("Get(%s) = %v, want ErrNotAnObject", rawScalar, err)
		}
		if _, err := GetIndex(sb, 0); !errors.Is(err, ErrNotAnArray) {
			t.Fatalf("GetIndex(%s) = %v, want ErrNotAnArray", rawScalar, err)
		}
	}

	// Corrupt payloads preserve error parity (both ErrBufferTooSmall and ErrInvalidJSONB).
	cpNested, err := CompilePath("$.meta.tags[0]")
	if err != nil {
		t.Fatal(err)
	}
	truncated := slices.Clone(bin[:5])
	if _, err := GetCompiledPath(truncated, cpNested); !errors.Is(err, ErrBufferTooSmall) ||
		!errors.Is(err, ErrInvalidJSONB) {
		t.Fatalf("truncated GetCompiledPath = %v, want ErrInvalidJSONB + ErrBufferTooSmall", err)
	}

	// Zero allocations on compiled traversal.
	var items strings.Builder
	items.WriteString(`{"kind":"large","items":[`)
	for i := range 1205 {
		if i > 0 {
			items.WriteByte(',')
		}
		fmt.Fprintf(&items, `{"val":%d}`, i*3)
	}
	items.WriteString(`]}`)
	bigBin, err := Encode([]byte(items.String()))
	if err != nil {
		t.Fatalf("Encode big: %v", err)
	}
	cpBig, err := CompilePath("$.items[1200].val")
	if err != nil {
		t.Fatal(err)
	}
	gotBig, err := GetCompiledPath(bigBin, cpBig)
	if err != nil {
		t.Fatalf("GetCompiledPath big: %v", err)
	}
	vBig, err := DecodeScalar(gotBig)
	if err != nil || vBig != int64(3600) {
		t.Fatalf("big decoded = (%v, %v), want 3600", vBig, err)
	}
	allocs := testing.AllocsPerRun(50, func() {
		leaf, gerr := GetCompiledPath(bigBin, cpBig)
		if gerr != nil || len(leaf) == 0 {
			t.Fatalf("GetCompiledPath failed: %v", gerr)
		}
	})
	if allocs != 0 {
		t.Fatalf("GetCompiledPath allocs = %.1f, want 0", allocs)
	}
}

func TestJSONB_EncodeAndLargeContainerAllocs(t *testing.T) {
	samples := []string{
		"null",
		"true",
		"false",
		"0",
		"-0",
		"9223372036854775807",
		"-9223372036854775808",
		"9223372036854775808",
		"3.141592653589793",
		`""`,
		`"hello\n\t\"world\""`,
		"[]",
		"{}",
		`{"z":1,"a":2,"m":[true,false,null,{"k":"v"}]}`,
		`[[[1,2],{"b":[3,4],"a":[]}]]`,
	}

	for _, s := range samples {
		want, err := Encode([]byte(s))
		if err != nil {
			t.Fatalf("Encode(%s): %v", s, err)
		}
		if len(want) == 0 {
			t.Fatalf("Encode(%s) returned empty payload", s)
		}
	}

	// RFC 7493 errors must be rejected.
	invalidUTF8 := append([]byte(`{"k":"`), 0xff, 0xfe, '"', '}')
	badInputs := [][]byte{
		[]byte(""),
		[]byte("   "),
		[]byte(`{"a":1,"a":2}`),
		[]byte(`{"nested":{"x":1,"x":2}}`),
		invalidUTF8,
		[]byte(`{} trailing`),
	}
	for _, raw := range badInputs {
		if _, err := Encode(raw); !errors.Is(err, ErrInvalidJSON) {
			t.Fatalf("Encode(%q) err = %v, want ErrInvalidJSON", raw, err)
		}
	}

	// Depth limit parity with MaxDepth.
	tooDeep := strings.Repeat("[", MaxDepth+2) + strings.Repeat("]", MaxDepth+2)
	if _, err := Encode([]byte(tooDeep)); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("tooDeep Encode err = %v, want ErrInvalidJSON", err)
	}

	// Build a bench_docs-style large document (~1200 objects in an array).
	var big strings.Builder
	big.WriteString(`{"id":7,"kind":"large","items":[`)
	for i := range 1205 {
		if i > 0 {
			big.WriteByte(',')
		}
		fmt.Fprintf(&big, `{"idx":%d,"val":"v-%04d","ok":%t}`, i, i, i%2 == 0)
	}
	big.WriteString(`]}`)
	rawBig := []byte(big.String())

	binBig, err := Encode(rawBig)
	if err != nil {
		t.Fatalf("Encode big: %v", err)
	}
	rendered, err := ToJSON(binBig)
	if err != nil {
		t.Fatalf("ToJSON big: %v", err)
	}
	if _, err := Encode(rendered); err != nil {
		t.Fatalf("round-trip invalid JSON: %v", err)
	}
	cp, err := CompilePath("$.items[1200].val")
	if err != nil {
		t.Fatal(err)
	}
	elem, err := GetCompiledPath(binBig, cp)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := DecodeScalar(elem); err != nil || s != "v-1200" {
		t.Fatalf("big path = (%v, %v), want v-1200", s, err)
	}

	// Verify zero quadratic allocation storm on Encode.
	allocs := testing.AllocsPerRun(20, func() {
		if _, e := Encode(rawBig); e != nil {
			t.Fatal(e)
		}
	})
	// Previously 1205 objects in an array triggered ~2400+ allocs & O(N^2) prefix copies.
	// With pooled scratch + decoder reuse, only key strings inside kvPair remain bounded.
	if allocs > 1300 {
		t.Fatalf("Encode large container allocs = %.1f, want <= 1300 (non-quadratic)", allocs)
	}

	// Number parity check (-0 -> float64, large int -> float64).
	negZero, err := Encode([]byte("-0"))
	if err != nil || len(negZero) != 9 || Type(negZero[0]) != TypeNumber {
		t.Fatalf("-0 encoded = (%x, %v), want TypeNumber", negZero, err)
	}
	vNegZero, err := DecodeScalar(negZero)
	if err != nil {
		t.Fatalf("DecodeScalar(-0): %v", err)
	}
	if fNegZero, ok := vNegZero.(float64); !ok || fNegZero != 0 || !math.Signbit(fNegZero) {
		t.Fatalf("DecodeScalar(-0) = %#v (%T), want -0.0", vNegZero, vNegZero)
	}

	// Concurrent sync.Pool safety under -race.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := fmt.Appendf(nil, `{"g":%d,"items":[{"k":"a"},{"k":"b"}]}`, id)
			for range 25 {
				local, gerr := Encode(payload)
				if gerr != nil {
					t.Errorf("Encode race: %v", gerr)
					return
				}
				if got, perr := GetPath(local, "$.items[1].k"); perr != nil || string(got[5:]) != "b" {
					t.Errorf("GetPath race = (%x, %v)", got, perr)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}
