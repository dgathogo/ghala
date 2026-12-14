package syntax

import (
	"testing"

	"ghala.dev/internal/prql/token"
)

func TestV1ASTNodesAndReturnsRows(t *testing.T) {
	pos := token.Pos{Offset: 1, Line: 1, Column: 1}

	id := &IdentExpr{Name: "from", Quoted: true, Position: pos}
	if !id.Quoted {
		t.Error("IdentExpr.Quoted should be true")
	}

	fa := &FieldAccessExpr{Parent: id, Field: "col", Quoted: true, Position: pos}
	if !fa.Quoted {
		t.Error("FieldAccessExpr.Quoted should be true")
	}

	pipe := &PipelineStmt{Calls: []Expr{id}, Position: pos}
	if !pipe.ReturnsRows() {
		t.Error("PipelineStmt.ReturnsRows() = false, want true")
	}
	explainPipe := &PipelineStmt{Calls: []Expr{id}, Explain: true, Analyze: true, Position: pos}
	if !explainPipe.ReturnsRows() {
		t.Error("explain PipelineStmt.ReturnsRows() = false, want true")
	}

	insNoRet := &InsertStmt{Table: "t", Position: pos}
	if insNoRet.ReturnsRows() {
		t.Error("InsertStmt without returning should return false")
	}
	insRet := &InsertStmt{Table: "t", Returning: []Assignment{{Name: "id", Value: id}}, Position: pos}
	if !insRet.ReturnsRows() {
		t.Error("InsertStmt with returning should return true")
	}

	view := &CreateViewStmt{Name: "v", Query: pipe, OrReplace: true, Position: pos}
	view.statementNode()
	if view.ReturnsRows() {
		t.Error("CreateViewStmt.ReturnsRows() = true, want false")
	}

	dropView := &DropViewStmt{Name: "v", IfExists: true, Position: pos}
	dropView.statementNode()
	if dropView.ReturnsRows() {
		t.Error("DropViewStmt.ReturnsRows() = true, want false")
	}

	vac := &VacuumStmt{Position: pos}
	vac.statementNode()
	if vac.ReturnsRows() {
		t.Error("VacuumStmt.ReturnsRows() = true, want false")
	}

	rel := &ReleaseStmt{Name: "sp1", Position: pos}
	rel.statementNode()
	if rel.ReturnsRows() {
		t.Error("ReleaseStmt.ReturnsRows() = true, want false")
	}

	beg := &BeginStmt{ReadOnly: true, Position: pos}
	if beg.ReturnsRows() || !beg.ReadOnly {
		t.Errorf("BeginStmt unexpected state: %+v", beg)
	}
}
