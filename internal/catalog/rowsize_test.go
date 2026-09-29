package catalog

import (
	"errors"
	"strconv"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
)

// Contract tests for table row-size DDL precheck:
//   - Tables whose provable minimum encoded footprint exceeds encoding.MaxRowSize
//     must be rejected at DDL time (create table) with encoding.ErrRowTooLarge.

func TestAddTable_RejectsRowTooLarge(t *testing.T) {
	c := NewCatalog()

	// 1015 int64 columns:
	// 4 bytes header + 127 bytes null bitmap + 1015 * 8 (8120 bytes) = 8251 bytes > encoding.MaxRowSize.
	cols := make([]ColumnDef, 1015)
	for i := range cols {
		cols[i] = ColumnDef{
			Name:   "c" + strconv.Itoa(i),
			TypeID: encoding.TypeInt,
		}
	}

	_, err := c.AddTable("huge_table", 20, cols)
	if !errors.Is(err, encoding.ErrRowTooLarge) {
		t.Fatalf("expected encoding.ErrRowTooLarge, got %v", err)
	}
}
