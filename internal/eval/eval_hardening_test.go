package eval

import (
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

func TestCaseConstantStructWidening_ConcurrentNoMutation(t *testing.T) {
	// Nested struct branch with int fields widened by float sibling branch.
	caseExpr := &ir.Case{
		Type: ir.TypeTuple,
		Branches: []ir.CaseBranch{
			{
				Condition: &ir.Binary{
					Op:    token.TokenEq,
					Left:  &ir.ColumnRef{Name: "tag", Index: 0, Type: ir.TypeInt},
					Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				},
				Value: &ir.Tuple{
					Fields: []ir.TupleField{
						{Name: "a", Value: &ir.Literal{Type: ir.TypeInt, Value: int64(10)}},
						{
							Name: "nested",
							Value: &ir.Tuple{
								Fields: []ir.TupleField{
									{Name: "x", Value: &ir.Literal{Type: ir.TypeInt, Value: int64(7)}},
								},
							},
						},
					},
				},
			},
			{
				Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
				Value: &ir.Tuple{
					Fields: []ir.TupleField{
						{Name: "a", Value: &ir.Literal{Type: ir.TypeFloat, Value: float64(2.5)}},
						{
							Name: "nested",
							Value: &ir.Tuple{
								Fields: []ir.TupleField{
									{Name: "x", Value: &ir.Literal{Type: ir.TypeFloat, Value: float64(3.5)}},
								},
							},
						},
					},
				},
			},
		},
	}

	ev, err := NewExprEvaluator(caseExpr, []ColumnType{{Type: record.TypeInt}}, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator: %v", err)
	}

	ctx := t.Context()
	const goroutines = 8
	const iters = 20
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for range goroutines {
		wg.Go(func() {
			for range iters {
				ch, cerr := NewChunk([]ColumnType{{Type: record.TypeInt}}, 2, nil)
				if cerr != nil {
					errCh <- cerr
					return
				}
				_ = ch.AppendRow([]record.Value{record.IntValue(1)})
				_ = ch.AppendRow([]record.Value{record.IntValue(2)})
				vec, verr := ev.EvalBatch(ctx, ch, nil, nil)
				ch.Close()
				if verr != nil {
					errCh <- verr
					return
				}
				r0 := vec.GetValue(0)
				r1 := vec.GetValue(1)
				vec.Close()
				f0 := r0.StructFields()
				if f0[0].Type() != record.TypeFloat || f0[0].Float64() != 10 {
					errCh <- errors.New("row 0 field a mismatch")
					return
				}
				n0 := f0[1].StructFields()
				if n0[0].Type() != record.TypeFloat || n0[0].Float64() != 7 {
					errCh <- errors.New("row 0 nested x mismatch")
					return
				}
				if r1.StructFields()[0].Float64() != 2.5 {
					errCh <- errors.New("row 1 field a mismatch")
					return
				}

				rowVal, rerr := ev.EvalRow(&EvalContext{Row: SliceRowView{record.IntValue(1)}})
				if rerr != nil {
					errCh <- rerr
					return
				}
				rf := rowVal.StructFields()
				if rf[0].Type() != record.TypeInt || rf[0].Int64() != 10 {
					errCh <- errors.New("EvalRow constVal mutated field a")
					return
				}
				if rf[1].StructFields()[0].Type() != record.TypeInt || rf[1].StructFields()[0].Int64() != 7 {
					errCh <- errors.New("EvalRow constVal mutated nested x")
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	// Single-branch int-only chunk must still yield TypeInt after prior widening.
	intChunk, err := NewChunk([]ColumnType{{Type: record.TypeInt}}, 1, nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	defer intChunk.Close()
	_ = intChunk.AppendRow([]record.Value{record.IntValue(1)})
	intVec, err := ev.EvalBatch(ctx, intChunk, nil, nil)
	if err != nil {
		t.Fatalf("EvalBatch int-only: %v", err)
	}
	defer intVec.Close()
	got := intVec.GetValue(0).StructFields()
	if got[0].Type() != record.TypeInt || got[0].Int64() != 10 {
		t.Fatalf("post-widening int-only field a = %s(%v), want int(10)", got[0].Type(), got[0])
	}
	if got[1].StructFields()[0].Type() != record.TypeInt || got[1].StructFields()[0].Int64() != 7 {
		t.Fatalf("post-widening int-only nested x = %s, want int", got[1].StructFields()[0].Type())
	}
}

func TestEnumIDPreservation_InAndConstVector(t *testing.T) {
	ctx := t.Context()
	// ColumnRef with EnumID=0 in IR, but EnumID=1 on inputTypes / Chunk.
	inExpr := &ir.Call{
		Func: "std.in",
		Args: []ir.CallArg{
			{Value: &ir.Array{Items: []ir.Expr{&ir.EnumRef{EnumID: 2, Value: 0, Type: ir.TypeEnum}}}},
			{Value: &ir.ColumnRef{Name: "status", Index: 0, Type: ir.TypeEnum, EnumID: 0}},
		},
	}
	inTypes := []ColumnType{{Type: record.TypeEnum, EnumID: 1}}
	ev, err := NewExprEvaluator(inExpr, inTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator: %v", err)
	}
	if _, err := ev.EvalRow(
		&EvalContext{Row: SliceRowView{record.EnumValue(0)}},
	); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("scalar std.in mismatched enum err = %v, want ErrTypeMismatch", err)
	}
	ch, err := NewChunk(inTypes, 1, nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	defer ch.Close()
	_ = ch.AppendRow([]record.Value{record.EnumValue(0)})
	if _, err := ev.EvalBatch(ctx, ch, nil, nil); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("batch std.in mismatched enum err = %v, want ErrTypeMismatch", err)
	}

	// fillConstantVector must preserve hint.EnumID for top-level and nested struct fields.
	v, err := fillConstantVector(record.EnumValue(1), ColumnType{Type: record.TypeEnum, EnumID: 42}, 2, nil)
	if err != nil {
		t.Fatalf("fillConstantVector enum: %v", err)
	}
	defer v.Close()
	if v.ColumnType().EnumID != 42 {
		t.Fatalf("const vector EnumID = %d, want 42", v.ColumnType().EnumID)
	}

	stHint := ColumnType{
		Type:         record.TypeStruct,
		StructFields: []ColumnType{{Type: record.TypeEnum, EnumID: 99}},
	}
	sv, err := fillConstantVector(record.StructValue([]record.Value{record.EnumValue(2)}), stHint, 1, nil)
	if err != nil {
		t.Fatalf("fillConstantVector struct enum: %v", err)
	}
	defer sv.Close()
	if sv.ColumnType().StructFields[0].EnumID != 99 {
		t.Fatalf("const struct field EnumID = %d, want 99", sv.ColumnType().StructFields[0].EnumID)
	}

	// Constant-folded enum branch in direct compare and compiledInSet must retain EnumID.
	foldedEnum := &ir.Case{
		Type: ir.TypeEnum,
		Branches: []ir.CaseBranch{
			{
				Condition: &ir.Literal{Type: ir.TypeBool, Value: true},
				Value:     &ir.EnumRef{EnumID: 2, Value: 0, Type: ir.TypeEnum},
			},
		},
	}
	cmpExpr := &ir.Binary{
		Op:    token.TokenEq,
		Left:  &ir.ColumnRef{Name: "status", Index: 0, Type: ir.TypeEnum, EnumID: 1},
		Right: foldedEnum,
	}
	cmpEv, err := NewExprEvaluator(cmpExpr, inTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator cmp: %v", err)
	}
	if _, err := cmpEv.EvalBatch(ctx, ch, nil, nil); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("fast-path folded enum compare err = %v, want ErrTypeMismatch", err)
	}
	inFoldedExpr := &ir.Call{
		Func: "std.in",
		Args: []ir.CallArg{
			{Value: &ir.Array{Items: []ir.Expr{foldedEnum}}},
			{Value: &ir.ColumnRef{Name: "status", Index: 0, Type: ir.TypeEnum, EnumID: 1}},
		},
	}
	inFoldedEv, err := NewExprEvaluator(inFoldedExpr, inTypes, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator inFolded: %v", err)
	}
	if _, err := inFoldedEv.EvalBatch(ctx, ch, nil, nil); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("compiledInSet folded enum err = %v, want ErrTypeMismatch", err)
	}
}

func TestTextReplace_RejectsOversizedOutput(t *testing.T) {
	// 100 KiB s and 100 KiB replacement with empty before would attempt ~9.77 GiB allocation.
	big := strings.Repeat("a", 100*1024)
	expr := &ir.Call{
		Func: "std.text.replace",
		Args: []ir.CallArg{
			{Value: &ir.Literal{Type: ir.TypeText, Value: ""}},
			{Value: &ir.Literal{Type: ir.TypeText, Value: big}},
			{Value: &ir.Literal{Type: ir.TypeText, Value: big}},
		},
	}
	ev, err := NewExprEvaluator(expr, nil, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator: %v", err)
	}
	if _, err := ev.EvalRow(&EvalContext{Row: SliceRowView{}}); !errors.Is(err, record.ErrValueTooLarge) {
		t.Fatalf("text.replace oversized err = %v, want ErrValueTooLarge", err)
	}
}

func TestJSONBElementFramingValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"null_trailing", []byte{byte(jsonb.TypeNull), 0x01}},
		{"true_trailing", []byte{byte(jsonb.TypeTrue), 0x00}},
		{"false_trailing", []byte{byte(jsonb.TypeFalse), 0xff}},
		{"int_trailing", append([]byte{byte(jsonb.TypeInt64)}, make([]byte, 9)...)},
		{"float_trailing", append([]byte{byte(jsonb.TypeNumber)}, make([]byte, 9)...)},
		{"string_trailing", func() []byte {
			b := make([]byte, 7)
			b[0] = byte(jsonb.TypeString)
			binary.LittleEndian.PutUint32(b[1:5], 1)
			b[5] = 'a'
			b[6] = 'x'
			return b
		}()},
		{"string_wrong_tag", []byte{byte(jsonb.TypeInt64), 0, 0, 0, 0}},
		{"string_huge_len", func() []byte {
			b := make([]byte, 5)
			b[0] = byte(jsonb.TypeString)
			binary.LittleEndian.PutUint32(b[1:5], 0x7FFFFFFF)
			return b
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := jsonbElemToValue(tc.raw); !errors.Is(err, record.ErrInvalidJSONB) {
				t.Fatalf("jsonbElemToValue(%s) err = %v, want ErrInvalidJSONB", tc.name, err)
			}
			if _, err := compareJSONBElemToScalar(token.TokenEq, tc.raw, record.IntValue(1)); !errors.Is(
				err,
				record.ErrInvalidJSONB,
			) {
				t.Fatalf("compareJSONBElemToScalar(%s) err = %v, want ErrInvalidJSONB", tc.name, err)
			}
		})
	}
}

func TestFStringBatch_NullShortCircuitParity(t *testing.T) {
	ctx := t.Context()
	// Row 0 has a=NULL so 1/0 must not execute; matches EvalRow returning NULL.
	fstr := &ir.FString{
		Parts: []ir.FStringPart{
			{Text: "v="},
			{Expr: &ir.ColumnRef{Name: "a", Index: 0, Type: ir.TypeInt}},
			{Text: "/"},
			{Expr: &ir.Binary{
				Op:    token.TokenSlash,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				Right: &ir.ColumnRef{Name: "b", Index: 1, Type: ir.TypeInt},
			}},
		},
	}
	types := []ColumnType{{Type: record.TypeInt, Nullable: true}, {Type: record.TypeInt, Nullable: false}}
	ev, err := NewExprEvaluator(fstr, types, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator: %v", err)
	}
	rowVal, err := ev.EvalRow(&EvalContext{Row: SliceRowView{record.NullValue(), record.IntValue(0)}})
	if err != nil || !rowVal.IsNull() {
		t.Fatalf("EvalRow = (%v, %v), want (NULL, nil)", rowVal, err)
	}
	ch, err := NewChunk(types, 2, nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	defer ch.Close()
	_ = ch.AppendRow([]record.Value{record.NullValue(), record.IntValue(0)})
	_ = ch.AppendRow([]record.Value{record.IntValue(5), record.IntValue(2)})
	vec, err := ev.EvalBatch(ctx, ch, nil, nil)
	if err != nil {
		t.Fatalf("EvalBatch failed on short-circuited NULL row: %v", err)
	}
	defer vec.Close()
	if !vec.IsNull(0) {
		t.Fatalf("row 0 = %v, want NULL", vec.GetValue(0))
	}
	if got := vec.GetValue(1).Text(); got != "v=5/0.5" {
		t.Fatalf("row 1 = %q, want %q", got, "v=5/0.5")
	}

	// Non-nil selection vector + 3-part cascading null narrowing.
	fstr3 := &ir.FString{
		Parts: []ir.FStringPart{
			{Expr: &ir.ColumnRef{Name: "a", Index: 0, Type: ir.TypeInt}},
			{Text: ":"},
			{Expr: &ir.ColumnRef{Name: "b", Index: 1, Type: ir.TypeInt}},
			{Text: ":"},
			{Expr: &ir.Binary{
				Op:    token.TokenSlash,
				Left:  &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
				Right: &ir.ColumnRef{Name: "b", Index: 1, Type: ir.TypeInt},
			}},
		},
	}
	types3 := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeInt, Nullable: true},
	}
	ev3, err := NewExprEvaluator(fstr3, types3, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator 3-part: %v", err)
	}
	ch3, err := NewChunk(types3, 4, nil)
	if err != nil {
		t.Fatalf("NewChunk ch3: %v", err)
	}
	defer ch3.Close()
	_ = ch3.AppendRow([]record.Value{record.IntValue(99), record.IntValue(0)}) // filtered out by sel
	_ = ch3.AppendRow([]record.Value{record.NullValue(), record.IntValue(0)})  // null at part 0
	_ = ch3.AppendRow([]record.Value{record.IntValue(2), record.NullValue()})  // null at part 1
	_ = ch3.AppendRow([]record.Value{record.IntValue(3), record.IntValue(2)})  // survives all parts
	_ = ch3.SetSelection([]uint32{1, 2, 3})
	vec3, err := ev3.EvalBatch(ctx, ch3, nil, nil)
	if err != nil {
		t.Fatalf("EvalBatch 3-part sel: %v", err)
	}
	defer vec3.Close()
	if vec3.Len() != 3 || !vec3.IsNull(0) || !vec3.IsNull(1) || vec3.GetValue(2).Text() != "3:2:0.5" {
		t.Fatalf("3-part sel unexpected results: len=%d r0null=%v r1null=%v r2=%q",
			vec3.Len(), vec3.IsNull(0), vec3.IsNull(1), vec3.GetValue(2).Text())
	}
}

func TestValueToJSONBBytes_AndValidateJSONB(t *testing.T) {
	for _, tc := range []struct {
		name string
		val  record.Value
		want jsonb.Type
	}{
		{"null", record.NullValue(), jsonb.TypeNull},
		{"true", record.BoolValue(true), jsonb.TypeTrue},
		{"false", record.BoolValue(false), jsonb.TypeFalse},
		{"int", record.IntValue(-42), jsonb.TypeInt64},
		{"float", record.FloatValue(3.5), jsonb.TypeNumber},
		{"text", record.TextValue("hello"), jsonb.TypeString},
		{"date", record.DateValue(1), jsonb.TypeString},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := ValueToJSONBBytes(tc.val)
			if err != nil {
				t.Fatalf("ValueToJSONBBytes(%s): %v", tc.name, err)
			}
			if len(raw) == 0 || jsonb.Type(raw[0]) != tc.want {
				t.Fatalf("tag = %v, want %v", raw, tc.want)
			}
			if err := validateJSONB(raw); err != nil {
				t.Fatalf("validateJSONB(%s): %v", tc.name, err)
			}
		})
	}
	if _, err := ValueToJSONBBytes(record.FloatValue(math.NaN())); !errors.Is(err, record.ErrValueOutOfRange) {
		t.Fatalf("NaN err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := ValueToJSONBBytes(record.FloatValue(math.Inf(1))); !errors.Is(err, record.ErrValueOutOfRange) {
		t.Fatalf("Inf err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := ValueToJSONBBytes(record.TextValue("\xff")); !errors.Is(err, record.ErrInvalidUTF8) {
		t.Fatalf("invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}
	// validateJSONB must preserve ErrInvalidJSONB + ErrInvalidUTF8 wrapping.
	badUTF8 := make([]byte, 6)
	badUTF8[0] = byte(jsonb.TypeString)
	binary.LittleEndian.PutUint32(badUTF8[1:5], 1)
	badUTF8[5] = 0xff
	if err := validateJSONB(badUTF8); !errors.Is(err, record.ErrInvalidJSONB) ||
		!errors.Is(err, record.ErrInvalidUTF8) {
		t.Fatalf("validateJSONB badUTF8 err = %v, want ErrInvalidJSONB wrapping ErrInvalidUTF8", err)
	}
}

func TestEvalRowRefTupleAndCoalesceBatch_Parity(t *testing.T) {
	ctx := t.Context()
	types := []ColumnType{
		{Type: record.TypeInt, Nullable: true},
		{Type: record.TypeText, Nullable: true},
		{Type: record.TypeInt, Nullable: true},
	}
	ch, err := NewChunk(types, 3, nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	defer ch.Close()
	_ = ch.AppendRow([]record.Value{record.NullValue(), record.TextValue("a"), record.IntValue(10)})
	_ = ch.AppendRow([]record.Value{record.IntValue(2), record.NullValue(), record.IntValue(20)})
	_ = ch.AppendRow([]record.Value{record.NullValue(), record.TextValue("c"), record.NullValue()})

	// evalRowRefBatch direct CopyRowTo path.
	rowExpr := &ir.RowRef{Which: "this", Offset: 0, Names: []string{"a", "b"}}
	rowEv, err := NewExprEvaluator(rowExpr, types, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator row: %v", err)
	}
	rv, err := rowEv.EvalBatch(ctx, ch, nil, nil)
	if err != nil {
		t.Fatalf("EvalBatch row: %v", err)
	}
	defer rv.Close()
	if !rv.GetValue(0).StructFields()[0].IsNull() || rv.GetValue(0).StructFields()[1].Text() != "a" {
		t.Fatalf("row 0 unexpected: %v", rv.GetValue(0))
	}
	if rv.GetValue(1).StructFields()[0].Int64() != 2 || !rv.GetValue(1).StructFields()[1].IsNull() {
		t.Fatalf("row 1 unexpected: %v", rv.GetValue(1))
	}

	// evalTupleBatch direct CopyRowTo path.
	tupExpr := &ir.Tuple{
		Fields: []ir.TupleField{
			{Name: "x", Value: &ir.ColumnRef{Name: "a", Index: 0, Type: ir.TypeInt}},
			{Name: "y", Value: &ir.ColumnRef{Name: "b", Index: 1, Type: ir.TypeText}},
		},
	}
	tupEv, err := NewExprEvaluator(tupExpr, types, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator tuple: %v", err)
	}
	tv, err := tupEv.EvalBatch(ctx, ch, nil, nil)
	if err != nil {
		t.Fatalf("EvalBatch tuple: %v", err)
	}
	defer tv.Close()
	if tv.GetValue(2).StructFields()[1].Text() != "c" {
		t.Fatalf("tuple row 2 unexpected: %v", tv.GetValue(2))
	}

	// evalCoalesceNodesBatch selection ping-pong across multiple args.
	coalExpr := &ir.Call{
		Func: "std.coalesce",
		Args: []ir.CallArg{
			{Value: &ir.ColumnRef{Name: "a", Index: 0, Type: ir.TypeInt}},
			{Value: &ir.ColumnRef{Name: "c", Index: 2, Type: ir.TypeInt}},
			{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(99)}},
		},
	}
	coalEv, err := NewExprEvaluator(coalExpr, types, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator coalesce: %v", err)
	}
	cv, err := coalEv.EvalBatch(ctx, ch, nil, nil)
	if err != nil {
		t.Fatalf("EvalBatch coalesce: %v", err)
	}
	defer cv.Close()
	if cv.GetValue(0).Int64() != 10 || cv.GetValue(1).Int64() != 2 || cv.GetValue(2).Int64() != 99 {
		t.Fatalf("coalesce unexpected: %v %v %v", cv.GetValue(0), cv.GetValue(1), cv.GetValue(2))
	}
}

func TestTryEvalFilterNode_DeepConjunctionChain(t *testing.T) {
	ctx := t.Context()
	types := []ColumnType{{Type: record.TypeInt, Nullable: false}}
	ch, err := NewChunk(types, 4, nil)
	if err != nil {
		t.Fatalf("NewChunk: %v", err)
	}
	defer ch.Close()
	for i := range int64(4) {
		_ = ch.AppendRow([]record.Value{record.IntValue(i)})
	}
	var expr ir.Expr = &ir.Binary{
		Op:    token.TokenGte,
		Left:  &ir.ColumnRef{Name: "x", Index: 0, Type: ir.TypeInt},
		Right: &ir.Literal{Type: ir.TypeInt, Value: int64(1)},
	}
	for range 64 {
		expr = &ir.Binary{
			Op:   token.TokenAnd,
			Left: expr,
			Right: &ir.Binary{
				Op:    token.TokenLte,
				Left:  &ir.ColumnRef{Name: "x", Index: 0, Type: ir.TypeInt},
				Right: &ir.Literal{Type: ir.TypeInt, Value: int64(2)},
			},
		}
	}
	ev, err := NewExprEvaluator(expr, types, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator: %v", err)
	}
	sel, ok, err := tryEvalFilterNode(ctx, ev.root, ch, nil, make([]uint32, 0, 4), nil)
	if err != nil || !ok {
		t.Fatalf("tryEvalFilterNode = (%v, %v, %v), want ok", sel, ok, err)
	}
	if len(sel) != 2 || sel[0] != 1 || sel[1] != 2 {
		t.Fatalf("sel = %v, want [1 2]", sel)
	}
}
