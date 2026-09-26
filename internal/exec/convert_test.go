package exec

import (
	"errors"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

func TestValidateAndConvertValue_AllTypes(t *testing.T) {
	tests := []struct {
		name    string
		meta    ColumnMeta
		val     any
		wantErr error
	}{
		{
			name: "int: int",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:  int(10),
		},
		{
			name: "int: int32",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:  int32(10),
		},
		{
			name: "int: int64",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:  int64(10),
		},
		{
			name:    "int: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeInt},
			val:     "bad",
			wantErr: ErrTypeMismatch,
		},
		{
			name: "double: float64",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeDouble},
			val:  float64(3.14),
		},
		{
			name: "double: float32",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeDouble},
			val:  float32(3.14),
		},
		{
			name:    "double: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeDouble},
			val:     "bad",
			wantErr: ErrTypeMismatch,
		},
		{
			name: "bool: bool",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeBoolean},
			val:  true,
		},
		{
			name:    "bool: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeBoolean},
			val:     int(1),
			wantErr: ErrTypeMismatch,
		},
		{
			name: "varchar: string",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeVarchar},
			val:  "valid",
		},
		{
			name:    "varchar: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeVarchar},
			val:     123,
			wantErr: ErrTypeMismatch,
		},
		{
			name: "blob: bytes",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeBlob},
			val:  []byte{0x01, 0x02},
		},
		{
			name:    "blob: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeBlob},
			val:     "bad",
			wantErr: ErrTypeMismatch,
		},
		{
			name: "uuid: uuid",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeUUID},
			val:  encoding.UUID{0x01},
		},
		{
			name:    "uuid: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeUUID},
			val:     "bad",
			wantErr: ErrTypeMismatch,
		},
		{
			name: "timestamptz: timestamptz",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeTimestampTZ},
			val:  encoding.TimestampTZFromTime(time.Now()),
		},
		{
			name:    "timestamptz: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeTimestampTZ},
			val:     "bad",
			wantErr: ErrTypeMismatch,
		},
		{
			name: "decimal: decimal",
			meta: ColumnMeta{Name: "c", TypeID: encoding.TypeDecimal},
			val:  encoding.Decimal{Unscaled: 123, Scale: 2},
		},
		{
			name:    "decimal: invalid",
			meta:    ColumnMeta{Name: "c", TypeID: encoding.TypeDecimal},
			val:     "bad",
			wantErr: ErrTypeMismatch,
		},
		{
			name:    "enum: invalid index",
			meta:    ColumnMeta{Name: "role", TypeID: 101, EnumValues: []string{"a"}},
			val:     encoding.EnumValue{TypeID: 101, Index: 99},
			wantErr: ErrInvalidEnumLabel,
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
