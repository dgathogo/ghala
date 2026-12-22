package stmt

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"ghala.dev/internal/record"
)

func recordRowToAny(row []record.Value) []any {
	out := make([]any, len(row))
	for i, v := range row {
		if v.IsNull() {
			out[i] = nil
			continue
		}
		switch v.Type() {
		case record.TypeInt:
			out[i] = v.Int64()
		case record.TypeFloat:
			out[i] = v.Float64()
		case record.TypeBool:
			out[i] = v.Bool()
		default:
			out[i] = v.Text()
		}
	}
	return out
}

func TestInferColumns_AllNullIsText(t *testing.T) {
	cols, err := csvInferColumns(t.Context(), strings.NewReader("a,b\n,\n,\n"), csvOptions{})
	if err != nil {
		t.Fatalf("csvInferColumns: %v", err)
	}
	if len(cols) != 2 || cols[0].Kind != csvKindText || cols[1].Kind != csvKindText {
		t.Fatalf("cols = %#v, want all csvKindText", cols)
	}
}

func TestInferAndStream_BasicAndOptions(t *testing.T) {
	data := "id;name;ok;score\n1;ada;true;1.5\n2;bob;false;2\n;c;true;\n"
	openCount := 0
	openFn := func() (io.ReadCloser, error) {
		openCount++
		return io.NopCloser(strings.NewReader(data)), nil
	}

	var gotCols []csvColumn
	var gotRows [][]any
	err := csvInferAndStream(
		t.Context(),
		openFn,
		csvOptions{Separator: ';'},
		func(cols []csvColumn) error {
			gotCols = append([]csvColumn(nil), cols...)
			return nil
		},
		func(row []record.Value) error {
			gotRows = append(gotRows, recordRowToAny(row))
			return nil
		},
	)
	if err != nil {
		t.Fatalf("csvInferAndStream: %v", err)
	}
	if openCount != 2 {
		t.Fatalf("openCount = %d, want 2", openCount)
	}
	wantCols := []csvColumn{
		{Name: "id", Kind: csvKindInt},
		{Name: "name", Kind: csvKindText},
		{Name: "ok", Kind: csvKindBool},
		{Name: "score", Kind: csvKindFloat},
	}
	if !reflect.DeepEqual(gotCols, wantCols) {
		t.Fatalf("cols = %#v, want %#v", gotCols, wantCols)
	}
	wantRows := [][]any{
		{int64(1), "ada", true, 1.5},
		{int64(2), "bob", false, float64(2)},
		{nil, "c", true, nil},
	}
	if !reflect.DeepEqual(gotRows, wantRows) {
		t.Fatalf("rows = %#v, want %#v", gotRows, wantRows)
	}
}

func TestInferAndStream_NoHeaderAndHeaderOnlyAndEmpty(t *testing.T) {
	// NoHeader assigns col_1, col_2 and keeps first row as data.
	var cols []csvColumn
	var rows [][]any
	err := csvInferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("1,ada\n2,bob\n")), nil
		},
		csvOptions{NoHeader: true},
		func(c []csvColumn) error {
			cols = append([]csvColumn(nil), c...)
			return nil
		},
		func(row []record.Value) error {
			rows = append(rows, recordRowToAny(row))
			return nil
		},
	)
	if err != nil {
		t.Fatalf("NoHeader csvInferAndStream: %v", err)
	}
	wantCols := []csvColumn{{Name: "col_1", Kind: csvKindInt}, {Name: "col_2", Kind: csvKindText}}
	if !reflect.DeepEqual(cols, wantCols) || len(rows) != 2 {
		t.Fatalf("NoHeader got cols=%#v rows=%#v", cols, rows)
	}

	// Header-only CSV yields 0 rows and csvKindText columns.
	cols = nil
	rows = nil
	err = csvInferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("a,b\n")), nil
		},
		csvOptions{},
		func(c []csvColumn) error {
			cols = append([]csvColumn(nil), c...)
			return nil
		},
		func(row []record.Value) error {
			rows = append(rows, recordRowToAny(row))
			return nil
		},
	)
	if err != nil {
		t.Fatalf("HeaderOnly csvInferAndStream: %v", err)
	}
	wantText := []csvColumn{{Name: "a", Kind: csvKindText}, {Name: "b", Kind: csvKindText}}
	if !reflect.DeepEqual(cols, wantText) || len(rows) != 0 {
		t.Fatalf("HeaderOnly got cols=%#v rows=%d", cols, len(rows))
	}

	// Empty CSV returns error.
	if err := csvInferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("")), nil
		},
		csvOptions{},
		nil,
		func([]record.Value) error { return nil },
	); err == nil {
		t.Fatal("expected error for empty CSV")
	}
}

func TestInferAndStream_ErrorsCancelAndYieldStop(t *testing.T) {
	// Ragged CSV fails during Pass 1.
	onColsCalled := false
	err := csvInferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("a,b\n1\n")), nil
		},
		csvOptions{},
		func([]csvColumn) error {
			onColsCalled = true
			return nil
		},
		func([]record.Value) error { return nil },
	)
	if err == nil || onColsCalled {
		t.Fatalf("ragged CSV err=%v onColsCalled=%v", err, onColsCalled)
	}

	// Yield error stops streaming immediately.
	stopErr := errors.New("stop early")
	seen := 0
	err = csvInferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("x\n1\n2\n3\n")), nil
		},
		csvOptions{},
		nil,
		func([]record.Value) error {
			seen++
			if seen == 2 {
				return stopErr
			}
			return nil
		},
	)
	if !errors.Is(err, stopErr) || seen != 2 {
		t.Fatalf("yield stop err=%v seen=%d", err, seen)
	}

	// Canceled context stops without hanging.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := csvInferAndStream(
		ctx,
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("x\n1\n")), nil
		},
		csvOptions{},
		nil,
		func([]record.Value) error { return nil },
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err=%v, want context.Canceled", err)
	}
}

func TestInferColumnsAndStreamRows_LargeStreamO1Memory(t *testing.T) {
	// Stream 5000 rows without buffering all records in memory.
	var sb strings.Builder
	sb.WriteString("id,tag\n")
	for i := range 5000 {
		sb.WriteString("1")
		if i%2 == 0 {
			sb.WriteString(",even\n")
		} else {
			sb.WriteString(",odd\n")
		}
	}
	payload := sb.String()

	cols, err := csvInferColumns(t.Context(), strings.NewReader(payload), csvOptions{})
	if err != nil {
		t.Fatalf("csvInferColumns: %v", err)
	}
	if len(cols) != 2 || cols[0].Kind != csvKindInt || cols[1].Kind != csvKindText {
		t.Fatalf("cols = %#v", cols)
	}

	count := 0
	err = csvStreamRows(t.Context(), strings.NewReader(payload), cols, csvOptions{}, func(row []record.Value) error {
		if row[0].Type() != record.TypeInt || row[0].Int64() != int64(1) {
			return errors.New("unexpected int value")
		}
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("csvStreamRows: %v", err)
	}
	if count != 5000 {
		t.Fatalf("count = %d, want 5000", count)
	}
}
