package sema

import (
	"errors"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
)

// windowProvider is a table with the columns the window tests reference.
func windowProvider() fakeProvider {
	return fakeProvider{
		"users": {
			{Name: "id", Type: ir.TypeInt},
			{Name: "age", Type: ir.TypeInt},
			{Name: "status", Type: ir.TypeText},
		},
	}
}

func pipelineTransforms(t *testing.T, out ir.Statement) []ir.Transform {
	t.Helper()
	ps, ok := out.(*ir.PipelineStmt)
	if !ok {
		t.Fatalf("statement = %T, want *ir.PipelineStmt", out)
	}
	return ps.Pipeline.Transforms
}

// TestLowerGroupWindow confirms `group <keys> (derive …)` lowers to a Group
// whose body is a Window.
func TestLowerGroupWindow(t *testing.T) {
	out := lowerInEnv(t, NewEnv(), windowProvider(),
		`from users | group {status} (derive { avg = average age })`)
	trs := pipelineTransforms(t, out)
	if len(trs) != 1 {
		t.Fatalf("transforms = %d, want 1", len(trs))
	}
	grp, ok := trs[0].(*ir.Group)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Group", trs[0])
	}
	if _, ok := grp.Body.(*ir.Window); !ok {
		t.Errorf("group body = %T, want *ir.Window", grp.Body)
	}
}

// TestLowerRankOrder confirms a preceding sort populates the window's Order.
func TestLowerRankOrder(t *testing.T) {
	out := lowerInEnv(t, NewEnv(), windowProvider(),
		`from users | sort { age } | derive { r = rank }`)
	trs := pipelineTransforms(t, out)
	if len(trs) != 2 {
		t.Fatalf("transforms = %d, want 2", len(trs))
	}
	win, ok := trs[1].(*ir.Window)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Window", trs[1])
	}
	if len(win.Order) != 1 {
		t.Errorf("window order = %d fields, want 1", len(win.Order))
	}
}

// TestLowerRankWithoutSort confirms rank without a preceding sort is rejected.
func TestLowerRankWithoutSort(t *testing.T) {
	stmt, err := parser.ParseStatement(`from users | derive { r = rank }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, windowProvider()); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("err = %v, want ErrInvalidArgument", err)
	}
}

// TestLowerWindowExpanding confirms `window expanding:true` sets Expanding.
func TestLowerWindowExpanding(t *testing.T) {
	out := lowerInEnv(t, NewEnv(), windowProvider(),
		`from users | window expanding:true (derive { running = sum age })`)
	trs := pipelineTransforms(t, out)
	if len(trs) != 1 {
		t.Fatalf("transforms = %d, want 1", len(trs))
	}
	win, ok := trs[0].(*ir.Window)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Window", trs[0])
	}
	if !win.Expanding {
		t.Errorf("window.Expanding = false, want true")
	}
}

// TestLowerWindowFrameGated confirms unsupported frames are unimplemented.
func TestLowerWindowFrameGated(t *testing.T) {
	stmt, err := parser.ParseStatement(
		`from users | window rows:1 (derive { running = sum age })`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, windowProvider()); !errors.Is(err, ErrUnimplemented) {
		t.Errorf("err = %v, want ErrUnimplemented", err)
	}
}
