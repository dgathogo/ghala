package stmt

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/jsonb"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: a json column accepts a JSON text string, raw JSON bytes, a
// map[string]any, or an array literal ([]any), and stores the binary JSONB
// payload the row encoder requires. Invalid JSON is a loud type error, never
// a silent store. NULL passes through (the row's null bitmap owns it).

func TestValidateAndConvertValue_JSONColumn(t *testing.T) {
	meta := table.ColumnMeta{Name: "tags", TypeID: encoding.TypeJSONB}

	tests := []struct {
		name    string
		val     any
		wantErr error
	}{
		{"JSON text string", `{"k": 1}`, nil},
		{"array literal", []any{"a", "b"}, nil},
		{"nested array", []any{int64(1), []any{"x", "y"}}, nil},
		{"map", map[string]any{"k": int64(1)}, nil},
		{"raw bytes", []byte(`{"k": 1}`), nil},
		{"tuple literal", &exec.TupleValue{Fields: []exec.TupleFieldValue{{Name: "k", Value: int64(1)}}}, nil},
		{"nested tuple literal", &exec.TupleValue{Fields: []exec.TupleFieldValue{
			{Name: "outer", Value: &exec.TupleValue{Fields: []exec.TupleFieldValue{{Name: "inner", Value: "x"}}}},
			{Name: "arr", Value: []any{int64(1), "two"}},
		}}, nil},
		{"invalid JSON text is loud", `{"k":`, exec.ErrTypeMismatch},
		{"duplicate keys are loud", `{"k": 1, "k": 2}`, exec.ErrTypeMismatch},
		{"invalid UTF-8 text is loud", "\"\xff\xfe\"", exec.ErrTypeMismatch},
		{"int is not json", int64(1), exec.ErrTypeMismatch},
		{"bool is not json", true, exec.ErrTypeMismatch},
		{"unmarshalable map value is loud", map[string]any{"k": make(chan int)}, exec.ErrTypeMismatch},
		{"invalid UTF-8 map value is loud", map[string]any{"k": "\xff"}, exec.ErrTypeMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateAndConvertValue(meta, tc.val)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("val %v: no error, want %v", tc.val, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("val %v: %v", tc.val, err)
			}
			bin, ok := got.([]byte)
			if !ok {
				t.Fatalf("val %v: produced %T, want []byte (binary JSONB)", tc.val, got)
			}
			if len(bin) == 0 {
				t.Fatal("produced empty binary JSONB payload")
			}
			// The payload must be valid binary JSONB: it renders back to JSON.
			rendered, err := jsonb.ToJSON(bin)
			if err != nil {
				t.Fatalf("stored payload does not render: %v", err)
			}
			if len(rendered) == 0 {
				t.Fatal("rendered JSON is empty")
			}
		})
	}
}

// A json column value round-trips: the stored binary payload renders back to
// the JSON text of the original value.
func TestValidateAndConvertValue_JSONRoundTrip(t *testing.T) {
	meta := table.ColumnMeta{Name: "tags", TypeID: encoding.TypeJSONB}

	tests := []struct {
		name string
		val  any
		want string
	}{
		{"array literal", []any{"a", "b"}, `["a", "b"]`},
		{"map", map[string]any{"k": float64(1)}, `{"k": 1}`},
		{"text", `{"k": 1}`, `{"k": 1}`},
		{"tuple literal", &exec.TupleValue{Fields: []exec.TupleFieldValue{
			{Name: "k", Value: float64(1)},
			{Name: "nested", Value: &exec.TupleValue{Fields: []exec.TupleFieldValue{{Name: "in", Value: true}}}},
		}}, `{"k": 1, "nested": {"in": true}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin, err := ValidateAndConvertValue(meta, tc.val)
			if err != nil {
				t.Fatalf("val %v: %v", tc.val, err)
			}
			rendered, err := jsonb.ToJSON(bin.([]byte))
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			if string(rendered) != tc.want {
				t.Errorf("rendered = %s, want %s", rendered, tc.want)
			}
		})
	}
}
