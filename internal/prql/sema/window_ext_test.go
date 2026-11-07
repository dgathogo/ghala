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

// TestLowerWindowExpanding confirms `window expanding:true` lowers to the
// `rows:..0` frame.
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
	if win.Frame == nil || win.Frame.Kind != ir.FrameRows ||
		win.Frame.Start != nil || win.Frame.End == nil || *win.Frame.End != 0 {
		t.Errorf("window.Frame = %+v, want rows:..0", win.Frame)
	}
}

// TestLowerWindowRowsFrame confirms `rows:` lowers to a row-offset frame.
func TestLowerWindowRowsFrame(t *testing.T) {
	out := lowerInEnv(t, NewEnv(), windowProvider(),
		`from users | window rows:-2..0 (derive { running = sum age })`)
	win := onlyWindow(t, out)
	if win.Frame == nil || win.Frame.Kind != ir.FrameRows {
		t.Fatalf("frame = %+v, want a rows frame", win.Frame)
	}
	if win.Frame.Start == nil || *win.Frame.Start != -2 || win.Frame.End == nil || *win.Frame.End != 0 {
		t.Errorf("frame bounds = %+v, want -2..0", win.Frame)
	}
}

// TestLowerWindowRolling confirms `rolling:n` lowers to rows:-(n-1)..0.
func TestLowerWindowRolling(t *testing.T) {
	out := lowerInEnv(t, NewEnv(), windowProvider(),
		`from users | window rolling:3 (derive { running = sum age })`)
	win := onlyWindow(t, out)
	if win.Frame == nil || win.Frame.Kind != ir.FrameRows {
		t.Fatalf("frame = %+v, want a rows frame", win.Frame)
	}
	if win.Frame.Start == nil || *win.Frame.Start != -2 || win.Frame.End == nil || *win.Frame.End != 0 {
		t.Errorf("frame bounds = %+v, want -2..0", win.Frame)
	}
}

// TestLowerWindowRangeFrame confirms `range:` lowers to a value-offset frame and
// requires exactly one preceding sort field.
func TestLowerWindowRangeFrame(t *testing.T) {
	out := lowerInEnv(t, NewEnv(), windowProvider(),
		`from users | sort { age } | window range:-2..0 (derive { running = sum age })`)
	trs := pipelineTransforms(t, out)
	var win *ir.Window
	for _, tr := range trs {
		if w, ok := tr.(*ir.Window); ok {
			win = w
		}
	}
	if win == nil {
		t.Fatal("no window transform")
	}
	if win.Frame == nil || win.Frame.Kind != ir.FrameRange {
		t.Fatalf("frame = %+v, want a range frame", win.Frame)
	}
	if win.Frame.Start == nil || *win.Frame.Start != -2 || win.Frame.End == nil || *win.Frame.End != 0 {
		t.Errorf("frame bounds = %+v, want -2..0", win.Frame)
	}
}

func TestLowerWindowRangeRequiresSort(t *testing.T) {
	stmt, err := parser.ParseStatement(
		`from users | window range:-2..0 (derive { running = sum age })`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, windowProvider()); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("err = %v, want ErrInvalidArgument", err)
	}
}

// TestLowerWindowUnknownFrame confirms an unknown frame is unimplemented.
func TestLowerWindowUnknownFrame(t *testing.T) {
	stmt, err := parser.ParseStatement(
		`from users | window foo:1 (derive { running = sum age })`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, windowProvider()); !errors.Is(err, ErrUnimplemented) {
		t.Errorf("err = %v, want ErrUnimplemented", err)
	}
}

// onlyWindow returns the single window transform in a lowered pipeline.
func onlyWindow(t *testing.T, out ir.Statement) *ir.Window {
	t.Helper()
	trs := pipelineTransforms(t, out)
	if len(trs) != 1 {
		t.Fatalf("transforms = %d, want 1", len(trs))
	}
	win, ok := trs[0].(*ir.Window)
	if !ok {
		t.Fatalf("transform = %T, want *ir.Window", trs[0])
	}
	return win
}
