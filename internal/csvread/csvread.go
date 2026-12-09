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
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// ErrNoRecords is returned when a CSV input contains zero records.
var ErrNoRecords = errors.New("csv: no records")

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
		return nil, ErrNoRecords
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

// InferColumns scans a CSV document once in O(1) memory to determine column
// names and lossless inferred types.
func InferColumns(ctx context.Context, r io.Reader, opts Options) ([]Column, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if r == nil {
		return nil, errors.New("csv: nil reader")
	}
	sep := opts.Separator
	if sep == 0 {
		sep = ','
	}
	cr := csv.NewReader(r)
	cr.Comma = sep
	cr.ReuseRecord = true

	rec, err := cr.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, ErrNoRecords
		}
		return nil, err
	}

	var header []string
	var kinds []Kind
	var seen []bool
	updateKinds := func(r []string) {
		for ci, s := range r {
			if s == "" {
				continue
			}
			if !seen[ci] {
				kinds[ci] = inferKind(s)
				seen[ci] = true
			} else {
				kinds[ci] = widen(kinds[ci], s)
			}
		}
	}

	if opts.NoHeader {
		header = autoNames(len(rec))
		kinds = make([]Kind, len(header))
		seen = make([]bool, len(header))
		updateKinds(rec)
	} else {
		header = slices.Clone(rec)
		kinds = make([]Kind, len(header))
		seen = make([]bool, len(header))
	}

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		rec, err = cr.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		updateKinds(rec)
	}

	cols := make([]Column, len(header))
	for ci, name := range header {
		k := kinds[ci]
		if !seen[ci] {
			k = KindText
		}
		cols[ci] = Column{Name: name, Kind: k}
	}
	return cols, nil
}

// StreamRows streams converted rows from r in O(1) memory, invoking yield once
// per data row. Callers must not retain the slice passed to yield across calls.
func StreamRows(
	ctx context.Context,
	r io.Reader,
	cols []Column,
	opts Options,
	yield func([]any) error,
) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if r == nil || yield == nil {
		return errors.New("csv: nil reader or yield callback")
	}
	if len(cols) == 0 {
		return errors.New("csv: no columns")
	}
	sep := opts.Separator
	if sep == 0 {
		sep = ','
	}
	cr := csv.NewReader(r)
	cr.Comma = sep
	cr.ReuseRecord = true
	cr.FieldsPerRecord = len(cols)

	if !opts.NoHeader {
		if _, err := cr.Read(); err != nil {
			if errors.Is(err, io.EOF) {
				return ErrNoRecords
			}
			return err
		}
	}

	row := make([]any, len(cols))
	for rowIdx := 0; ; rowIdx++ {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rec, err := cr.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		for ci := range cols {
			v, cerr := convert(rec[ci], cols[ci].Kind)
			if cerr != nil {
				return fmt.Errorf("row %d column %q: %w", rowIdx, cols[ci].Name, cerr)
			}
			row[ci] = v
		}
		if err := yield(row); err != nil {
			return err
		}
	}
}

// InferAndStream performs a two-pass O(1)-memory CSV read via open: Pass 1
// infers column names and types and invokes onColumns (if non-nil), and Pass 2
// streams converted rows to yield.
func InferAndStream(
	ctx context.Context,
	open func() (io.ReadCloser, error),
	opts Options,
	onColumns func([]Column) error,
	yield func([]any) error,
) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if open == nil || yield == nil {
		return errors.New("csv: nil open or yield callback")
	}

	r1, err := open()
	if err != nil {
		return err
	}
	cols, inferErr := InferColumns(ctx, r1, opts)
	closeErr1 := r1.Close()
	if inferErr != nil {
		return inferErr
	}
	if closeErr1 != nil {
		return closeErr1
	}

	if onColumns != nil {
		if err := onColumns(cols); err != nil {
			return err
		}
	}

	r2, err := open()
	if err != nil {
		return err
	}
	streamErr := StreamRows(ctx, r2, cols, opts, yield)
	closeErr2 := r2.Close()
	if streamErr != nil {
		return streamErr
	}
	return closeErr2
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
