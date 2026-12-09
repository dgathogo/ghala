package exec

import (
	"errors"
	"math"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

func TestEvalInternal_ToastAndCorruptJSONBAndDynamicLiteral(t *testing.T) {
	toastText, err := record.ToastValue(record.TypeText, record.ToastPointer{
		FirstPageID: 2, TotalByteLen: 64, ChunkCount: 1, PlainCRC32C: 1,
	})
	if err != nil {
		t.Fatalf("ToastValue err: %v", err)
	}
	if _, err := jsonGet("$.a", toastText); !errors.Is(err, record.ErrInvalidArgument) {
		t.Fatalf("jsonGet(toast) err = %v, want record.ErrInvalidArgument", err)
	}
	toastRow := SliceRowView{toastText}
	toastNode := &evalNode{children: []*evalNode{{expr: &prql.ColumnRef{Index: 0, Type: prql.TypeText}}}}
	if _, err := evalTextUnaryCall(
		toastNode,
		"std.text.lower",
		func(s string) string { return s },
		&EvalContext{Row: toastRow},
		nil,
	); !errors.Is(
		err,
		record.ErrInvalidArgument,
	) {
		t.Fatalf("evalTextUnaryCall(toast) err = %v, want record.ErrInvalidArgument", err)
	}
	predNode := &evalNode{children: []*evalNode{
		{expr: &prql.Literal{Type: prql.TypeText, Value: "a"}},
		{expr: &prql.ColumnRef{Index: 0, Type: prql.TypeText}},
	}}
	if _, err := evalTextPredCall(
		predNode,
		"std.text.contains",
		func(s, sub string) bool { return false },
		&EvalContext{Row: toastRow},
		nil,
	); !errors.Is(
		err,
		record.ErrInvalidArgument,
	) {
		t.Fatalf("evalTextPredCall(toast) err = %v, want record.ErrInvalidArgument", err)
	}
	lenNode := &evalNode{children: []*evalNode{{expr: &prql.ColumnRef{Index: 0, Type: prql.TypeText}}}}
	if _, err := evalTextSpecialCall(
		lenNode,
		"std.text.length",
		&EvalContext{Row: toastRow},
		nil,
	); !errors.Is(
		err,
		record.ErrInvalidArgument,
	) {
		t.Fatalf("evalTextSpecialCall(length, toast) err = %v, want record.ErrInvalidArgument", err)
	}

	// Corrupt NaN and +Inf in jsonb.TypeNumber
	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		bad := make([]byte, 9)
		bad[0] = byte(jsonb.TypeNumber)
		bits := math.Float64bits(f)
		for i := range 8 {
			bad[1+i] = byte(bits >> (8 * i))
		}
		if _, err := jsonbElemToValue(bad); !errors.Is(err, record.ErrInvalidJSONB) {
			t.Fatalf("jsonbElemToValue(%v) err = %v, want ErrInvalidJSONB", f, err)
		}
	}

	// evalDynamicLiteral coverage
	for _, tc := range []struct {
		v    any
		want record.Type
	}{
		{nil, record.TypeNull},
		{true, record.TypeBool},
		{int64(7), record.TypeInt},
		{int(8), record.TypeInt},
		{1.25, record.TypeFloat},
		{"hi", record.TypeText},
		{[]byte{1, 2}, record.TypeBlob},
	} {
		got, err := evalDynamicLiteral(tc.v)
		if err != nil {
			t.Fatalf("evalDynamicLiteral(%T) err: %v", tc.v, err)
		}
		if got.Type() != tc.want {
			t.Fatalf("evalDynamicLiteral(%T) type = %s, want %s", tc.v, got.Type(), tc.want)
		}
	}
	if _, err := evalDynamicLiteral(struct{}{}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("evalDynamicLiteral(struct) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := evalDynamicLiteral(string([]byte{0xff})); !errors.Is(err, record.ErrInvalidUTF8) {
		t.Fatalf("evalDynamicLiteral(bad utf8) err = %v, want ErrInvalidUTF8", err)
	}

	// evalDateCall TOAST guards
	dateNull := &prql.Literal{Type: prql.TypeNull}
	dateText := &prql.Literal{Type: prql.TypeText, Value: "day"}
	toastCol := &prql.ColumnRef{Index: 0, Type: prql.TypeText}
	for _, tc := range []struct {
		fn   string
		args []*evalNode
	}{
		{"std.date.trunc", []*evalNode{{expr: toastCol}, {expr: dateNull}}},
		{"std.date.trunc", []*evalNode{{expr: dateText}, {expr: toastCol}}},
		{"std.date.diff", []*evalNode{{expr: toastCol}, {expr: dateNull}, {expr: dateNull}}},
		{"std.date.diff", []*evalNode{{expr: dateText}, {expr: toastCol}, {expr: dateNull}}},
		{"std.date.diff", []*evalNode{{expr: dateText}, {expr: dateNull}, {expr: toastCol}}},
		{"std.date.to_text", []*evalNode{{expr: toastCol}, {expr: dateNull}}},
		{"std.date.to_text", []*evalNode{{expr: dateText}, {expr: toastCol}}},
	} {
		n := &evalNode{children: tc.args}
		if _, err := evalDateCall(
			n,
			tc.fn,
			&EvalContext{Row: toastRow},
			nil,
		); !errors.Is(
			err,
			record.ErrInvalidArgument,
		) {
			t.Fatalf("evalDateCall(%s, toast) err = %v, want record.ErrInvalidArgument", tc.fn, err)
		}
	}
}
