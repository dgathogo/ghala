package plan

import (
	"bytes"
	"errors"
	"math"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

func TestPlanExpr_LiteralConversionsAndErrors(t *testing.T) {
	// dynamicLiteralToRecordValue (TypeUnknown): verify both Type and decoded value.
	dynOK := []struct {
		name  string
		in    any
		want  record.Type
		check func(t *testing.T, v record.Value)
	}{
		{"nil", nil, record.TypeNull, func(t *testing.T, v record.Value) {
			t.Helper()
			if !v.IsNull() {
				t.Fatalf("expected null, got %+v", v)
			}
		}},
		{"bool", true, record.TypeBool, func(t *testing.T, v record.Value) {
			t.Helper()
			if !v.Bool() {
				t.Fatalf("Bool() = false, want true")
			}
		}},
		{"int64", int64(7), record.TypeInt, func(t *testing.T, v record.Value) {
			t.Helper()
			if v.Int64() != 7 {
				t.Fatalf("Int64() = %d, want 7", v.Int64())
			}
		}},
		{"int", int(9), record.TypeInt, func(t *testing.T, v record.Value) {
			t.Helper()
			if v.Int64() != 9 {
				t.Fatalf("Int64() = %d, want 9", v.Int64())
			}
		}},
		{"float64", 1.5, record.TypeFloat, func(t *testing.T, v record.Value) {
			t.Helper()
			if v.Float64() != 1.5 {
				t.Fatalf("Float64() = %g, want 1.5", v.Float64())
			}
		}},
		{"text", "ok", record.TypeText, func(t *testing.T, v record.Value) {
			t.Helper()
			if v.Text() != "ok" {
				t.Fatalf("Text() = %q, want ok", v.Text())
			}
		}},
		{"blob", []byte{1, 2}, record.TypeBlob, func(t *testing.T, v record.Value) {
			t.Helper()
			if !bytes.Equal(v.Bytes(), []byte{1, 2}) {
				t.Fatalf("Bytes() = %x, want 0102", v.Bytes())
			}
		}},
	}
	for _, tc := range dynOK {
		t.Run("dyn_"+tc.name, func(t *testing.T) {
			v, err := literalToRecordValue(&ir.Literal{Value: tc.in, Type: ir.TypeUnknown})
			if err != nil {
				t.Fatalf("literalToRecordValue(%T): %v", tc.in, err)
			}
			if v.Type() != tc.want {
				t.Fatalf("type = %s, want %s", v.Type(), tc.want)
			}
			tc.check(t, v)
		})
	}
	if _, err := dynamicLiteralToRecordValue(string([]byte{0xff, 0xfe})); !errors.Is(err, record.ErrInvalidUTF8) {
		t.Fatalf("invalid utf8 err = %v, want ErrInvalidUTF8", err)
	}
	if _, err := dynamicLiteralToRecordValue(struct{}{}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("unsupported dynamic err = %v, want ErrInvalidPlan", err)
	}

	// intLiteralToRecordValue & floatLiteralToRecordValue
	if v, err := intLiteralToRecordValue(int(4)); err != nil || v.Type() != record.TypeInt || v.Int64() != 4 {
		t.Fatalf("intLiteral(int) = (%v, %v)", v, err)
	}
	if v, err := intLiteralToRecordValue(int64(8)); err != nil || v.Type() != record.TypeInt || v.Int64() != 8 {
		t.Fatalf("intLiteral(int64) = (%v, %v)", v, err)
	}
	if _, err := intLiteralToRecordValue("bad"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("intLiteral(string) err = %v, want ErrInvalidPlan", err)
	}
	if v, err := floatLiteralToRecordValue(float32(2.5)); err != nil ||
		v.Type() != record.TypeFloat || v.Float64() != 2.5 {
		t.Fatalf("floatLiteral(float32) = (%v, %v)", v, err)
	}
	if v, err := floatLiteralToRecordValue(int64(3)); err != nil ||
		v.Type() != record.TypeFloat || v.Float64() != 3.0 {
		t.Fatalf("floatLiteral(int64) = (%v, %v)", v, err)
	}
	if v, err := floatLiteralToRecordValue(int(5)); err != nil ||
		v.Type() != record.TypeFloat || v.Float64() != 5.0 {
		t.Fatalf("floatLiteral(int) = (%v, %v)", v, err)
	}
	if _, err := floatLiteralToRecordValue("bad"); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("floatLiteral(string) err = %v, want ErrInvalidPlan", err)
	}

	// Typed literal conversions & malformed / boundary errors.
	if v, err := literalToRecordValue(&ir.Literal{Value: int32(10), Type: ir.TypeDate}); err != nil ||
		v.Type() != record.TypeDate || v.DateDays() != 10 {
		t.Fatalf("date(int32) = (%v, %v)", v, err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int64(11), Type: ir.TypeDate}); err != nil ||
		v.Type() != record.TypeDate || v.DateDays() != 11 {
		t.Fatalf("date(int64) = (%v, %v)", v, err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int64(math.MinInt32), Type: ir.TypeDate}); err != nil ||
		v.Type() != record.TypeDate || v.DateDays() != math.MinInt32 {
		t.Fatalf("date(MinInt32) = (%v, %v)", v, err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int64(math.MaxInt32), Type: ir.TypeDate}); err != nil ||
		v.Type() != record.TypeDate || v.DateDays() != math.MaxInt32 {
		t.Fatalf("date(MaxInt32) = (%v, %v)", v, err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: int64(math.MaxInt32 + 1), Type: ir.TypeDate}); !errors.Is(
		err,
		record.ErrValueOutOfRange,
	) {
		t.Fatalf("date upper overflow err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: int64(math.MinInt32 - 1), Type: ir.TypeDate}); !errors.Is(
		err,
		record.ErrValueOutOfRange,
	) {
		t.Fatalf("date lower underflow err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: "not-a-date", Type: ir.TypeDate}); !errors.Is(
		err,
		ErrInvalidPlan,
	) {
		t.Fatalf("bad date err = %v, want ErrInvalidPlan", err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int64(1000), Type: ir.TypeTime}); err != nil ||
		v.Type() != record.TypeTime || v.TimeNanos() != 1000 {
		t.Fatalf("time(int64) = (%v, %v)", v, err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: "bad-time", Type: ir.TypeTime}); !errors.Is(
		err,
		ErrInvalidPlan,
	) {
		t.Fatalf("bad time err = %v, want ErrInvalidPlan", err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: "bad-ts", Type: ir.TypeTimestamp}); !errors.Is(
		err,
		ErrInvalidPlan,
	) {
		t.Fatalf("bad timestamp err = %v, want ErrInvalidPlan", err)
	}
	var raw16 [16]byte
	raw16[0] = 0xab
	if v, err := literalToRecordValue(&ir.Literal{Value: raw16, Type: ir.TypeUUID}); err != nil ||
		v.Type() != record.TypeUUID || v.UUID() != raw16 {
		t.Fatalf("uuid([16]byte) = (%v, %v)", v, err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: "bad-uuid", Type: ir.TypeUUID}); !errors.Is(
		err,
		ErrInvalidPlan,
	) {
		t.Fatalf("bad uuid err = %v, want ErrInvalidPlan", err)
	}
	wantJSONB, err := jsonb.Encode([]byte(`{"k":1}`))
	if err != nil {
		t.Fatalf("jsonb.Encode: %v", err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: []byte(`{"k":1}`), Type: ir.TypeJSON}); err != nil ||
		v.Type() != record.TypeJSON || !bytes.Equal(v.Bytes(), wantJSONB) {
		t.Fatalf("json([]byte) = (%v, %v), want jsonb %x", v, err, wantJSONB)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: `{"k":1}`, Type: ir.TypeJSON}); err != nil ||
		v.Type() != record.TypeJSON || !bytes.Equal(v.Bytes(), wantJSONB) {
		t.Fatalf("json(string) = (%v, %v), want jsonb %x", v, err, wantJSONB)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int16(2), Type: ir.TypeEnum}); err != nil ||
		v.Type() != record.TypeEnum || v.Enum() != 2 {
		t.Fatalf("enum(int16) = (%v, %v)", v, err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int64(3), Type: ir.TypeEnum}); err != nil ||
		v.Type() != record.TypeEnum || v.Enum() != 3 {
		t.Fatalf("enum(int64) = (%v, %v)", v, err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int64(math.MinInt16), Type: ir.TypeEnum}); err != nil ||
		v.Type() != record.TypeEnum || v.Enum() != math.MinInt16 {
		t.Fatalf("enum(MinInt16) = (%v, %v)", v, err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: int64(math.MaxInt16), Type: ir.TypeEnum}); err != nil ||
		v.Type() != record.TypeEnum || v.Enum() != math.MaxInt16 {
		t.Fatalf("enum(MaxInt16) = (%v, %v)", v, err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: int64(math.MaxInt16 + 1), Type: ir.TypeEnum}); !errors.Is(
		err,
		record.ErrValueOutOfRange,
	) {
		t.Fatalf("enum upper overflow err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: int64(math.MinInt16 - 1), Type: ir.TypeEnum}); !errors.Is(
		err,
		record.ErrValueOutOfRange,
	) {
		t.Fatalf("enum lower underflow err = %v, want ErrValueOutOfRange", err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: "bad-bool", Type: ir.TypeBool}); !errors.Is(
		err,
		ErrInvalidPlan,
	) {
		t.Fatalf("bad bool err = %v, want ErrInvalidPlan", err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: 123, Type: ir.TypeText}); !errors.Is(
		err,
		ErrInvalidPlan,
	) {
		t.Fatalf("bad text err = %v, want ErrInvalidPlan", err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: string([]byte{0xff}), Type: ir.TypeText}); !errors.Is(
		err,
		record.ErrInvalidUTF8,
	) {
		t.Fatalf("invalid utf8 text err = %v, want ErrInvalidUTF8", err)
	}
	if v, err := literalToRecordValue(&ir.Literal{Value: "ab", Type: ir.TypeBlob}); err != nil ||
		v.Type() != record.TypeBlob || string(v.Bytes()) != "ab" {
		t.Fatalf("blob(string) = (%v, %v)", v, err)
	}
	if _, err := literalToRecordValue(&ir.Literal{Value: 123, Type: ir.TypeBlob}); !errors.Is(
		err,
		ErrInvalidPlan,
	) {
		t.Fatalf("bad blob err = %v, want ErrInvalidPlan", err)
	}

	// wrapRecordParseErr preserves non-ErrInvalidArgument errors verbatim.
	sentinel := errors.New("other")
	if got := wrapRecordParseErr(sentinel); !errors.Is(got, sentinel) || errors.Is(got, ErrInvalidPlan) {
		t.Fatalf("wrapRecordParseErr(sentinel) = %v", got)
	}
	if got := wrapRecordParseErr(record.ErrInvalidArgument); !errors.Is(got, ErrInvalidPlan) ||
		!errors.Is(got, record.ErrInvalidArgument) {
		t.Fatalf("wrapRecordParseErr(ErrInvalidArgument) = %v", got)
	}

	// exprToRecordValue unary + / - including math.MinInt64 overflow guard.
	if v, ok, err := exprToRecordValue(
		&ir.Unary{Op: token.TokenPlus, Expr: &ir.Literal{Value: int64(5), Type: ir.TypeInt}},
		nil,
	); err != nil || !ok || v.Type() != record.TypeInt || v.Int64() != 5 {
		t.Fatalf("unary +int = (%v, %v, %v)", v, ok, err)
	}
	if _, ok, err := exprToRecordValue(
		&ir.Unary{Op: token.TokenPlus, Expr: &ir.Literal{Value: "x", Type: ir.TypeText}},
		nil,
	); err != nil || ok {
		t.Fatalf("unary +text = (%v, %v), want false", ok, err)
	}
	if _, ok, err := exprToRecordValue(
		&ir.Unary{Op: token.TokenMinus, Expr: &ir.Literal{Value: int64(math.MinInt64), Type: ir.TypeInt}},
		nil,
	); err != nil || ok {
		t.Fatalf("unary -MinInt64 = (%v, %v), want false", ok, err)
	}
	if v, ok, err := exprToRecordValue(
		&ir.Unary{Op: token.TokenMinus, Expr: &ir.Literal{Value: 2.5, Type: ir.TypeFloat}},
		nil,
	); err != nil || !ok || v.Type() != record.TypeFloat || v.Float64() != -2.5 {
		t.Fatalf("unary -float = (%v, %v, %v)", v, ok, err)
	}
	if v, ok, err := exprToRecordValue(&ir.BlobLit{Data: []byte{0xde, 0xad}}, nil); err != nil || !ok ||
		v.Type() != record.TypeBlob || !bytes.Equal(v.Bytes(), []byte{0xde, 0xad}) {
		t.Fatalf("blob = (%v, %v, %v)", v, ok, err)
	}
	if v, ok, err := exprToRecordValue(&ir.EnumRef{Value: 4}, nil); err != nil || !ok ||
		v.Type() != record.TypeEnum || v.Enum() != 4 {
		t.Fatalf("enum = (%v, %v, %v)", v, ok, err)
	}
	if _, ok, err := exprToRecordValue(nil, nil); err != nil || ok {
		t.Fatalf("nil expr = (%v, %v)", ok, err)
	}
}

func TestPlanExpr_TypeIdentityAndExprEqual(t *testing.T) {
	// mergeTypeIdentity / reconcileTwoExprIdentities
	e1 := typeIdentity{typ: ir.TypeEnum, typeName: "Role", enumID: 1}
	e2 := typeIdentity{typ: ir.TypeEnum, enumID: 1}
	eDiff := typeIdentity{typ: ir.TypeEnum, typeName: "Status", enumID: 2}
	if got := mergeTypeIdentity(e1, e2); got.typ != ir.TypeEnum || got.enumID != 1 || got.typeName != "Role" {
		t.Fatalf("merge matching enum = %+v", got)
	}
	if got := mergeTypeIdentity(typeIdentity{typ: ir.TypeEnum}, e1); got.typ != ir.TypeEnum ||
		got.enumID != 1 || got.typeName != "Role" {
		t.Fatalf("merge zero+enum = %+v", got)
	}
	if got := mergeTypeIdentity(e1, eDiff); got.typ != ir.TypeUnknown {
		t.Fatalf("merge mismatched enum = %+v, want TypeUnknown", got)
	}

	s1 := typeIdentity{
		typ:    ir.TypeComposite,
		fields: []ir.Column{{FieldID: 1, Name: "a", Type: ir.TypeInt}},
	}
	s2 := typeIdentity{
		typ:    ir.TypeComposite,
		fields: []ir.Column{{FieldID: 1, Name: "A", Type: ir.TypeInt}},
	}
	sMismatch := typeIdentity{
		typ:    ir.TypeComposite,
		fields: []ir.Column{{FieldID: 2, Name: "a", Type: ir.TypeInt}},
	}
	if got := mergeTypeIdentity(s1, s2); got.typ != ir.TypeComposite || len(got.fields) != 1 ||
		got.fields[0].FieldID != 1 || got.fields[0].Type != ir.TypeInt || got.fields[0].Name != "a" {
		t.Fatalf("merge matching struct = %+v", got)
	}
	if got := mergeTypeIdentity(s1, sMismatch); got.typ != ir.TypeComposite || len(got.fields) != 0 {
		t.Fatalf("merge mismatched struct field id = %+v, want stripped fields", got)
	}
	if got := mergeTypeIdentity(s1, typeIdentity{typ: ir.TypeComposite}); got.typ != ir.TypeComposite ||
		len(got.fields) != 0 {
		t.Fatalf("merge len mismatch = %+v, want stripped fields", got)
	}

	nullLit := &ir.Literal{Value: nil, Type: ir.TypeNull}
	intLit := &ir.Literal{Value: int64(1), Type: ir.TypeInt}
	unkLit := &ir.Literal{Value: int64(1), Type: ir.TypeUnknown}
	enumLit := &ir.EnumRef{EnumID: 7, TypeName: "Role", Value: 1, Type: ir.TypeEnum}
	if typ, name, eid, flds := reconcileTwoExprIdentities(nullLit, nullLit, ir.TypeText, nil); typ != ir.TypeText ||
		name != "" || eid != 0 || flds != nil {
		t.Fatalf("reconcile null+null = (%v, %q, %d, %v)", typ, name, eid, flds)
	}
	if typ, name, eid, flds := reconcileTwoExprIdentities(unkLit, intLit, ir.TypeText, nil); typ != ir.TypeUnknown ||
		name != "" || eid != 0 || flds != nil {
		t.Fatalf("reconcile unknown+int = (%v, %q, %d, %v)", typ, name, eid, flds)
	}
	if typ, name, eid, flds := reconcileTwoExprIdentities(nullLit, enumLit, ir.TypeText, nil); typ != ir.TypeEnum ||
		name != "Role" || eid != 7 || flds != nil {
		t.Fatalf("reconcile null+enum = (%v, %q, %d, %v)", typ, name, eid, flds)
	}
	if typ, name, eid, flds := reconcileTwoExprIdentities(enumLit, nullLit, ir.TypeText, nil); typ != ir.TypeEnum ||
		name != "Role" || eid != 7 || flds != nil {
		t.Fatalf("reconcile enum+null = (%v, %q, %d, %v)", typ, name, eid, flds)
	}

	// exprEqual equal & unequal checks across variants + exact maxExprWalkDepth boundary.
	if !exprEqual(&ir.BlobLit{Data: []byte{1}}, &ir.BlobLit{Data: []byte{1}}) ||
		exprEqual(&ir.BlobLit{Data: []byte{1}}, &ir.BlobLit{Data: []byte{2}}) {
		t.Fatal("unexpected BlobLit equality")
	}
	if !exprEqual(&ir.EnumRef{EnumID: 1, Value: 2}, &ir.EnumRef{EnumID: 1, Value: 2}) ||
		exprEqual(&ir.EnumRef{EnumID: 1, Value: 2}, &ir.EnumRef{EnumID: 2, Value: 2}) ||
		exprEqual(&ir.EnumRef{EnumID: 1, Value: 2}, &ir.EnumRef{EnumID: 1, Value: 3}) {
		t.Fatal("unexpected EnumRef equality")
	}
	if !exprEqual(&ir.Param{Name: "x"}, &ir.Param{Name: "x"}) ||
		exprEqual(&ir.Param{Index: 1}, &ir.Param{Index: 2}) {
		t.Fatal("unexpected Param equality")
	}
	if !exprEqual(
		&ir.Unary{Op: token.TokenMinus, Expr: intLit},
		&ir.Unary{Op: token.TokenMinus, Expr: intLit},
	) || exprEqual(
		&ir.Unary{Op: token.TokenMinus, Expr: intLit},
		&ir.Unary{Op: token.TokenPlus, Expr: intLit},
	) {
		t.Fatal("unexpected Unary equality")
	}
	if !exprEqual(
		&ir.IsNull{Expr: intLit, Not: true},
		&ir.IsNull{Expr: intLit, Not: true},
	) || exprEqual(
		&ir.IsNull{Expr: intLit, Not: true},
		&ir.IsNull{Expr: intLit, Not: false},
	) {
		t.Fatal("unexpected IsNull equality")
	}
	callA := &ir.Call{Func: "std.text.lower", Args: []ir.CallArg{{Name: "s", Value: intLit}}}
	callB := &ir.Call{Func: "std.text.lower", Args: []ir.CallArg{{Name: "S", Value: intLit}}}
	if !exprEqual(callA, callB) {
		t.Fatal("expected case-insensitive arg name Call equality")
	}
	if exprEqual(callA, &ir.Call{Func: "std.text.lower"}) {
		t.Fatal("expected unequal arg-length Call")
	}
	if exprEqual(intLit, &ir.Literal{Value: 1.0, Type: ir.TypeFloat}) {
		t.Fatal("expected unequal int vs float Literal")
	}
	if !exprEqual(nullLit, &ir.Literal{Value: nil, Type: ir.TypeInt}) {
		t.Fatal("expected null literal equality")
	}
	if !exprEqualDepth(nil, nil, 0) || exprEqualDepth(nil, intLit, 0) {
		t.Fatal("unexpected nil expr equality")
	}
	atLimit := ir.Expr(intLit)
	for range maxExprWalkDepth {
		atLimit = &ir.Unary{Op: token.TokenMinus, Expr: atLimit}
	}
	if !exprEqual(atLimit, atLimit) {
		t.Fatal("expected exprEqual true at exact maxExprWalkDepth")
	}
	overLimit := &ir.Unary{Op: token.TokenMinus, Expr: atLimit}
	if exprEqual(overLimit, overLimit) {
		t.Fatal("expected exprEqual false at maxExprWalkDepth+1")
	}
}
