package csvread

import (
	"bytes"
	"testing"
	"unicode/utf8"
)

// Fuzz targets for the CSV reader. Contracts:
//   - Read returns a table or an error — never panics — on arbitrary bytes.
//   - On success every row has exactly one value per column, and each non-nil
//     value's Go type matches its column's inferred Kind.
//   - ParseSeparator returns a single rune or an error, and never a rune the
//     csv.Reader would reject (quote, CR, LF).

func FuzzRead(f *testing.F) {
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
		tbl, err := Read(bytes.NewReader(data), Options{Separator: sep, NoHeader: noHeader})
		if err != nil {
			return
		}
		for ri, row := range tbl.Rows {
			if len(row) != len(tbl.Columns) {
				t.Fatalf("row %d has %d values for %d columns", ri, len(row), len(tbl.Columns))
			}
			for ci, v := range row {
				if v == nil {
					continue
				}
				switch tbl.Columns[ci].Kind {
				case KindInt:
					if _, ok := v.(int64); !ok {
						t.Fatalf("row %d col %d: %T for KindInt", ri, ci, v)
					}
				case KindFloat:
					if _, ok := v.(float64); !ok {
						t.Fatalf("row %d col %d: %T for KindFloat", ri, ci, v)
					}
				case KindBool:
					if _, ok := v.(bool); !ok {
						t.Fatalf("row %d col %d: %T for KindBool", ri, ci, v)
					}
				case KindText:
					if _, ok := v.(string); !ok {
						t.Fatalf("row %d col %d: %T for KindText", ri, ci, v)
					}
				}
			}
		}
	})
}

func FuzzParseSeparator(f *testing.F) {
	f.Add("")
	f.Add(",")
	f.Add(";")
	f.Add("\t")
	f.Add("||")
	f.Add("\"")
	f.Add("\n")

	f.Fuzz(func(t *testing.T, s string) {
		r, err := ParseSeparator(s)
		if err != nil {
			return
		}
		if s == "" {
			if r != ',' {
				t.Fatalf("empty separator = %q, want ','", r)
			}
			return
		}
		if r == '"' || r == '\r' || r == '\n' {
			t.Fatalf("ParseSeparator accepted forbidden rune %q", r)
		}
		if len([]rune(s)) != 1 {
			t.Fatalf("ParseSeparator accepted multi-rune %q", s)
		}
	})
}
