package exec

import (
	"context"
	"testing"
)

// Contract tests for T3.3: the nested loop and the hash join write their
// matched-flag bookkeeping only when the side is actually preserved, so an inner
// join neither allocates nor writes the flags it never reads.

func TestNestedLoopJoin_BookkeepingOnlyWhenPreserved(t *testing.T) {
	users, orders := compositeJoinTables(t, false)
	on := fastPredicateCases()[0].on
	cases := []struct {
		side      string
		wantInner bool
	}{
		{"inner", false},
		{"left", false},
		{"right", true},
		{"full", true},
	}
	for _, tc := range cases {
		t.Run(tc.side, func(t *testing.T) {
			op := buildNestedLoop(t, users, orders, on, tc.side, true)
			ctx := context.Background()
			if err := op.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer func() { _ = op.Close() }()
			if got := op.matchedInner != nil; got != tc.wantInner {
				t.Errorf("matchedInner allocated = %v, want %v", got, tc.wantInner)
			}
		})
	}
}

func TestHashJoin_BookkeepingOnlyWhenPreserved(t *testing.T) {
	users, orders, on := hashJoinFixture(t)
	cases := []struct {
		side      string
		wantBuild bool
	}{
		{"inner", false},
		{"left", false},
		{"right", true},
		{"full", true},
	}
	for _, tc := range cases {
		t.Run(tc.side, func(t *testing.T) {
			op := hashJoinFrom(t,
				NewTableScanOperator("users", users),
				NewTableScanOperator("orders", orders),
				"orders", on, tc.side)
			if op.buildIsOuter {
				t.Fatalf("fixture should build the inner side")
			}
			ctx := context.Background()
			if err := op.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			defer func() { _ = op.Close() }()
			if got := op.matchedBuild != nil; got != tc.wantBuild {
				t.Errorf("matchedBuild allocated = %v, want %v", got, tc.wantBuild)
			}
		})
	}
}
