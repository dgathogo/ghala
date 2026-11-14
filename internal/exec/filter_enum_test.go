package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Contract: filtered comparisons against enum columns accept declared labels.
// Rows store the member's declared 16-bit value, so a string literal in a
// predicate must be rewritten to an enum reference with that value at plan
// build time; comparing raw strings would silently match nothing. The rewrite
// is plan-local — the cached, shared IR pipeline is never mutated. An undeclared
// label is a plan-time error, not a silent no-match.

func TestFilter_EnumLabelComparison(t *testing.T) {
	cat := catalog.NewCatalog()
	et, err := cat.AddEnumType("tier", []string{"bronze", "silver", "gold"})
	if err != nil {
		t.Fatalf("AddEnumType: %v", err)
	}

	tbl := newSeededTable(
		t,
		[]string{"id", "level"},
		[]table.ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{
				Name:             "level",
				TypeID:           et.TypeID,
				EnumValues:       et.Values(),
				EnumMemberValues: []int16{3, -2, 300},
			},
		},
		[][]any{
			{int64(1), encoding.EnumValue{TypeID: et.TypeID, Value: -2}},
			{int64(2), encoding.EnumValue{TypeID: et.TypeID, Value: 300}},
		},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tbl}}

	for _, tc := range []struct {
		name    string
		q       string
		want    []int64
		wantErr bool
	}{
		{"label equality", `from users | filter level == "silver" | select { id }`, []int64{1}, false},
		{"other label", `from users | filter level == "gold" | select { id }`, []int64{2}, false},
		{"negation", `from users | filter level != "gold" | select { id }`, []int64{1}, false},
		{"value ordering", `from users | filter level > "bronze" | select { id }`, []int64{2}, false},
		{"undeclared label", `from users | filter level == "platinum" | select { id }`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := resolveAndBuild(tc.q, provider, cat, nil)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidEnumLabel) {
					t.Fatalf("build err = %v, want ErrInvalidEnumLabel", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if err := plan.Init(context.Background()); err != nil {
				t.Fatalf("init: %v", err)
			}
			var ids []int64
			for {
				tup, err := plan.Next(context.Background())
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("next: %v", err)
				}
				ids = append(ids, tup.Values[0].(int64))
			}
			_ = plan.Close()
			if len(ids) != len(tc.want) {
				t.Fatalf("ids = %v, want %v", ids, tc.want)
			}
			for i := range tc.want {
				if ids[i] != tc.want[i] {
					t.Fatalf("ids = %v, want %v", ids, tc.want)
				}
			}
		})
	}
}
