package exec

import (
	"math"
	"testing"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// newTieProvider is a small table with duplicate scores for rank tests.
func newTieProvider(tb testing.TB) *MockTableProvider {
	tb.Helper()
	return &MockTableProvider{
		tables: map[string]*table.Table{
			"scores": newSeededTable(tb,
				[]string{"id", "score"},
				[]table.ColumnMeta{
					{Name: "id", TypeID: encoding.TypeInt},
					{Name: "score", TypeID: encoding.TypeInt},
				},
				[][]any{
					{int64(1), int64(10)},
					{int64(2), int64(20)},
					{int64(3), int64(20)},
					{int64(4), int64(30)},
				},
			),
		},
	}
}

// TestWindow_Partitioned confirms `group <keys> (derive …)` computes the window
// per partition while preserving input row order.
func TestWindow_Partitioned(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | sort { id } | group {status} (derive { avg_age = average age, rn = row_number })`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	// active = ids 1,3,4 (ages 30,25,40); inactive = id 2 (age 17).
	wantAvg := []float64{95.0 / 3.0, 17, 95.0 / 3.0, 95.0 / 3.0}
	wantRN := []int64{1, 1, 2, 3}
	for i, r := range rows {
		if got := r.Values[5].(float64); math.Abs(got-wantAvg[i]) > 1e-9 {
			t.Errorf("row %d avg = %v, want %v", i, got, wantAvg[i])
		}
		if r.Values[6] != wantRN[i] {
			t.Errorf("row %d rn = %v, want %d", i, r.Values[6], wantRN[i])
		}
	}
}

// TestWindow_PartitionedLagDoesNotCross confirms lag/lead are partition-local.
func TestWindow_PartitionedLagDoesNotCross(t *testing.T) {
	cat := newMockCatalog(t)
	plan := mustPlan(
		t,
		`from users | sort { id } | group {status} (derive { prev = lag age })`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	// id order: 1(active,30), 2(inactive,17), 3(active,25), 4(active,40).
	want := []any{nil, nil, int64(30), int64(25)}
	for i, r := range rows {
		if r.Values[5] != want[i] {
			t.Errorf("row %d lag = %v, want %v", i, r.Values[5], want[i])
		}
	}
}

// TestWindow_Rank confirms rank and rank_dense with ties.
func TestWindow_Rank(t *testing.T) {
	cat := newTieProvider(t)
	plan := mustPlan(
		t,
		`from scores | sort { score } | derive { r = rank, d = rank_dense }`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	// scores sorted: 10, 20, 20, 30.
	wantRank := []int64{1, 2, 2, 4}
	wantDense := []int64{1, 2, 2, 3}
	for i, r := range rows {
		if r.Values[2] != wantRank[i] {
			t.Errorf("row %d rank = %v, want %d", i, r.Values[2], wantRank[i])
		}
		if r.Values[3] != wantDense[i] {
			t.Errorf("row %d rank_dense = %v, want %d", i, r.Values[3], wantDense[i])
		}
	}
}

// TestWindow_RowsFrame confirms a `rows:` frame selects a sliding row window.
func TestWindow_RowsFrame(t *testing.T) {
	cat := newTieProvider(t)
	cases := []struct {
		name  string
		frame string
		want  []int64
	}{
		// scores in id order: 10, 20, 20, 30.
		{"preceding", "rows:-1..0", []int64{10, 30, 40, 50}},
		{"following", "rows:0..1", []int64{30, 40, 50, 30}},
		{"centered", "rows:-1..1", []int64{30, 50, 70, 50}},
		{"rolling", "rolling:2", []int64{10, 30, 40, 50}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := mustPlan(
				t,
				`from scores | sort { id } | window `+tc.frame+` (derive { s = sum score })`,
				cat, nil, nil,
			)
			rows := drainPlan(t, plan)
			if len(rows) != 4 {
				t.Fatalf("got %d rows, want 4", len(rows))
			}
			for i, r := range rows {
				if r.Values[2] != tc.want[i] {
					t.Errorf("row %d sum = %v, want %d", i, r.Values[2], tc.want[i])
				}
			}
		})
	}
}

// TestWindow_RangeFrame confirms a `range:` frame selects rows by order value.
func TestWindow_RangeFrame(t *testing.T) {
	cat := newTieProvider(t)
	cases := []struct {
		name  string
		frame string
		want  []int64
	}{
		// sorted scores: 10, 20, 20, 30.
		{"narrow", "range:-2..0", []int64{10, 40, 40, 30}},
		{"wide", "range:-10..0", []int64{10, 50, 50, 70}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := mustPlan(
				t,
				`from scores | sort { score } | window `+tc.frame+` (derive { s = sum score })`,
				cat, nil, nil,
			)
			rows := drainPlan(t, plan)
			if len(rows) != 4 {
				t.Fatalf("got %d rows, want 4", len(rows))
			}
			for i, r := range rows {
				if r.Values[2] != tc.want[i] {
					t.Errorf("row %d sum = %v, want %d", i, r.Values[2], tc.want[i])
				}
			}
		})
	}
}

// TestWindow_Expanding confirms `window expanding:true` produces a running
// aggregate.
func TestWindow_Expanding(t *testing.T) {
	cat := newTieProvider(t)
	plan := mustPlan(
		t,
		`from scores | sort { id } | window expanding:true (derive { running = sum score })`,
		cat, nil, nil,
	)
	rows := drainPlan(t, plan)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	// scores in id order: 10, 20, 20, 30.
	want := []int64{10, 30, 50, 80}
	for i, r := range rows {
		if r.Values[2] != want[i] {
			t.Errorf("row %d running = %v, want %d", i, r.Values[2], want[i])
		}
	}
}
