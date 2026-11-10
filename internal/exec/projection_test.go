package exec

import (
	"context"
	"errors"
	"io"
	"testing"
)

// TestScanProjection pins the projection analysis: the set of base-table
// columns a pipeline reads, or nil when the projection cannot be proven safe.
func TestScanProjection(t *testing.T) {
	cat := newMockCatalog(t)
	schema := cat.tables["users"].Schema()

	cases := []struct {
		name  string
		query string
		want  []bool // nil means "decode every column"
	}{
		{
			name:  "no transforms decodes every column",
			query: `from users`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "filter passes the full frame through",
			query: `from users | filter age > 18`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "select narrows to the referenced columns",
			query: `from users | select { name }`,
			want:  []bool{false, true, false, false, false},
		},
		{
			name:  "select then take keeps the selected columns",
			query: `from users | select { name, id } | take 2`,
			want:  []bool{true, true, false, false, false},
		},
		{
			name:  "aggregate count reads no columns",
			query: `from users | aggregate { n = count }`,
			want:  []bool{false, false, false, false, false},
		},
		{
			name:  "aggregate count_distinct reads its column",
			query: `from users | aggregate { n = count_distinct name }`,
			want:  []bool{false, true, false, false, false},
		},
		{
			name:  "group keys are read and survive",
			query: `from users | group {status} (aggregate { n = count })`,
			want:  []bool{false, false, false, true, false},
		},
		{
			name:  "grouped window keeps the frame and appends",
			query: `from users | group {status} (derive { r = row_number })`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "derive passes the frame through and reads its input",
			query: `from users | derive { older = age + 1 }`,
			want:  []bool{true, true, true, true, true},
		},
		{
			name:  "derive then select narrows",
			query: `from users | derive { older = age + 1 } | select { older }`,
			want:  []bool{false, false, true, false, false},
		},
		{
			name:  "join falls back to a full scan",
			query: `from users | join orders (id == orders.user_id) | select { name }`,
			want:  nil,
		},
		{
			name:  "relation literal has no scan",
			query: `from [{a = 1}] | select { a }`,
			want:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := mustResolve(t, tc.query, cat, nil)
			got := scanProjection(p, schema)
			if !equalBoolSlices(got, tc.want) {
				t.Errorf("scanProjection = %v, want %v", got, tc.want)
			}
		})
	}
}

func equalBoolSlices(a, b []bool) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestProjectionPreservesResults runs queries whose plans carry a projection and
// checks the results are exactly what a full scan would produce: a column the
// projection wrongly nil'd would surface as a wrong value.
func TestProjectionPreservesResults(t *testing.T) {
	cat := newMockCatalog(t)
	ctx := context.Background()

	cases := []struct {
		name  string
		query string
		want  [][]any
	}{
		{
			name:  "select one column",
			query: `from users | select { name } | sort { name }`,
			want:  [][]any{{"Alice"}, {"Bob"}, {"Charlie"}, {"Diana"}},
		},
		{
			name:  "filter then select",
			query: `from users | filter age > 18 | select { name } | sort { name }`,
			want:  [][]any{{"Alice"}, {"Charlie"}, {"Diana"}},
		},
		{
			name:  "select then take",
			query: `from users | select { id, name } | sort { id } | take 2`,
			want:  [][]any{{int64(1), "Alice"}, {int64(2), "Bob"}},
		},
		{
			name:  "count",
			query: `from users | aggregate { n = count }`,
			want:  [][]any{{int64(4)}},
		},
		{
			name:  "count_distinct",
			query: `from users | aggregate { n = count_distinct status }`,
			want:  [][]any{{int64(2)}},
		},
		{
			name:  "group count",
			query: `from users | group {status} (aggregate { n = count }) | sort { status }`,
			want:  [][]any{{"active", int64(3)}, {"inactive", int64(1)}},
		},
		{
			name:  "derive then select",
			query: `from users | derive { older = age + 1 } | select { older } | sort { older }`,
			want:  [][]any{{int64(18)}, {int64(26)}, {int64(31)}, {int64(41)}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := mustPlan(t, tc.query, cat, nil, nil)
			if err := plan.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer func() { _ = plan.Close() }()

			var got [][]any
			for {
				tup, err := plan.Next(ctx)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("Next: %v", err)
				}
				got = append(got, tup.Values)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("rows = %d, want %d: %v", len(got), len(tc.want), got)
			}
			for i := range got {
				if len(got[i]) != len(tc.want[i]) {
					t.Fatalf("row %d width = %d, want %d", i, len(got[i]), len(tc.want[i]))
				}
				for j := range got[i] {
					if got[i][j] != tc.want[i][j] {
						t.Errorf("row %d col %d = %v, want %v", i, j, got[i][j], tc.want[i][j])
					}
				}
			}
		})
	}
}
