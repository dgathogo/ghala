package sema

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

func resolvePipelineOnly(t *testing.T, query string) *ir.Pipeline {
	t.Helper()
	stmt, err := parser.ParsePipeline(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	p, err := Resolve(stmt, usersProvider())
	if err != nil {
		t.Fatalf("resolve %q: %v", query, err)
	}
	return p
}

func resolveErr(t *testing.T, query string) error {
	t.Helper()
	stmt, err := parser.ParsePipeline(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	_, err = Resolve(stmt, usersProvider())
	return err
}

func lowerImport(t *testing.T, input string) (*ir.ImportTableStmt, error) {
	t.Helper()
	stmt, err := parser.ParseDDL(input)
	if err != nil {
		return nil, err
	}
	out, err := LowerStatement(stmt, usersProvider())
	if err != nil {
		return nil, err
	}
	imp, ok := out.(*ir.ImportTableStmt)
	if !ok {
		t.Fatalf("lowered %T, want *ir.ImportTableStmt", out)
	}
	return imp, nil
}

func TestImportTableFromCSV(t *testing.T) {
	imp, err := lowerImport(t, `create table stations from_csv "stations.csv"`)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	if imp.Name != "stations" || imp.IfNotExists {
		t.Errorf("import = %+v, want name stations without if_not_exists", imp)
	}
	if !imp.Source.FromFile || imp.Source.Text != "stations.csv" {
		t.Errorf("source = %+v, want the file path stations.csv", imp.Source)
	}
	if imp.Source.NoHeader || imp.Source.Separator != ',' {
		t.Errorf("defaults = %+v, want header with ',' separator", imp.Source)
	}
}

func TestImportTableFromText(t *testing.T) {
	imp, err := lowerImport(t,
		`create table if not exists seed from_text format:csv "id,name\n1,a" sep:";" header:false`)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	if imp.Name != "seed" || !imp.IfNotExists {
		t.Errorf("import = %+v, want seed with if_not_exists", imp)
	}
	if imp.Source.FromFile || imp.Source.Text != "id,name\n1,a" {
		t.Errorf("source = %+v, want an inline document", imp.Source)
	}
	if imp.Source.Separator != ';' || !imp.Source.NoHeader {
		t.Errorf("options = %+v, want ';' separator without header", imp.Source)
	}
}

func TestImportTableErrors(t *testing.T) {
	for _, input := range []string{
		`create table t from_text "a,b"`,
		`create table t from_text format:json "[]"`,
		`create table t from_csv "p" format:csv`,
		`create table t from_csv 5`,
		`create table t from_csv "a" "b"`,
		`create table t from_csv "p" bogus:1`,
		`create table t from_csv "p" sep:";;"`,
	} {
		t.Run(input, func(t *testing.T) {
			if _, err := lowerImport(t, input); err == nil {
				t.Fatalf("expected error for %q", input)
			}
		})
	}
}

func TestFromTextCSV(t *testing.T) {
	p := resolvePipelineOnly(t, `from_text format:csv "id,name\n1,a\n2.5,b\n,c"`)
	if p.Relation == nil {
		t.Fatalf("from_text did not produce a relation: %#v", p)
	}
	if p.ReadsFile {
		t.Error("inline from_text must not be marked as reading a file")
	}
	if len(p.Columns) != 2 {
		t.Fatalf("columns = %#v, want 2", p.Columns)
	}
	// id mixes int and float, so it widens to float; name is text.
	if p.Columns[0].Name != "id" || p.Columns[0].Type != ir.TypeFloat {
		t.Errorf("column 0 = %#v, want id/float", p.Columns[0])
	}
	if p.Columns[1].Name != "name" || p.Columns[1].Type != ir.TypeText {
		t.Errorf("column 1 = %#v, want name/text", p.Columns[1])
	}
	if len(p.Relation.Rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(p.Relation.Rows))
	}
	// The empty id is NULL.
	if lit, ok := p.Relation.Rows[2][0].(*ir.Literal); !ok || lit.Value != nil {
		t.Errorf("row 2 id = %#v, want NULL", p.Relation.Rows[2][0])
	}
}

func TestFromTextCSVNoHeader(t *testing.T) {
	p := resolvePipelineOnly(t, `from_text format:csv "1,ada\n2,bob" header:false`)
	if len(p.Columns) != 2 || p.Columns[0].Name != "col_1" || p.Columns[1].Name != "col_2" {
		t.Fatalf("columns = %#v, want col_1/col_2", p.Columns)
	}
	if len(p.Relation.Rows) != 2 {
		t.Fatalf("rows = %d, want 2 (the first row is data)", len(p.Relation.Rows))
	}
	if p.Columns[0].Type != ir.TypeInt {
		t.Errorf("col_1 type = %s, want int", p.Columns[0].Type)
	}
}

func TestFromTextCSVSeparator(t *testing.T) {
	p := resolvePipelineOnly(t, `from_text format:csv "id;name\n1;a" sep:";"`)
	if len(p.Columns) != 2 || p.Columns[0].Name != "id" || p.Columns[1].Name != "name" {
		t.Fatalf("columns = %#v, want id/name", p.Columns)
	}
}

func TestFromTextErrors(t *testing.T) {
	for _, q := range []string{
		`from_text format:csv`,
		`from_text "a,b\n1,2"`,
		`from_text format:json "[1,2]"`,
		`from_text format:csv 5`,
		`from_text format:csv "a" "b"`,
		`from_text format:"csv" "a"`,
		`from_text format:csv bogus:1 "a"`,
		`from_text format:csv "a,b\n1" sep:";;"`,
	} {
		if err := resolveErr(t, q); err == nil {
			t.Errorf("resolve %q: expected an error", q)
		}
	}
}

func TestReadCSV(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stations.csv")
	if err := os.WriteFile(path, []byte("id,name\n1,ada\n2,bob\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	p := resolvePipelineOnly(t, `read_csv "`+path+`"`)
	if p.Relation == nil || !p.ReadsFile {
		t.Fatalf("read_csv did not produce a file-backed relation: %#v", p)
	}
	if len(p.Columns) != 2 || p.Columns[0].Name != "id" || p.Columns[0].Type != ir.TypeInt {
		t.Fatalf("columns = %#v, want id/int and name/text", p.Columns)
	}
	if len(p.Relation.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(p.Relation.Rows))
	}
}

func TestReadCSVMissingFile(t *testing.T) {
	err := resolveErr(t, `read_csv "`+filepath.Join(t.TempDir(), "nope.csv")+`"`)
	if !errors.Is(err, ErrExternalData) {
		t.Errorf("err = %v, want ErrExternalData", err)
	}
}

func TestReadJSONUnimplemented(t *testing.T) {
	if err := resolveErr(t, `read_json "data.json"`); !errors.Is(err, ErrUnimplemented) {
		t.Errorf("read_json err = %v, want ErrUnimplemented", err)
	}
}
