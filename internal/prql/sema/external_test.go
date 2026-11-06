package sema

import (
	"errors"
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

func TestFromTextCSV(t *testing.T) {
	p := resolvePipelineOnly(t, `from_text format:csv "id,name\n1,a\n2.5,b\n,c"`)
	if p.Relation == nil {
		t.Fatalf("from_text did not produce a relation: %#v", p)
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

func TestFromTextJSON(t *testing.T) {
	p := resolvePipelineOnly(t,
		`from_text format:json "[{\"id\":1,\"name\":\"a\"},{\"id\":2,\"active\":true}]"`)
	if p.Relation == nil {
		t.Fatalf("from_text did not produce a relation")
	}
	// Columns appear in first-seen order across rows: id, name, active.
	want := []struct {
		name string
		typ  ir.Type
	}{
		{"id", ir.TypeInt},
		{"name", ir.TypeText},
		{"active", ir.TypeBool},
	}
	if len(p.Columns) != len(want) {
		t.Fatalf("columns = %#v, want %d", p.Columns, len(want))
	}
	for i, w := range want {
		if p.Columns[i].Name != w.name || p.Columns[i].Type != w.typ {
			t.Errorf("column %d = %#v, want %s/%s", i, p.Columns[i], w.name, w.typ)
		}
	}
}

func TestFromTextCSVTypes(t *testing.T) {
	p := resolvePipelineOnly(t, `from_text format:csv "ok,n,x\ntrue,1,\nfalse,2.5,"`)
	if p.Columns[0].Type != ir.TypeBool {
		t.Errorf("ok type = %s, want bool", p.Columns[0].Type)
	}
	if p.Columns[1].Type != ir.TypeFloat {
		t.Errorf("n type = %s, want float", p.Columns[1].Type)
	}
	// A column that is NULL in every row defaults to text.
	if p.Columns[2].Type != ir.TypeText {
		t.Errorf("x type = %s, want text", p.Columns[2].Type)
	}
}

func TestFromTextJSONWidening(t *testing.T) {
	p := resolvePipelineOnly(t,
		`from_text format:json "[{\"v\":1,\"f\":1.5},{\"v\":\"x\",\"f\":2}]"`)
	// v mixes int and string, so it widens to text; f mixes float and int, so
	// it widens to float.
	if p.Columns[0].Name != "v" || p.Columns[0].Type != ir.TypeText {
		t.Errorf("column 0 = %#v, want v/text", p.Columns[0])
	}
	if p.Columns[1].Name != "f" || p.Columns[1].Type != ir.TypeFloat {
		t.Errorf("column 1 = %#v, want f/float", p.Columns[1])
	}
}

func TestFromTextJSONNullOnlyColumn(t *testing.T) {
	p := resolvePipelineOnly(t, `from_text format:json "[{\"a\":null},{\"a\":null}]"`)
	if p.Columns[0].Type != ir.TypeText {
		t.Errorf("a type = %s, want text", p.Columns[0].Type)
	}
}

func TestFromTextErrors(t *testing.T) {
	for _, q := range []string{
		`from_text format:csv`,
		`from_text "a,b\n1,2"`,
		`from_text format:parquet "x"`,
		`from_text format:csv "a,b\n1"`,
		`from_text format:json "not json"`,
		`from_text format:json "[{\"a\":{\"b\":1}}]"`,
		`from_text format:csv 5`,
		`from_text format:csv "a" "b"`,
		`from_text format:"csv" "a"`,
		`from_text format:csv bogus:1 "a"`,
	} {
		stmt, err := parser.ParsePipeline(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		if _, err := Resolve(stmt, usersProvider()); err == nil {
			t.Errorf("resolve %q: expected an error", q)
		}
	}
}

func TestReadCSVUnimplemented(t *testing.T) {
	stmt, err := parser.ParsePipeline(`read_csv "data.csv"`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, usersProvider()); !errors.Is(err, ErrUnimplemented) {
		t.Errorf("read_csv err = %v, want ErrUnimplemented", err)
	}
}
