package exec

import (
	"sync"
	"testing"

	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

func TestLazyRegexCacheNonRegexAndConcurrentRegex(t *testing.T) {
	// Non-regex expression must not initialize regexCache.entries.
	nonRegexExpr := &prql.Binary{
		Op:    token.TokenPlus,
		Left:  &prql.Literal{Type: prql.TypeInt, Value: int64(2)},
		Right: &prql.Literal{Type: prql.TypeInt, Value: int64(3)},
	}
	ev, err := NewExprEvaluator(nonRegexExpr, nil)
	if err != nil {
		t.Fatalf("NewExprEvaluator(nonRegex): %v", err)
	}
	if ev.rc.entries != nil {
		t.Fatalf("non-regex ExprEvaluator initialized regexCache map unexpectedly")
	}
	val, err := ev.EvalRow(nil)
	if err != nil || val.Int64() != 5 {
		t.Fatalf("EvalRow = (%v, %v), want 5", val, err)
	}
	if ev.rc.entries != nil {
		t.Fatalf("EvalRow of non-regex expression allocated regexCache map")
	}

	// Dynamic regex evaluator initializes rc lazily under lock and stays race-safe.
	dynRegexExpr := &prql.Binary{
		Op:    token.TokenRegex,
		Left:  &prql.ColumnRef{Index: 0},
		Right: &prql.Param{Index: 1},
	}
	dynEv, err := NewExprEvaluator(dynRegexExpr, []ColumnType{
		{Type: record.TypeText},
	})
	if err != nil {
		t.Fatalf("NewExprEvaluator(dynRegex): %v", err)
	}
	if dynEv.rc.entries != nil {
		t.Fatalf("dynamic regex ExprEvaluator should defer map allocation until first match")
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pat := "^ab[0-9]+$"
			if id%2 == 1 {
				pat = "^xy[a-z]+$"
			}
			for range 25 {
				out, err := dynEv.EvalRow(&EvalContext{
					Row:    SliceRowView{record.TextValue("ab123")},
					Params: Params{record.TextValue(pat)},
				})
				if err != nil {
					t.Errorf("concurrent EvalRow: %v", err)
					return
				}
				want := id%2 == 0
				if out.Bool() != want {
					t.Errorf("match = %v, want %v", out.Bool(), want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if len(dynEv.rc.entries) != 2 {
		t.Fatalf("cached regex count = %d, want 2", len(dynEv.rc.entries))
	}

	// EvalScalarWithContext with invalid UTF-8 / oversized pattern still rejects with nil rc.
	oversized := make([]byte, MaxRegexPatternBytes+1)
	for i := range oversized {
		oversized[i] = 'a'
	}
	badRegex := &prql.Binary{
		Op:    token.TokenRegex,
		Left:  &prql.Literal{Type: prql.TypeText, Value: "abc"},
		Right: &prql.Literal{Type: prql.TypeText, Value: string(oversized)},
	}
	if _, err := EvalScalarWithContext(badRegex, nil); err == nil {
		t.Fatalf("expected error for oversized regex pattern")
	}
	badUTF8 := &prql.Binary{
		Op:    token.TokenRegex,
		Left:  &prql.Literal{Type: prql.TypeText, Value: "abc"},
		Right: &prql.Literal{Type: prql.TypeText, Value: "\xff\xfe"},
	}
	if _, err := EvalScalarWithContext(badUTF8, nil); err == nil {
		t.Fatalf("expected error for invalid UTF-8 regex pattern")
	}
}
