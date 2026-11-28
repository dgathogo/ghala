// Package csvread parses a CSV document into a typed, in-memory table.
//
// It is a dependency-free, I/O-free leaf (standard library only) used by the
// engine's `create table … from_csv/from_text` import and by the front-end's
// argument validation. It reads from an io.Reader and performs no filesystem
// access, so the front-end can depend on it without acquiring an I/O edge. It
// performs no name or type resolution beyond CSV type inference, so it is
// reusable by any layer that can read bytes.
package csvread

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Kind is an inferred column type.
type Kind uint8

const (
	// KindText is the fallback when a column mixes types or holds non-numeric
	// text.
	KindText Kind = iota
	// KindInt is a column whose non-empty values all parse as integers.
	KindInt
	// KindFloat is a column whose non-empty values all parse as numbers, at
	// least one of them non-integer.
	KindFloat
	// KindBool is a column whose non-empty values all parse as booleans.
	KindBool
)

// Column is one parsed column: a name and an inferred type.
type Column struct {
	Name string
	Kind Kind
}

// Table is a parsed CSV document. Rows[i][j] is the value of column j in row i;
// a nil value is NULL. A value's Go type follows its column: int64 for KindInt,
// float64 for KindFloat, bool for KindBool, and string for KindText.
type Table struct {
	Columns []Column
	Rows    [][]any
}

// Options configures parsing.
type Options struct {
	// Separator is the field delimiter. The zero value means ','.
	Separator rune
	// NoHeader parses the first row as data and names the columns col_1, col_2,
	// …. The zero value treats the first row as the header.
	NoHeader bool
}

// Read parses a CSV document. The first record is the header unless
// Options.NoHeader is set; every record must have the same number of fields.
func Read(r io.Reader, opts Options) (*Table, error) {
	sep := opts.Separator
	if sep == 0 {
		sep = ','
	}
	cr := csv.NewReader(r)
	cr.Comma = sep
	records, err := cr.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, errors.New("csv: no records")
	}

	var header []string
	data := records
	if opts.NoHeader {
		header = autoNames(len(records[0]))
	} else {
		header = records[0]
		data = records[1:]
	}

	kinds := inferKinds(header, data)
	t := &Table{
		Columns: make([]Column, len(header)),
		Rows:    make([][]any, len(data)),
	}
	for i, name := range header {
		t.Columns[i] = Column{Name: name, Kind: kinds[i]}
	}
	for ri, rec := range data {
		row := make([]any, len(header))
		for ci := range header {
			v, err := convert(rec[ci], kinds[ci])
			if err != nil {
				return nil, fmt.Errorf("row %d column %q: %w", ri, header[ci], err)
			}
			row[ci] = v
		}
		t.Rows[ri] = row
	}
	return t, nil
}

// autoNames returns col_1, col_2, … for a headerless document.
func autoNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = "col_" + strconv.Itoa(i+1)
	}
	return names
}

// inferKinds infers each column's type from its non-empty values. The
// precedence is int > float > bool > text; a column with no non-empty value is
// text.
func inferKinds(header []string, data [][]string) []Kind {
	kinds := make([]Kind, len(header))
	for ci := range kinds {
		kinds[ci] = KindInt
		seen := false
		for _, rec := range data {
			if rec[ci] == "" {
				continue
			}
			if !seen {
				kinds[ci] = inferKind(rec[ci])
				seen = true
			} else {
				kinds[ci] = widen(kinds[ci], rec[ci])
			}
		}
		if !seen {
			kinds[ci] = KindText
		}
	}
	return kinds
}

func inferKind(s string) Kind {
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return KindInt
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return KindFloat
	}
	if _, err := strconv.ParseBool(s); err == nil {
		return KindBool
	}
	return KindText
}

// widen returns the column type that accommodates both cur and the value s.
func widen(cur Kind, s string) Kind {
	switch cur {
	case KindText:
		return KindText
	case KindInt:
		if _, err := strconv.ParseInt(s, 10, 64); err == nil {
			return KindInt
		}
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return KindFloat
		}
		return KindText
	case KindFloat:
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return KindFloat
		}
		return KindText
	case KindBool:
		if _, err := strconv.ParseBool(s); err == nil {
			return KindBool
		}
		return KindText
	default:
		return KindText
	}
}

// convert decodes one field to the column type; an empty field is NULL.
func convert(s string, kind Kind) (any, error) {
	if s == "" {
		return nil, nil
	}
	switch kind {
	case KindInt:
		return strconv.ParseInt(s, 10, 64)
	case KindFloat:
		return strconv.ParseFloat(s, 64)
	case KindBool:
		return strconv.ParseBool(s)
	default:
		return s, nil
	}
}

// String returns a human-readable name for the kind.
func (k Kind) String() string {
	switch k {
	case KindInt:
		return "int"
	case KindFloat:
		return "float"
	case KindBool:
		return "bool"
	default:
		return "text"
	}
}

// ParseSeparator validates a user-supplied separator string and returns its
// rune. An empty string defaults to ','.
func ParseSeparator(s string) (rune, error) {
	if s == "" {
		return ',', nil
	}
	runes := []rune(s)
	if len(runes) != 1 {
		return 0, fmt.Errorf("separator must be a single character, got %q", s)
	}
	if strings.ContainsRune("\"\r\n", runes[0]) {
		return 0, fmt.Errorf("separator %q is not allowed", runes[0])
	}
	return runes[0], nil
}
