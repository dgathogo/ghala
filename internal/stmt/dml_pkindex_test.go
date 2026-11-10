package stmt

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// countingProvider serves tables through a view that counts the rows every
// Scan iterates, so a test can assert how much of the merged state a statement
// rescans.
type countingProvider struct {
	tables map[string]*table.Table
	rows   *int
}

func (p *countingProvider) GetTable(name string) (table.View, error) {
	tbl, ok := p.tables[name]
	if !ok {
		return nil, fmt.Errorf("table not found: %s", name)
	}
	return countingView{View: tbl, rows: p.rows}, nil
}

func (p *countingProvider) GetPhysical(name string) (*table.Table, error) {
	tbl, ok := p.tables[name]
	if !ok {
		return nil, fmt.Errorf("table not found: %s", name)
	}
	return tbl, nil
}

type countingView struct {
	table.View
	rows *int
}

func (c countingView) Scan() (table.RowIterator, error) {
	it, err := c.View.Scan()
	if err != nil {
		return nil, err
	}
	return countingIter{RowIterator: it, rows: c.rows}, nil
}

type countingIter struct {
	table.RowIterator
	rows *int
}

func (c countingIter) Next() (table.Row, error) {
	r, err := c.RowIterator.Next()
	if err == nil {
		*c.rows++
	}
	return r, err
}

// TestDMLInsert_UnstagedProviderPrimaryKeyChecks covers the fallback used when
// the view does not maintain its own primary-key index: the executor scans the
// view (single-row) or indexes it once (batch).
func TestDMLInsert_UnstagedProviderPrimaryKeyChecks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		query   string
		wantErr bool
	}{
		{"single row conflict", `insert t [ { id = 1, name = "dup" } ]`, true},
		{"single row free", `insert t [ { id = 2, name = "B" } ]`, false},
		{"batch conflict", `insert t [ { id = 2, name = "B" }, { id = 1, name = "A" } ]`, true},
		{"batch free", `insert t [ { id = 2, name = "B" }, { id = 3, name = "C" } ]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := primaryKeyTable(t, [][]any{{int64(1), "existing"}})
			dml := NewDMLExecutor(provider) // raw provider: no workspace overlay

			stmt := compileDML(t, provider, nil, tc.query)
			_, err := dml.Execute(stmt)
			if tc.wantErr && err == nil {
				t.Fatal("expected a primary-key conflict against the committed row")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// index across the statements of one transaction: a transaction of N insert
// statements must not rescan the accumulated staged rows, which would make it
// O(N²). The committed rows are indexed once; the staged rows are tracked
// incrementally.
func TestDMLInsert_ManyStatementsScanCommittedOnce(t *testing.T) {
	const committed = 100
	const statements = 200

	for _, batchSize := range []int{1, 10} {
		t.Run(fmt.Sprintf("batch=%d", batchSize), func(t *testing.T) {
			seed := make([][]any, committed)
			for i := range committed {
				seed[i] = []any{int64(i), "seed"}
			}
			tableData := newSeededTable(
				t,
				[]string{"id", "name"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
					{Name: "name", TypeID: encoding.TypeVarchar, IsNullable: true},
				},
				seed,
			)

			var rows int
			provider := &countingProvider{
				tables: map[string]*table.Table{"t": tableData},
				rows:   &rows,
			}
			dml, _ := stagedDML(provider)

			next := committed
			for range statements {
				var sb []byte
				sb = append(sb, "insert t ["...)
				for j := range batchSize {
					if j > 0 {
						sb = append(sb, ',')
					}
					sb = append(sb, fmt.Sprintf(`{ id = %d, name = "x" }`, next)...)
					next++
				}
				sb = append(sb, ']')
				stmt := compileDML(t, provider, nil, string(sb))
				if _, err := dml.Execute(stmt); err != nil {
					t.Fatalf("execute statement: %v", err)
				}
			}

			// Rescanning the merged view per statement would iterate
			// O(statements × (committed + statements)) rows.
			if rows > committed+statements*batchSize {
				t.Fatalf(
					"merged scan iterated %d rows over %d statements of %d rows with %d committed rows; want O(committed)",
					rows,
					statements,
					batchSize,
					committed,
				)
			}
		})
	}
}
