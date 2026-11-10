package stmt

import (
	"errors"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract tests for full-text index validation at the executor level:
//
// - A text index over one or more text columns is accepted and builds a trigram
//   entry per (column, trigram, row).
// - A non-text column, a unique text index, and an over-long column list are
//   rejected with exec.ErrInvalidOperation.

func newTextIndexTable(t *testing.T) (*catalog.Catalog, *table.Table, *MockTableProvider) {
	t.Helper()
	cat := catalog.NewCatalog()
	if _, err := cat.AddTable("docs", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: encoding.TypeInt, IsNullable: false},
		{Name: "title", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "body", TypeID: encoding.TypeVarchar, IsNullable: true},
		{Name: "n", TypeID: encoding.TypeInt, IsNullable: true},
	}); err != nil {
		t.Fatalf("AddTable failed: %v", err)
	}
	tableData := newSeededTable(t,
		[]string{"id", "title", "body", "n"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt},
			{Name: "title", TypeID: encoding.TypeVarchar},
			{Name: "body", TypeID: encoding.TypeVarchar},
			{Name: "n", TypeID: encoding.TypeInt},
		},
		[][]any{{int64(1), "jazz", "blues", int64(9)}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"docs": tableData}}
	return cat, tableData, provider
}

func TestDDLExecutor_CreateTextIndexMultiColumn(t *testing.T) {
	cat, tableData, provider := newTextIndexTable(t)
	ddl := NewDDLExecutor(cat, nil, nil, 1)
	ddl.Provider = provider

	if err := ddl.Execute(compileDDL(t, cat, `create text index idx_text on docs { title, body }`)); err != nil {
		t.Fatalf("create multi-column text index failed: %v", err)
	}
	tree := tableData.IndexTree("idx_text")
	if tree == nil {
		t.Fatal("text index tree not registered")
	}
	// title "jazz" -> 2 trigrams; body "blues" -> 3 trigrams; total 5.
	if got := tree.Count(); got != 5 {
		t.Fatalf("tree holds %d entries, want 5", got)
	}
}

func TestDDLExecutor_CreateTextIndexRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		stmt func(t *testing.T, cat *catalog.Catalog) prql.Statement
	}{
		{"non-text column", func(t *testing.T, cat *catalog.Catalog) prql.Statement {
			return compileDDL(t, cat, `create text index idx on docs { title, n }`)
		}},
		{"int column", func(t *testing.T, cat *catalog.Catalog) prql.Statement {
			return compileDDL(t, cat, `create text index idx on docs { n }`)
		}},
		{"unique", func(t *testing.T, cat *catalog.Catalog) prql.Statement {
			// The grammar has no `create unique text index`; construct the IR
			// directly to exercise the executor's defensive guard.
			return &prql.CreateIndexStmt{
				Name: "idx", Table: "docs", Columns: []string{"title"}, Text: true, Unique: true,
			}
		}},
		{"too many columns", func(t *testing.T, cat *catalog.Catalog) prql.Statement {
			return compileDDL(t, cat, `create text index idx on docs { `+strings.Repeat("title, ", 255)+`title }`)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cat, _, provider := newTextIndexTable(t)
			ddl := NewDDLExecutor(cat, nil, nil, 1)
			ddl.Provider = provider
			if err := ddl.Execute(tc.stmt(t, cat)); !errors.Is(err, exec.ErrInvalidOperation) {
				t.Fatalf("err = %v, want ErrInvalidOperation", err)
			}
		})
	}
}
