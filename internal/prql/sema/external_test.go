package sema

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// lowerImport parses and lowers a `create table … from_csv/from_text` statement,
// returning the resolved ImportTableStmt (or the lowering error).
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
