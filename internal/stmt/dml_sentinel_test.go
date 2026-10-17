package stmt

// Contract: DML targeting a column the table does not declare fails with the
// shared ErrColumnNotFound sentinel, so callers classify with errors.Is
// instead of matching message text. The update path is reachable through
// compiled statements (sema validates assignment values, not targets); the
// insert paths are defense in depth behind sema's insert validation and are
// driven here with hand-built IR.

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
)

func TestDML_UpdateUnknownColumnSentinel(t *testing.T) {
	prov := setupDMLCatalog(t)
	e := NewDMLExecutor(prov, nil, 1)

	s := compileDML(t, prov, nil, `from users | filter id == 1 | update { nope = 1 }`)
	if _, err := e.Execute(s); !errors.Is(err, exec.ErrColumnNotFound) {
		t.Fatalf("update unknown column = %v, want ErrColumnNotFound", err)
	}
}

func TestDML_InsertUnknownColumnSentinel(t *testing.T) {
	prov := setupDMLCatalog(t)
	e := NewDMLExecutor(prov, nil, 2)

	// Hand-built IR bypasses sema's insert validation, reaching the
	// executor's own column resolution.
	s := &prql.InsertStmt{
		Table:   "users",
		Columns: []string{"nope"},
		Rows:    [][]prql.Expr{{&prql.Literal{Value: int64(1), Type: prql.TypeInt}}},
	}
	if _, err := e.Execute(s); !errors.Is(err, exec.ErrColumnNotFound) {
		t.Fatalf("insert unknown column = %v, want ErrColumnNotFound", err)
	}
}
