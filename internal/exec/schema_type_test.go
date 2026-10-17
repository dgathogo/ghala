package exec

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: the storage→IR type mapping is total over the base types. A
// column of every concrete storage type reads back as the front-end type the
// language declares, so schema providers and information_schema report the
// declared type, not an unknown.

func TestIrTypeOf_BaseTypesTotal(t *testing.T) {
	tests := []struct {
		name   string
		typeID encoding.TypeID
		want   prql.Type
	}{
		{"int", encoding.TypeInt, prql.TypeInt},
		{"double", encoding.TypeDouble, prql.TypeFloat},
		{"varchar", encoding.TypeVarchar, prql.TypeText},
		{"boolean", encoding.TypeBoolean, prql.TypeBool},
		{"uuid", encoding.TypeUUID, prql.TypeUUID},
		{"jsonb", encoding.TypeJSONB, prql.TypeJSON},
		{"timestamptz", encoding.TypeTimestampTZ, prql.TypeTimestamp},
		{"date", encoding.TypeDate, prql.TypeDate},
		{"time", encoding.TypeTime, prql.TypeTime},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := irTypeOf(tc.typeID, nil); got != tc.want {
				t.Errorf("irTypeOf(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
