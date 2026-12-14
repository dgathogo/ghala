package stmt

import (
	"bytes"
	"io"
	"testing"
	"unicode/utf8"
)

// Fuzz target for CSV streaming and type inference:
//   - csvInferAndStream returns typed columns and rows or an error — never panics — on arbitrary bytes.
//   - On success every row has exactly one value per column, and each non-nil
//     value's Go type matches its column's inferred csvKind.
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
			func(row []any) error {
				if len(row) != len(cols) {
					t.Fatalf("row %d has %d values for %d columns", ri, len(row), len(cols))
				}
				for ci, v := range row {
					if v == nil {
						continue
					}
					switch cols[ci].Kind {
					case csvKindInt:
						if _, ok := v.(int64); !ok {
							t.Fatalf("row %d col %d: %T for csvKindInt", ri, ci, v)
						}
					case csvKindFloat:
						if _, ok := v.(float64); !ok {
							t.Fatalf("row %d col %d: %T for csvKindFloat", ri, ci, v)
						}
					case csvKindBool:
						if _, ok := v.(bool); !ok {
							t.Fatalf("row %d col %d: %T for csvKindBool", ri, ci, v)
						}
					case csvKindText:
						if _, ok := v.(string); !ok {
							t.Fatalf("row %d col %d: %T for csvKindText", ri, ci, v)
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
