package stmt

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for staged DML execution:
//
// - The executor stages every mutation into the workspace and leaves the
//   committed tables untouched; the caller applies the workspace to
//   materialize the changes (the engine does this under the reader gate at
//   commit time).
// - A failed statement stages nothing: the workspace state before the
//   statement is the state after it, so discarding the workspace is the whole
//   rollback.

func TestDMLExecutor_StagesWithoutApplying(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seed  [][]any
		query string
	}{
		{"insert", nil, "insert t [ { id = 1 } ]"},
		{"update", [][]any{{int64(1)}}, "from t | filter id == 1 | update { id = 9 }"},
		{"delete", [][]any{{int64(1)}}, "from t | filter id == 1 | delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tableData := newSeededTable(
				t,
				[]string{"id"},
				[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
				tc.seed,
			)
			provider := &MockTableProvider{tables: map[string]*table.Table{"t": tableData}}
			dml, ws := stagedDML(provider)

			stmt := compileDML(t, provider, nil, tc.query)
			if _, err := dml.Execute(stmt); err != nil {
				t.Fatalf("Execute failed: %v", err)
			}

			// The committed table is untouched by staging.
			if got := tableData.RowCount(); got != len(tc.seed) {
				t.Fatalf("committed rows = %d after staging, want %d", got, len(tc.seed))
			}
			if ws.Empty() {
				t.Fatal("executor staged nothing")
			}

			// Applying materializes the change.
			if _, err := ws.Apply(); err != nil {
				t.Fatalf("apply: %v", err)
			}
			want := len(tc.seed)
			switch tc.name {
			case "insert":
				want++
			case "delete":
				want--
			}
			if got := tableData.RowCount(); got != want {
				t.Fatalf("committed rows = %d after apply, want %d", got, want)
			}
		})
	}
}

func TestDMLExecutor_FailedStatementStagesNothing(t *testing.T) {
	tableData := newSeededTable(
		t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
		[][]any{{int64(1)}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"t": tableData}}
	dml, ws := stagedDML(provider)

	// A statement whose row fails conversion rejects before staging anything:
	// a text literal into the int column.
	stmt := compileDML(t, provider, nil, `insert t [ { id = "oops" } ]`)
	if _, err := dml.Execute(stmt); err == nil {
		t.Fatal("expected the malformed statement to fail")
	}
	if !ws.Empty() {
		t.Fatal("failed statement left staged state behind")
	}
}
