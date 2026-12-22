package stmt

import (
	"bytes"
	"io"
	"testing"
	"unicode/utf8"

	"ghala.dev/internal/record"
)

// Fuzz target for CSV streaming and type inference:
//   - csvInferAndStream returns typed columns and rows or an error — never panics — on arbitrary bytes.
//   - On success every row has exactly one value per column, and each non-null
//     value's record.Type matches its column's inferred csvKind.
func FuzzInferAndStream(f *testing.F) {
	f.Add([]byte("a,b\n1,2\n"), uint8(','), false)
	f.Add([]byte("1,2,3\n4,5,6\n"), uint8(','), true)
	f.Add([]byte("x;y\n1;2\n"), uint8(';'), false)
	f.Add([]byte(""), uint8(','), false)
	f.Add([]byte("a,b\n1\n"), uint8(','), false)              // ragged row
	f.Add([]byte("a,b\n\"unterminated\n"), uint8(','), false) // unterminated quote

	f.Fuzz(func(t *testing.T, data []byte, sepByte uint8, noHeader bool) {
		sep := rune(sepByte)
		// csv.Reader rejects these delimiters; skip so the parser is exercised.
		if sep == 0 || sep == '"' || sep == '\r' || sep == '\n' || !utf8.ValidRune(sep) {
			return
		}
		var cols []csvColumn
		ri := 0
		err := csvInferAndStream(
			t.Context(),
			func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(data)), nil
			},
			csvOptions{Separator: sep, NoHeader: noHeader},
			func(c []csvColumn) error {
				cols = append([]csvColumn(nil), c...)
				return nil
			},
			func(row []record.Value) error {
				if len(row) != len(cols) {
					t.Fatalf("row %d has %d values for %d columns", ri, len(row), len(cols))
				}
				for ci, v := range row {
					if v.IsNull() {
						continue
					}
					switch cols[ci].Kind {
					case csvKindInt:
						if v.Type() != record.TypeInt {
							t.Fatalf("row %d col %d: %s for csvKindInt", ri, ci, v.Type())
						}
					case csvKindFloat:
						if v.Type() != record.TypeFloat {
							t.Fatalf("row %d col %d: %s for csvKindFloat", ri, ci, v.Type())
						}
					case csvKindBool:
						if v.Type() != record.TypeBool {
							t.Fatalf("row %d col %d: %s for csvKindBool", ri, ci, v.Type())
						}
					case csvKindText:
						if v.Type() != record.TypeText {
							t.Fatalf("row %d col %d: %s for csvKindText", ri, ci, v.Type())
						}
					}
				}
				ri++
				return nil
			},
		)
		if err != nil {
			return
		}
	})
}
