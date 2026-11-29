package encoding

import "testing"

func TestEvalRawFilter_VarcharAndInt(t *testing.T) {
	schema := RowSchema{
		Columns: []TypeID{TypeInt, TypeVarchar, TypeVarchar},
	}

	rawASCII, err := EncodeRowUnbounded(schema, []any{int64(42), "Smooth Jazz FM", "US"}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded(ascii): %v", err)
	}
	rawUTF8, err := EncodeRowUnbounded(schema, []any{int64(7), "Café Kel\u212A", "FR"}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded(utf8): %v", err)
	}
	rawNull, err := EncodeRowUnbounded(schema, []any{nil, nil, "DE"}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded(null): %v", err)
	}

	tests := []struct {
		name        string
		src         []byte
		spec        RawFilterSpec
		wantMatch   bool
		wantDecided bool
	}{
		{
			name:        "contains fold ASCII hit",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpContainsFold, StrVal: "jazz", ASCIIOnly: true},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "contains fold ASCII miss",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpContainsFold, StrVal: "rock", ASCIIOnly: true},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "contains fold non-ASCII row defers",
			src:         rawUTF8,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpContainsFold, StrVal: "kelk", ASCIIOnly: true},
			wantMatch:   false,
			wantDecided: false,
		},
		{
			name:        "contains fold non-ASCII needle defers",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpContainsFold, StrVal: "café", ASCIIOnly: false},
			wantMatch:   false,
			wantDecided: false,
		},
		{
			name:        "contains exact hit",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpContainsExact, BytesVal: []byte("Jazz")},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "contains exact case miss",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpContainsExact, BytesVal: []byte("jazz")},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "eq string exact hit",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 2, Op: RawOpEqString, StrVal: "US"},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "starts_with hit",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpStartsWith, BytesVal: []byte("Smooth")},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "starts_with miss",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpStartsWith, BytesVal: []byte("Radio")},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "ends_with hit",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpEndsWith, BytesVal: []byte("FM")},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "int64 gt hit",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpGtInt64, IntVal: 40},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "int64 gt miss",
			src:         rawASCII,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpGtInt64, IntVal: 42},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "null varchar is false decided",
			src:         rawNull,
			spec:        RawFilterSpec{ColIdx: 1, Op: RawOpContainsFold, StrVal: "jazz", ASCIIOnly: true},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "null int is false decided",
			src:         rawNull,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpEqInt64, IntVal: 42},
			wantMatch:   false,
			wantDecided: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			match, decided, err := EvalRawFilter(tc.src, schema, &tc.spec)
			if err != nil {
				t.Fatalf("EvalRawFilter: %v", err)
			}
			if match != tc.wantMatch || decided != tc.wantDecided {
				t.Fatalf("got (match=%v, decided=%v), want (%v, %v)", match, decided, tc.wantMatch, tc.wantDecided)
			}
		})
	}
}

func TestEvalRawFilter_ZeroAllocs(t *testing.T) {
	schema := RowSchema{
		Columns: []TypeID{TypeInt, TypeVarchar, TypeVarchar},
	}
	raw, err := EncodeRowUnbounded(schema, []any{int64(99), "Classical Radio Berlin", "DE"}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded: %v", err)
	}
	spec := RawFilterSpec{ColIdx: 1, Op: RawOpContainsFold, StrVal: "jazz", ASCIIOnly: true}
	allocs := testing.AllocsPerRun(200, func() {
		match, decided, ferr := EvalRawFilter(raw, schema, &spec)
		if ferr != nil || !decided || match {
			t.Fatalf("unexpected result match=%v decided=%v err=%v", match, decided, ferr)
		}
	})
	if allocs != 0 {
		t.Fatalf("EvalRawFilter allocs = %.1f, want 0", allocs)
	}
}

func TestEvalRawFilter_In(t *testing.T) {
	schema := RowSchema{
		Columns: []TypeID{TypeInt, TypeVarchar, TypeVarchar},
	}
	rawHit, err := EncodeRowUnbounded(schema, []any{int64(42), "Alpha", "DE"}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded(hit): %v", err)
	}
	rawMiss, err := EncodeRowUnbounded(schema, []any{int64(7), "Beta", "CA"}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded(miss): %v", err)
	}
	rawNull, err := EncodeRowUnbounded(schema, []any{nil, "Null", nil}, nil)
	if err != nil {
		t.Fatalf("EncodeRowUnbounded(null): %v", err)
	}

	strSet := map[string]struct{}{
		"US": {}, "DE": {}, "FR": {}, "GB": {}, "BR": {},
		"JP": {}, "AU": {}, "ES": {}, "IT": {},
	}
	intSet := map[int64]struct{}{
		10: {}, 20: {}, 30: {}, 40: {}, 42: {},
		50: {}, 60: {}, 70: {}, 80: {}, 90: {},
	}

	cases := []struct {
		name        string
		src         []byte
		spec        RawFilterSpec
		wantMatch   bool
		wantDecided bool
	}{
		{
			name:        "str list hit",
			src:         rawHit,
			spec:        RawFilterSpec{ColIdx: 2, Op: RawOpInStrings, BytesList: [][]byte{[]byte("US"), []byte("DE")}},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "str list miss",
			src:         rawMiss,
			spec:        RawFilterSpec{ColIdx: 2, Op: RawOpInStrings, BytesList: [][]byte{[]byte("US"), []byte("DE")}},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "str set hit",
			src:         rawHit,
			spec:        RawFilterSpec{ColIdx: 2, Op: RawOpInStrings, StrSet: strSet},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "str empty list",
			src:         rawHit,
			spec:        RawFilterSpec{ColIdx: 2, Op: RawOpInStrings},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "str null is false",
			src:         rawNull,
			spec:        RawFilterSpec{ColIdx: 2, Op: RawOpInStrings, BytesList: [][]byte{[]byte("US")}},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "str on int column undecided",
			src:         rawHit,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpInStrings, BytesList: [][]byte{[]byte("42")}},
			wantMatch:   false,
			wantDecided: false,
		},
		{
			name:        "int list hit",
			src:         rawHit,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpInInt64s, IntList: []int64{1, 42, 99}},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "int set hit",
			src:         rawHit,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpInInt64s, IntSet: intSet},
			wantMatch:   true,
			wantDecided: true,
		},
		{
			name:        "int set miss",
			src:         rawMiss,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpInInt64s, IntSet: intSet},
			wantMatch:   false,
			wantDecided: true,
		},
		{
			name:        "int null is false",
			src:         rawNull,
			spec:        RawFilterSpec{ColIdx: 0, Op: RawOpInInt64s, IntList: []int64{42}},
			wantMatch:   false,
			wantDecided: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			match, decided, err := EvalRawFilter(tc.src, schema, &tc.spec)
			if err != nil {
				t.Fatalf("EvalRawFilter: %v", err)
			}
			if match != tc.wantMatch || decided != tc.wantDecided {
				t.Fatalf("got (match=%v, decided=%v), want (%v, %v)", match, decided, tc.wantMatch, tc.wantDecided)
			}
		})
	}

	for _, tc := range []struct {
		name string
		spec RawFilterSpec
		src  []byte
	}{
		{
			name: "str_list",
			spec: RawFilterSpec{ColIdx: 2, Op: RawOpInStrings, BytesList: [][]byte{[]byte("US"), []byte("DE")}},
			src:  rawHit,
		},
		{
			name: "str_set",
			spec: RawFilterSpec{ColIdx: 2, Op: RawOpInStrings, StrSet: strSet},
			src:  rawMiss,
		},
		{
			name: "int_set",
			spec: RawFilterSpec{ColIdx: 0, Op: RawOpInInt64s, IntSet: intSet},
			src:  rawHit,
		},
	} {
		t.Run("zero_allocs_"+tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(200, func() {
				_, decided, err := EvalRawFilter(tc.src, schema, &tc.spec)
				if err != nil || !decided {
					t.Fatalf("EvalRawFilter err=%v decided=%v", err, decided)
				}
			})
			if allocs != 0 {
				t.Fatalf("EvalRawFilter(%s) allocs = %.1f, want 0", tc.name, allocs)
			}
		})
	}
}
