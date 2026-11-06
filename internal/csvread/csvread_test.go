package csvread

import (
	"os"
	"path/filepath"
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

func TestReadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.csv")
	if err := os.WriteFile(path, []byte("id,name\n1,ada\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	tab, err := ReadFile(path, Options{})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(tab.Rows) != 1 || tab.Rows[0][1] != "ada" {
		t.Errorf("table = %#v", tab)
	}

	if _, err := ReadFile(filepath.Join(t.TempDir(), "missing.csv"), Options{}); err == nil {
		t.Error("expected an error for a missing file")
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

func BenchmarkRead(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("id,name,score,active\n")
	for range 1000 {
		sb.WriteString("42,station-")
		sb.WriteString(strings.Repeat("x", 20))
		sb.WriteString(",3.14,true\n")
	}
	data := sb.String()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Read(strings.NewReader(data), Options{}); err != nil {
			b.Fatal(err)
		}
	}
}
