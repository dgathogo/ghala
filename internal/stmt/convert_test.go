package stmt

import (
	"errors"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/table"
)

func TestValidateAndConvertValue_UUIDForms(t *testing.T) {
	meta := table.ColumnMeta{Name: "c", TypeID: encoding.TypeUUID}
	want, err := encoding.ParseUUID("018f2b3c-4d5e-7f00-8000-000000000001")
	if err != nil {
		t.Fatalf("ParseUUID: %v", err)
	}

	cases := []struct {
		name string
		val  any
	}{
		{"canonical string", "018f2b3c-4d5e-7f00-8000-000000000001"},
		{"raw [16]byte", [16]byte(want)},
		{"encoding.UUID", want},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateAndConvertValue(meta, tc.val)
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if got != want {
				t.Fatalf("converted = %v, want %v", got, want)
			}
		})
	}
}

func TestValidateAndConvertValue_AllTypes(t *testing.T) {
	tests := []struct {
		name    string
		meta    table.ColumnMeta
		val     any
		wantErr error
	}{
		{
			name: "int: int",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:  int(10),
		},
		{
			name: "int: int32",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:  int32(10),
		},
		{
			name: "int: int64",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:  int64(10),
		},
		{
			name:    "int: invalid",
			meta:    table.ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:     "bad",
			wantErr: exec.ErrTypeMismatch,
		},
		{
			name: "double: float64",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeDouble},
			val:  float64(3.14),
		},
		{
			name: "double: float32",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeDouble},
			val:  float32(3.14),
		},
		{
			name:    "double: invalid",
			meta:    table.ColumnMeta{Name: "c", TypeID: encoding.TypeDouble},
			val:     "bad",
			wantErr: exec.ErrTypeMismatch,
		},
		{
			name: "bool: bool",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeBoolean},
			val:  true,
		},
		{
			name:    "bool: invalid",
			meta:    table.ColumnMeta{Name: "c", TypeID: encoding.TypeBoolean},
			val:     int(1),
			wantErr: exec.ErrTypeMismatch,
		},
		{
			name: "varchar: string",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeVarchar},
			val:  "valid",
		},
		{
			name:    "varchar: invalid",
			meta:    table.ColumnMeta{Name: "c", TypeID: encoding.TypeVarchar},
			val:     123,
			wantErr: exec.ErrTypeMismatch,
		},
		{
			name: "blob: bytes",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeBlob},
			val:  []byte{0x00, 0xff},
		},
		{
			name: "blob: string",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeBlob},
			val:  "raw",
		},
		{
			name:    "blob: invalid",
			meta:    table.ColumnMeta{Name: "c", TypeID: encoding.TypeBlob},
			val:     123,
			wantErr: exec.ErrTypeMismatch,
		},
		{
			name: "uuid: uuid",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeUUID},
			val:  encoding.UUID{0x01},
		},
		{
			name: "uuid: canonical string",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeUUID},
			val:  "018f2b3c-4d5e-7f00-8000-000000000001",
		},
		{
			name: "uuid: raw [16]byte",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeUUID},
			val:  [16]byte{0x01},
		},
		{
			name:    "uuid: invalid",
			meta:    table.ColumnMeta{Name: "c", TypeID: encoding.TypeUUID},
			val:     "bad",
			wantErr: exec.ErrTypeMismatch,
		},
		{
			name: "timestamptz: timestamptz",
			meta: table.ColumnMeta{Name: "c", TypeID: encoding.TypeTimestampTZ},
			val:  encoding.TimestampTZFromTime(time.Now()),
		},
		{
			name:    "timestamptz: invalid",
			meta:    table.ColumnMeta{Name: "c", TypeID: encoding.TypeTimestampTZ},
			val:     "bad",
			wantErr: exec.ErrTypeMismatch,
		},
		{
			name: "composite: valid map",
			meta: table.ColumnMeta{
				Name:   "loc",
				TypeID: 100,
				CompositeFields: []catalog.CompositeField{
					{ID: 1, Name: "street", NotNull: true},
					{ID: 2, Name: "zip", NotNull: false},
				},
			},
			val: map[string]any{"street": "Main", "zip": int64(123)},
		},
		{
			name: "composite: missing not_null map",
			meta: table.ColumnMeta{
				Name:   "loc",
				TypeID: 100,
				CompositeFields: []catalog.CompositeField{
					{ID: 1, Name: "street", NotNull: true},
					{ID: 2, Name: "zip", NotNull: false},
				},
			},
			val:     map[string]any{"zip": int64(123)},
			wantErr: exec.ErrConstraintViolation,
		},
		{
			name: "composite: nil map",
			meta: table.ColumnMeta{
				Name:            "loc",
				TypeID:          100,
				IsNullable:      true,
				CompositeFields: []catalog.CompositeField{{ID: 1, Name: "street", NotNull: true}},
			},
			val: (map[string]any)(nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ValidateAndConvertValue(tt.meta, tt.val)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("expected error %v, got %v", tt.wantErr, err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
