package prql

import "testing"

// TestFacadeEntryPoints exercises each public entry point through the facade.
func TestFacadeEntryPoints(t *testing.T) {
	stmts, err := ParseStatements("begin\ncommit")
	if err != nil || len(stmts) != 2 {
		t.Fatalf("ParseStatements: got %d statements, err %v", len(stmts), err)
	}

	for _, s := range stmts {
		lowered, err := Lower(s, nil)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		if _, ok := lowered.(*AdminStmt); !ok {
			t.Errorf("Lower: got %T, want *AdminStmt", lowered)
		}
	}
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
