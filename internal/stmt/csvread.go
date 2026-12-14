// CSV streaming and O(1)-memory type inference for `create table … from_csv/from_text`.
package stmt

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
)

// csvKind is an inferred column type.
type csvKind uint8

const (
	csvKindText csvKind = iota
	csvKindInt
	csvKindFloat
	csvKindBool
)

// csvColumn is one parsed column: a name and an inferred type.
type csvColumn struct {
	Name string
	Kind csvKind
}

// csvOptions configures parsing.
type csvOptions struct {
	Separator rune
	NoHeader  bool
}

// csvInferColumns scans a CSV document once in O(1) memory to determine column
// names and lossless inferred types.
func csvInferColumns(ctx context.Context, r io.Reader, opts csvOptions) ([]csvColumn, error) {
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
	var kinds []csvKind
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
		kinds = make([]csvKind, len(header))
		seen = make([]bool, len(header))
		updateKinds(rec)
	} else {
		header = slices.Clone(rec)
		kinds = make([]csvKind, len(header))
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

	cols := make([]csvColumn, len(header))
	for ci, name := range header {
		k := kinds[ci]
		if !seen[ci] {
			k = csvKindText
		}
		cols[ci] = csvColumn{Name: name, Kind: k}
	}
	return cols, nil
}

// csvStreamRows streams converted rows from r in O(1) memory, invoking yield once
// per data row. Callers must not retain the slice passed to yield across calls.
func csvStreamRows(
	ctx context.Context,
	r io.Reader,
	cols []csvColumn,
	opts csvOptions,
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

// csvInferAndStream performs a two-pass O(1)-memory CSV read via open: Pass 1
// infers column names and types and invokes onColumns (if non-nil), and Pass 2
// streams converted rows to yield.
func csvInferAndStream(
	ctx context.Context,
	open func() (io.ReadCloser, error),
	opts csvOptions,
	onColumns func([]csvColumn) error,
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
	cols, inferErr := csvInferColumns(ctx, r1, opts)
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
	streamErr := csvStreamRows(ctx, r2, cols, opts, yield)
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

func inferKind(s string) csvKind {
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return csvKindInt
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return csvKindFloat
	}
	if _, err := strconv.ParseBool(s); err == nil {
		return csvKindBool
	}
	return csvKindText
}

// widen returns the column type that accommodates both cur and the value s.
func widen(cur csvKind, s string) csvKind {
	switch cur {
	case csvKindText:
		return csvKindText
	case csvKindInt:
		if _, err := strconv.ParseInt(s, 10, 64); err == nil {
			return csvKindInt
		}
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return csvKindFloat
		}
		return csvKindText
	case csvKindFloat:
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return csvKindFloat
		}
		return csvKindText
	case csvKindBool:
		if _, err := strconv.ParseBool(s); err == nil {
			return csvKindBool
		}
		return csvKindText
	default:
		return csvKindText
	}
}

// convert decodes one field to the column type; an empty field is NULL.
func convert(s string, kind csvKind) (any, error) {
	if s == "" {
		return nil, nil
	}
	switch kind {
	case csvKindInt:
		return strconv.ParseInt(s, 10, 64)
	case csvKindFloat:
		return strconv.ParseFloat(s, 64)
	case csvKindBool:
		return strconv.ParseBool(s)
	default:
		return s, nil
	}
}
