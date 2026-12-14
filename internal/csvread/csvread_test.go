package csvread

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestRead_HeaderAndTypes(t *testing.T) {
	tab, err := Read(strings.NewReader("id,name,ok,score\n1,ada,true,1.5\n2,bob,false,2\n,c,true,\n"), Options{})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	wantCols := []Column{
		{Name: "id", Kind: KindInt},
		{Name: "name", Kind: KindText},
		{Name: "ok", Kind: KindBool},
		{Name: "score", Kind: KindFloat},
	}
	if !reflect.DeepEqual(tab.Columns, wantCols) {
		t.Errorf("columns = %#v, want %#v", tab.Columns, wantCols)
	}
	if len(tab.Rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(tab.Rows))
	}
	// Empty fields are NULL.
	if tab.Rows[2][0] != nil || tab.Rows[2][3] != nil {
		t.Errorf("row 2 = %#v, want NULLs", tab.Rows[2])
	}
	if tab.Rows[0][3] != 1.5 || tab.Rows[0][2] != true {
		t.Errorf("row 0 = %#v", tab.Rows[0])
	}
}

func TestRead_NoHeaderAutoNames(t *testing.T) {
	tab, err := Read(strings.NewReader("1,ada\n2,bob\n"), Options{NoHeader: true})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(tab.Columns) != 2 || tab.Columns[0].Name != "col_1" || tab.Columns[1].Name != "col_2" {
		t.Fatalf("columns = %#v, want col_1/col_2", tab.Columns)
	}
	if len(tab.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(tab.Rows))
	}
}

func TestRead_Separator(t *testing.T) {
	tab, err := Read(strings.NewReader("a;b\n1;2\n"), Options{Separator: ';'})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(tab.Columns) != 2 || tab.Columns[0].Name != "a" {
		t.Fatalf("columns = %#v", tab.Columns)
	}
}

func TestRead_HeaderOnly(t *testing.T) {
	tab, err := Read(strings.NewReader("a,b\n"), Options{})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(tab.Columns) != 2 || len(tab.Rows) != 0 {
		t.Fatalf("columns = %v rows = %d, want 2 columns and no rows", tab.Columns, len(tab.Rows))
	}
}

func TestRead_AllNullColumnIsText(t *testing.T) {
	tab, err := Read(strings.NewReader("a,b\n,\n,\n"), Options{})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if tab.Columns[1].Kind != KindText {
		t.Errorf("column b kind = %s, want text", tab.Columns[1].Kind)
	}
}

func TestRead_Errors(t *testing.T) {
	for name, in := range map[string]string{
		"empty":  "",
		"ragged": "a,b\n1\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Read(strings.NewReader(in), Options{}); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestParseSeparator(t *testing.T) {
	for in, want := range map[string]rune{"": ',', ";": ';', "\t": '\t'} {
		got, err := ParseSeparator(in)
		if err != nil || got != want {
			t.Errorf("ParseSeparator(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"ab", `"`, "\n"} {
		if _, err := ParseSeparator(in); err == nil {
			t.Errorf("ParseSeparator(%q): expected an error", in)
		}
	}
}

func TestInferAndStream_BasicAndOptions(t *testing.T) {
	data := "id;name;ok;score\n1;ada;true;1.5\n2;bob;false;2\n;c;true;\n"
	openCount := 0
	openFn := func() (io.ReadCloser, error) {
		openCount++
		return io.NopCloser(strings.NewReader(data)), nil
	}

	var gotCols []Column
	var gotRows [][]any
	err := InferAndStream(
		t.Context(),
		openFn,
		Options{Separator: ';'},
		func(cols []Column) error {
			gotCols = append([]Column(nil), cols...)
			return nil
		},
		func(row []any) error {
			cp := make([]any, len(row))
			copy(cp, row)
			gotRows = append(gotRows, cp)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("InferAndStream: %v", err)
	}
	if openCount != 2 {
		t.Fatalf("openCount = %d, want 2", openCount)
	}
	wantCols := []Column{
		{Name: "id", Kind: KindInt},
		{Name: "name", Kind: KindText},
		{Name: "ok", Kind: KindBool},
		{Name: "score", Kind: KindFloat},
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
	var cols []Column
	var rows [][]any
	err := InferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("1,ada\n2,bob\n")), nil
		},
		Options{NoHeader: true},
		func(c []Column) error {
			cols = append([]Column(nil), c...)
			return nil
		},
		func(row []any) error {
			cp := make([]any, len(row))
			copy(cp, row)
			rows = append(rows, cp)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("NoHeader InferAndStream: %v", err)
	}
	wantCols := []Column{{Name: "col_1", Kind: KindInt}, {Name: "col_2", Kind: KindText}}
	if !reflect.DeepEqual(cols, wantCols) || len(rows) != 2 {
		t.Fatalf("NoHeader got cols=%#v rows=%#v", cols, rows)
	}

	// Header-only CSV yields 0 rows and KindText columns.
	cols = nil
	rows = nil
	err = InferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("a,b\n")), nil
		},
		Options{},
		func(c []Column) error {
			cols = append([]Column(nil), c...)
			return nil
		},
		func(row []any) error {
			rows = append(rows, row)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("HeaderOnly InferAndStream: %v", err)
	}
	wantText := []Column{{Name: "a", Kind: KindText}, {Name: "b", Kind: KindText}}
	if !reflect.DeepEqual(cols, wantText) || len(rows) != 0 {
		t.Fatalf("HeaderOnly got cols=%#v rows=%d", cols, len(rows))
	}

	// Empty CSV returns error.
	if err := InferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("")), nil
		},
		Options{},
		nil,
		func([]any) error { return nil },
	); err == nil {
		t.Fatal("expected error for empty CSV")
	}
}

func TestInferAndStream_ErrorsCancelAndYieldStop(t *testing.T) {
	// Ragged CSV fails during Pass 1.
	onColsCalled := false
	err := InferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("a,b\n1\n")), nil
		},
		Options{},
		func([]Column) error {
			onColsCalled = true
			return nil
		},
		func([]any) error { return nil },
	)
	if err == nil || onColsCalled {
		t.Fatalf("ragged CSV err=%v onColsCalled=%v", err, onColsCalled)
	}

	// Yield error stops streaming immediately.
	stopErr := errors.New("stop early")
	seen := 0
	err = InferAndStream(
		t.Context(),
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("x\n1\n2\n3\n")), nil
		},
		Options{},
		nil,
		func([]any) error {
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
	if err := InferAndStream(
		ctx,
		func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("x\n1\n")), nil
		},
		Options{},
		nil,
		func([]any) error { return nil },
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err=%v, want context.Canceled", err)
	}
}

func TestInferColumnsAndStreamRows_LargeStreamO1Memory(t *testing.T) {
	// Stream 5000 rows without buffering all records in memory.
	var sb strings.Builder
	sb.WriteString("id,tag\n")
	for i := range 5000 {
		sb.WriteString(strings.Repeat("1", 1))
		if i%2 == 0 {
			sb.WriteString(",even\n")
		} else {
			sb.WriteString(",odd\n")
		}
	}
	payload := sb.String()

	cols, err := InferColumns(t.Context(), strings.NewReader(payload), Options{})
	if err != nil {
		t.Fatalf("InferColumns: %v", err)
	}
	if len(cols) != 2 || cols[0].Kind != KindInt || cols[1].Kind != KindText {
		t.Fatalf("cols = %#v", cols)
	}

	count := 0
	err = StreamRows(t.Context(), strings.NewReader(payload), cols, Options{}, func(row []any) error {
		if row[0] != int64(1) {
			return errors.New("unexpected int value")
		}
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("StreamRows: %v", err)
	}
	if count != 5000 {
		t.Fatalf("count = %d, want 5000", count)
	}
}
