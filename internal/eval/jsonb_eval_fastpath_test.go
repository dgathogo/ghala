package eval

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func mustEncodeJSONB(t *testing.T, raw string) record.Value {
	t.Helper()
	bin, err := jsonb.Encode([]byte(raw))
	if err != nil {
		t.Fatalf("jsonb.Encode(%s): %v", raw, err)
	}
	v, err := record.JSONBValue(bin)
	if err != nil {
		t.Fatalf("JSONBValue(%s): %v", raw, err)
	}
	return v
}

func makeJSONGetExpr(pathExpr, docExpr ir.Expr) *ir.Call {
	return &ir.Call{
		Func: "std.json.get",
		Args: []ir.CallArg{{Value: pathExpr}, {Value: docExpr}},
		Type: ir.TypeUnknown,
	}
}

func makeJSONColChunk(t *testing.T, ct ColumnType, vals []record.Value, sel []uint32) *Chunk {
	t.Helper()
	c, err := NewChunk([]ColumnType{ct}, len(vals), nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	for _, v := range vals {
		if err := c.Cols[0].AppendValue(v); err != nil {
			t.Fatalf("AppendValue(%v): %v", v, err)
		}
	}
	c.Len = len(vals)
	if sel != nil {
		if err := c.SetSelection(sel); err != nil {
			t.Fatalf("SetSelection: %v", err)
		}
	}
	return c
}

func assertScalarBatchAndFilterParity(
	t *testing.T,
	expr ir.Expr,
	inputTypes []ColumnType,
	chunk *Chunk,
	params Params,
) *Vector {
	t.Helper()
	ev, err := NewExprEvaluator(expr, inputTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator: %v", err)
	}
	ectx := &EvalContext{Params: params, HasNow: true}
	ctx := context.Background()
	vec, err := ev.EvalBatch(ctx, chunk, nil, ectx)
	if err != nil {
		t.Fatalf("EvalBatch: %v", err)
	}

	n := chunk.LogicalLen()
	if vec.Len() != n {
		t.Fatalf("batch len = %d, want %d", vec.Len(), n)
	}
	for i := range n {
		phys := chunk.RowIndex(i)
		rowCtx := &EvalContext{
			Row:    chunkRowView{chunk: chunk, physRow: phys},
			Params: params,
			HasNow: true,
		}
		want, err := ev.EvalRow(rowCtx)
		if err != nil {
			t.Fatalf("EvalRow(row=%d): %v", i, err)
		}
		got := vec.GetValue(i)
		if !valuesEqualStrict(got, want) {
			t.Fatalf("row %d (phys %d) mismatch: batch=%#v, scalar=%#v", i, phys, got, want)
		}
	}

	if vec.Type() == record.TypeBool {
		gotSel, ferr := ev.EvalFilter(ctx, chunk, nil, ectx)
		if ferr != nil {
			t.Fatalf("EvalFilter: %v", ferr)
		}
		var wantSel []uint32
		for i := range n {
			v := vec.GetValue(i)
			if !v.IsNull() && v.Bool() {
				wantSel = append(wantSel, uint32(chunk.RowIndex(i)))
			}
		}
		if fmt.Sprint(gotSel) != fmt.Sprint(wantSel) {
			t.Fatalf("EvalFilter sel = %v, want %v", gotSel, wantSel)
		}
	}
	return vec
}

func valuesEqualStrict(a, b record.Value) bool {
	if a.IsNull() || b.IsNull() {
		return a.IsNull() && b.IsNull()
	}
	if a.Type() != b.Type() {
		// Batch execution widens mixed Int+Float results in a column to Float (matching buildVectorFromValues).
		if a.Type() == record.TypeFloat && b.Type() == record.TypeInt {
			return a.Float64() == float64(b.Int64())
		}
		return false
	}
	if a.Type() == record.TypeFloat && math.IsNaN(a.Float64()) && math.IsNaN(b.Float64()) {
		return true
	}
	tri, err := valcmp.Equal3VL(a, b, valcmp.CompareOptions{})
	return err == nil && tri == valcmp.TriTrue
}

func TestJSONGet_CompiledPathAndBatchFastPaths(t *testing.T) {
	ctJSON := ColumnType{Type: record.TypeJSON, Nullable: true}
	colDoc := &ir.ColumnRef{Index: 0, Name: "payload", Type: ir.TypeJSON}
	litPath := func(p string) ir.Expr { return &ir.Literal{Type: ir.TypeText, Value: p} }

	t.Run("extract homogeneous, widening, nested, and heterogeneous", func(t *testing.T) {
		docs := []record.Value{
			record.NullValue(),
			mustEncodeJSONB(t, `{"kind":"alpha","n":1,"num":10,"flag":true,"nested":{"a":1}}`),
			mustEncodeJSONB(t, `{"kind":"beta","n":2.5,"num":20,"flag":false,"nested":[1,2]}`),
			mustEncodeJSONB(t, `{"kind":null}`),
		}
		for _, sel := range [][]uint32{nil, {3, 1, 0, 2}} {
			chunk := makeJSONColChunk(t, ctJSON, docs, sel)
			// Homogeneous TypeText with leading NULL + JSON null.
			vText := assertScalarBatchAndFilterParity(
				t,
				makeJSONGetExpr(litPath("$.kind"), colDoc),
				[]ColumnType{ctJSON},
				chunk,
				nil,
			)
			if vText.Type() != record.TypeText {
				t.Fatalf("kind vector type = %s, want TypeText", vText.Type())
			}
			vText.Close()

			// Homogeneous TypeInt with leading NULL.
			vInt := assertScalarBatchAndFilterParity(
				t,
				makeJSONGetExpr(litPath("$.num"), colDoc),
				[]ColumnType{ctJSON},
				chunk,
				nil,
			)
			if vInt.Type() != record.TypeInt {
				t.Fatalf("num vector type = %s, want TypeInt", vInt.Type())
			}
			vInt.Close()

			// Int then float widening -> TypeFloat.
			vNum := assertScalarBatchAndFilterParity(
				t,
				makeJSONGetExpr(litPath("$.n"), colDoc),
				[]ColumnType{ctJSON},
				chunk,
				nil,
			)
			if vNum.Type() != record.TypeFloat {
				t.Fatalf("n vector type = %s, want TypeFloat", vNum.Type())
			}
			vNum.Close()

			// Homogeneous TypeBool.
			vBool := assertScalarBatchAndFilterParity(
				t,
				makeJSONGetExpr(litPath("$.flag"), colDoc),
				[]ColumnType{ctJSON},
				chunk,
				nil,
			)
			if vBool.Type() != record.TypeBool {
				t.Fatalf("flag vector type = %s, want TypeBool", vBool.Type())
			}
			vBool.Close()

			// Nested containers -> TypeJSON.
			vNested := assertScalarBatchAndFilterParity(
				t,
				makeJSONGetExpr(litPath("$.nested"), colDoc),
				[]ColumnType{ctJSON},
				chunk,
				nil,
			)
			if vNested.Type() != record.TypeJSON {
				t.Fatalf("nested vector type = %s, want TypeJSON", vNested.Type())
			}
			vNested.Close()

			// All NULL -> nullable TypeBool all-NULL vector.
			vAllNull := assertScalarBatchAndFilterParity(
				t,
				makeJSONGetExpr(litPath("$.missing"), colDoc),
				[]ColumnType{ctJSON},
				chunk,
				nil,
			)
			if vAllNull.Type() != record.TypeBool {
				t.Fatalf("missing vector type = %s, want TypeBool", vAllNull.Type())
			}
			vAllNull.Close()

			chunk.Close()
		}

		// Heterogeneous mix (text + int) -> TypeJSON fallback encoding each scalar as JSONB.
		heteroDocs := []record.Value{
			mustEncodeJSONB(t, `{"k":"alpha"}`),
			mustEncodeJSONB(t, `{"k":42}`),
			mustEncodeJSONB(t, `{"k":true}`),
		}
		hChunk := makeJSONColChunk(t, ctJSON, heteroDocs, nil)
		evHetero, err := NewExprEvaluator(makeJSONGetExpr(litPath("$.k"), colDoc), []ColumnType{ctJSON}, nil)
		if err != nil {
			t.Fatal(err)
		}
		vHetero, err := evHetero.EvalBatch(context.Background(), hChunk, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if vHetero.Type() != record.TypeJSON || vHetero.Len() != 3 {
			t.Fatalf("hetero vector = (%s, len=%d), want (TypeJSON, 3)", vHetero.Type(), vHetero.Len())
		}
		for i := range 3 {
			wantScalar, rerr := evHetero.EvalRow(&EvalContext{
				Row:    chunkRowView{chunk: hChunk, physRow: i},
				HasNow: true,
			})
			if rerr != nil {
				t.Fatal(rerr)
			}
			gotUnboxed, uerr := unboxDynamicJSONScalar(vHetero.GetValue(i))
			if uerr != nil || !valuesEqualStrict(gotUnboxed, wantScalar) {
				t.Fatalf("hetero row %d = (%#v, %v), want %#v", i, gotUnboxed, uerr, wantScalar)
			}
		}
		vHetero.Close()
		hChunk.Close()
	})

	t.Run("fused comparisons and 3VL cross-type semantics", func(t *testing.T) {
		docs := []record.Value{
			record.NullValue(),
			mustEncodeJSONB(t, `{"kind":"alpha","id":1,"score":1.0,"ok":true,"arr":[1]}`),
			mustEncodeJSONB(t, `{"kind":"beta","id":25,"score":-0.0,"ok":false,"arr":{"x":1}}`),
			mustEncodeJSONB(t, `{"kind":123,"id":"20","score":9223372036854775807,"ok":null}`),
			mustEncodeJSONB(t, `{"kind":"large","id":9223372036854775808,"score":null}`),
		}
		chunk := makeJSONColChunk(t, ctJSON, docs, []uint32{4, 1, 0, 3, 2})
		defer chunk.Close()

		getKind := makeJSONGetExpr(litPath("$.kind"), colDoc)
		getID := makeJSONGetExpr(litPath("$.id"), colDoc)
		getScore := makeJSONGetExpr(litPath("$.score"), colDoc)
		getOK := makeJSONGetExpr(litPath("$.ok"), colDoc)
		getArr := makeJSONGetExpr(litPath("$.arr"), colDoc)

		ops := []token.Type{
			token.TokenEq, token.TokenNeq,
			token.TokenLt, token.TokenLte,
			token.TokenGt, token.TokenGte,
		}
		rhsLiterals := []ir.Expr{
			&ir.Literal{Type: ir.TypeText, Value: "alpha"},
			&ir.Literal{Type: ir.TypeInt, Value: int64(20)},
			&ir.Literal{Type: ir.TypeFloat, Value: float64(1.0)},
			&ir.Literal{Type: ir.TypeFloat, Value: math.Copysign(0, -1)},
			&ir.Literal{Type: ir.TypeFloat, Value: float64(0x1p63)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(math.MinInt64)},
			&ir.Literal{Type: ir.TypeBool, Value: true},
			&ir.Literal{Type: ir.TypeNull},
		}

		for _, lhs := range []*ir.Call{getKind, getID, getScore, getOK, getArr} {
			for _, op := range ops {
				for _, rhs := range rhsLiterals {
					binL := &ir.Binary{Op: op, Left: lhs, Right: rhs, Type: ir.TypeBool}
					vL := assertScalarBatchAndFilterParity(t, binL, []ColumnType{ctJSON}, chunk, nil)
					vL.Close()

					binR := &ir.Binary{Op: op, Left: rhs, Right: lhs, Type: ir.TypeBool}
					vR := assertScalarBatchAndFilterParity(t, binR, []ColumnType{ctJSON}, chunk, nil)
					vR.Close()
				}
			}
		}

		// Param RHS + compound OR predicate like jsonb_extract_and_filter.
		pExpr := &ir.Binary{
			Op: token.TokenOr,
			Left: &ir.Binary{
				Op:    token.TokenEq,
				Left:  getKind,
				Right: &ir.Param{Index: 1, Type: ir.TypeText},
				Type:  ir.TypeBool,
			},
			Right: &ir.Binary{
				Op:    token.TokenLte,
				Left:  getID,
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(20)},
				Type:  ir.TypeBool,
			},
			Type: ir.TypeBool,
		}
		vComp := assertScalarBatchAndFilterParity(
			t,
			pExpr,
			[]ColumnType{ctJSON},
			chunk,
			Params{record.TextValue("large")},
		)
		vComp.Close()
	})

	t.Run("type text input and error precedence", func(t *testing.T) {
		ctx := context.Background()

		// TypeText document works identically.
		ctText := ColumnType{Type: record.TypeText, Nullable: true}
		colText := &ir.ColumnRef{Index: 0, Name: "raw", Type: ir.TypeText}
		cText := makeJSONColChunk(t, ctText, []record.Value{
			record.NullValue(),
			record.TextValue(`{"kind":"alpha"}`),
		}, nil)
		vText := assertScalarBatchAndFilterParity(
			t,
			makeJSONGetExpr(litPath("$.kind"), colText),
			[]ColumnType{ctText},
			cText,
			nil,
		)
		vText.Close()
		cText.Close()

		// NULL doc + invalid path -> returns NULL (NOT ErrInvalidJSONPath).
		evBadPath, err := NewExprEvaluator(makeJSONGetExpr(litPath("invalid..path"), colDoc), []ColumnType{ctJSON}, nil)
		if err != nil {
			t.Fatalf("NewExprEvaluator(invalid path): %v", err)
		}
		cNull := makeJSONColChunk(t, ctJSON, []record.Value{record.NullValue()}, nil)
		vNull, err := evBadPath.EvalBatch(ctx, cNull, nil, nil)
		if err != nil || vNull.Len() != 1 || !vNull.IsNull(0) {
			t.Fatalf("null doc + bad path = (%v, %v), want [NULL]", vNull, err)
		}
		vNull.Close()
		cNull.Close()

		// Non-NULL doc + invalid path -> ErrInvalidArgument wrapping ErrInvalidJSONPath.
		cNonNull := makeJSONColChunk(t, ctJSON, []record.Value{mustEncodeJSONB(t, `{"a":1}`)}, nil)
		_, err = evBadPath.EvalBatch(ctx, cNonNull, nil, nil)
		if !errors.Is(err, jsonb.ErrInvalidJSONPath) {
			t.Fatalf("non-null doc + bad path = %v, want ErrInvalidJSONPath", err)
		}
		cNonNull.Close()

		// Wrong doc type + invalid path -> ErrTypeMismatch (before path validation).
		ctInt := ColumnType{Type: record.TypeInt, Nullable: true}
		colInt := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeInt}
		evWrongType, err := NewExprEvaluator(
			makeJSONGetExpr(litPath("invalid..path"), colInt),
			[]ColumnType{ctInt},
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		cInt := makeJSONColChunk(t, ctInt, []record.Value{record.IntValue(7)}, nil)
		_, err = evWrongType.EvalBatch(ctx, cInt, nil, nil)
		if !errors.Is(err, record.ErrTypeMismatch) {
			t.Fatalf("wrong doc type + bad path = %v, want ErrTypeMismatch", err)
		}
		cInt.Close()

		// Corrupt UTF-8 string element inside raw Vector cell must still error even with NULL RHS.
		badStrObj := makeRawSingleKeyObject(t, "k", append([]byte{byte(jsonb.TypeString), 2, 0, 0, 0}, 0xff, 0xfe))
		cBadUTF8, err := NewChunk([]ColumnType{ctJSON}, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := cBadUTF8.Cols[0].appendRawVarBytes(badStrObj); err != nil {
			t.Fatal(err)
		}
		cBadUTF8.Len = 1
		defer cBadUTF8.Close()

		evExtract, _ := NewExprEvaluator(makeJSONGetExpr(litPath("$.k"), colDoc), []ColumnType{ctJSON}, nil)
		_, err = evExtract.EvalBatch(ctx, cBadUTF8, nil, nil)
		if !errors.Is(err, record.ErrInvalidUTF8) {
			t.Fatalf("corrupt UTF-8 extract err = %v, want ErrInvalidUTF8", err)
		}
		evCmpNullRHS, _ := NewExprEvaluator(&ir.Binary{
			Op:    token.TokenEq,
			Left:  makeJSONGetExpr(litPath("$.k"), colDoc),
			Right: &ir.Literal{Type: ir.TypeNull},
			Type:  ir.TypeBool,
		}, []ColumnType{ctJSON}, nil)
		_, err = evCmpNullRHS.EvalBatch(ctx, cBadUTF8, nil, nil)
		if !errors.Is(err, record.ErrInvalidUTF8) {
			t.Fatalf("corrupt UTF-8 compare NULL RHS err = %v, want ErrInvalidUTF8", err)
		}

		// Corrupt nested object/array extracted or compared against NULL RHS must fail closed.
		badNested := makeRawSingleKeyObject(t, "k", []byte{byte(jsonb.TypeObject), 9, 0, 0, 0, 5, 0, 0, 0})
		cBadNested, err := NewChunk([]ColumnType{ctJSON}, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := cBadNested.Cols[0].appendRawVarBytes(badNested); err != nil {
			t.Fatal(err)
		}
		cBadNested.Len = 1
		defer cBadNested.Close()

		_, err = evExtract.EvalBatch(ctx, cBadNested, nil, nil)
		if !errors.Is(err, record.ErrInvalidJSONB) {
			t.Fatalf("corrupt nested extract err = %v, want ErrInvalidJSONB", err)
		}
		_, err = evCmpNullRHS.EvalBatch(ctx, cBadNested, nil, nil)
		if !errors.Is(err, record.ErrInvalidJSONB) {
			t.Fatalf("corrupt nested cmp NULL RHS err = %v, want ErrInvalidJSONB", err)
		}
	})

	t.Run("zero per-row allocs on large JSONB batch filter and extract", func(t *testing.T) {
		var big strings.Builder
		big.WriteString(`{"kind":"alpha","rank":17,"items":[`)
		for i := range 200 {
			if i > 0 {
				big.WriteByte(',')
			}
			fmt.Fprintf(&big, `{"i":%d,"val":"item-%d"}`, i, i)
		}
		big.WriteString(`]}`)
		binAlpha, err := jsonb.Encode([]byte(big.String()))
		if err != nil {
			t.Fatal(err)
		}
		bigBeta := strings.Replace(big.String(), `"alpha"`, `"betax"`, 1)
		binBeta, err := jsonb.Encode([]byte(bigBeta))
		if err != nil {
			t.Fatal(err)
		}

		chunk, err := NewChunk([]ColumnType{ctJSON}, 100, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 100 {
			bin := binBeta
			if i%5 == 0 {
				bin = binAlpha
			}
			if err := chunk.Cols[0].appendRawVarBytes(bin); err != nil {
				t.Fatal(err)
			}
		}
		chunk.Len = 100
		defer chunk.Close()

		ctx := context.Background()
		evFilter, err := NewExprEvaluator(&ir.Binary{
			Op:    token.TokenEq,
			Left:  makeJSONGetExpr(litPath("$.kind"), colDoc),
			Right: &ir.Literal{Type: ir.TypeText, Value: "alpha"},
			Type:  ir.TypeBool,
		}, []ColumnType{ctJSON}, nil)
		if err != nil {
			t.Fatal(err)
		}
		selBuf := make([]uint32, 0, 100)
		filterAllocs := testing.AllocsPerRun(20, func() {
			var ferr error
			selBuf, ferr = evFilter.EvalFilter(ctx, chunk, selBuf[:0], nil)
			if ferr != nil || len(selBuf) != 20 {
				t.Fatalf("filter = (%d, %v), want 20", len(selBuf), ferr)
			}
		})
		if filterAllocs > 25 {
			t.Fatalf("100-row EvalFilter allocs = %.1f, want <= 25", filterAllocs)
		}

		evExtract, err := NewExprEvaluator(makeJSONGetExpr(litPath("$.kind"), colDoc), []ColumnType{ctJSON}, nil)
		if err != nil {
			t.Fatal(err)
		}
		extractAllocs := testing.AllocsPerRun(20, func() {
			v, eerr := evExtract.EvalBatch(ctx, chunk, nil, nil)
			if eerr != nil || v.Len() != 100 {
				t.Fatalf("extract = (%v, %v)", v, eerr)
			}
			v.Close()
		})
		if extractAllocs > 25 {
			t.Fatalf("100-row EvalBatch extract allocs = %.1f, want <= 25", extractAllocs)
		}
	})
}

func makeRawSingleKeyObject(t *testing.T, key string, valBytes []byte) []byte {
	t.Helper()
	payloadStart := 9 + 16
	total := payloadStart + len(key) + len(valBytes)
	out := make([]byte, total)
	out[0] = byte(jsonb.TypeObject)
	binary.LittleEndian.PutUint32(out[1:5], uint32(total))
	binary.LittleEndian.PutUint32(out[5:9], 1)
	keyOff := payloadStart
	valOff := keyOff + len(key)
	binary.LittleEndian.PutUint32(out[9:13], uint32(keyOff))
	binary.LittleEndian.PutUint32(out[13:17], uint32(len(key)))
	binary.LittleEndian.PutUint32(out[17:21], uint32(valOff))
	binary.LittleEndian.PutUint32(out[21:25], uint32(len(valBytes)))
	copy(out[keyOff:valOff], key)
	copy(out[valOff:], valBytes)
	return out
}
