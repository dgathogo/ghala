package prql

import (
	"strings"
	"testing"
)

func TestFacadeEntryPoints(t *testing.T) {
	stmts, err := ParseStatements("begin\ncommit")
	if err != nil || len(stmts) != 2 {
		t.Fatalf("ParseStatements: got %d statements, err %v", len(stmts), err)
	}

	if bg, ok := loweredBegin(t, stmts[0]); !ok || bg.ReadOnly {
		t.Errorf("Lower(begin): got %#v, want *BeginStmt{ReadOnly:false}", bg)
	}
	l1, err := Lower(stmts[1], nil)
	if err != nil {
		t.Fatalf("Lower(commit): %v", err)
	}
	if admin, ok := l1.(*AdminStmt); !ok || admin.Kind != "commit" {
		t.Errorf("Lower(commit): got %#v, want *AdminStmt{Kind:commit}", l1)
	}
}

func loweredBegin(t *testing.T, s ParsedStatement) (*BeginStmt, bool) {
	t.Helper()
	l, err := Lower(s, nil)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	b, ok := l.(*BeginStmt)
	return b, ok
}

// TestFacadeAliases confirms the re-exported type aliases resolve to the
// underlying IR types.
func TestFacadeAliases(t *testing.T) {
	e := Expr(&Literal{Value: 42, Type: TypeInt})
	if lit, ok := e.(*Literal); !ok || lit.Value != 42 {
		t.Errorf("Expr alias mismatch: %#v", e)
	}

	s := Statement(&AdminStmt{Kind: "checkpoint"})
	if admin, ok := s.(*AdminStmt); !ok || admin.Kind != "checkpoint" {
		t.Errorf("Statement alias mismatch: %#v", s)
	}

	tdef := ColumnDef{Name: "id", Type: TypeInt, PrimaryKey: true}
	if tdef.Name != "id" || !tdef.PrimaryKey {
		t.Errorf("unexpected ColumnDef: %#v", tdef)
	}
}

func TestRenameColumnInExpr(t *testing.T) {
	tests := []struct {
		name string
		text string
		old  string
		new  string
		want string
	}{
		{"simple", "age >= 0", "age", "years", "years >= 0"},
		{"repeated", "age >= 0 && age <= 150", "age", "years", "years >= 0 && years <= 150"},
		{"no match", "name != ''", "age", "years", "name != ''"},
		{"other column", "b > age", "age", "years", "b > years"},
		{"string literal untouched", "name == 'age'", "age", "years", "name == 'age'"},
		{"quoted identifier", "`age` >= 0", "age", "years", "years >= 0"},
		{"case-insensitive", "AGE >= 0", "age", "years", "years >= 0"},
		{"prefix not matched", "age_limit > 0", "age", "years", "age_limit > 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RenameColumnInExpr(tt.text, tt.old, tt.new)
			if err != nil {
				t.Fatalf("RenameColumnInExpr: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStatementScannerShrinksOversizedBuffer(t *testing.T) {
	bigPrefix := `insert t [ { b = x"` + strings.Repeat("aa", 32*1024) + `" } ]`
	smallTail := "\nbegin\ncommit\n"
	sc := NewStatementScanner(strings.NewReader(bigPrefix+smallTail), 128*1024)
	if !sc.Scan() {
		t.Fatalf("big scan err=%v", sc.Err())
	}
	if !sc.Scan() || sc.Text() != "begin" {
		t.Fatalf("tail scan 1 got %q, err=%v", sc.Text(), sc.Err())
	}
	if cap(sc.buf) > 32*1024 {
		t.Errorf("scanner retained oversized buffer cap %d after small statement", cap(sc.buf))
	}
}
