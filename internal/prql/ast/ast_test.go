package ast

import (
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql/token"
)

func TestASTCompositeExprNodes(t *testing.T) {
	pos := token.Pos{Offset: 3, Line: 1, Column: 4}
	lit := &LiteralExpr{Type: token.TokenNumber, Value: "1", Position: pos}

	fstr := &FStringExpr{Parts: []FStringPart{{Text: "a"}, {Expr: lit}}, Position: pos}
	fstr.exprNode()
	if fstr.Pos() != pos {
		t.Errorf("f-string pos mismatch: %v", fstr.Pos())
	}

	arr := &ArrayExpr{Items: []Expr{lit}, Position: pos}
	arr.exprNode()
	if arr.Pos() != pos {
		t.Errorf("array pos mismatch: %v", arr.Pos())
	}

	tup := &TupleExpr{Fields: []TupleField{{Name: "a", Value: lit}}, Position: pos}
	tup.exprNode()
	if tup.Pos() != pos {
		t.Errorf("tuple pos mismatch: %v", tup.Pos())
	}

	rng := &RangeExpr{Start: lit, End: lit, Position: pos}
	rng.exprNode()
	if rng.Pos() != pos {
		t.Errorf("range pos mismatch: %v", rng.Pos())
	}
}

func TestASTNodes(t *testing.T) {
	pos := token.Pos{Offset: 10, Line: 2, Column: 5}

	// Expressions
	ident := &IdentExpr{Name: "user", Position: pos}
	ident.exprNode()
	if ident.Pos() != pos {
		t.Errorf("ident pos mismatch: %v", ident.Pos())
	}

	lit := &LiteralExpr{Type: token.TokenString, Value: "active", Position: pos}
	lit.exprNode()
	if lit.Pos() != pos {
		t.Errorf("lit pos mismatch: %v", lit.Pos())
	}

	param := &ParamExpr{Index: 1, Position: pos}
	param.exprNode()
	if param.Pos() != pos {
		t.Errorf("param pos mismatch: %v", param.Pos())
	}

	unary := &UnaryExpr{Op: token.TokenNot, Expr: ident, Position: pos}
	unary.exprNode()
	if unary.Pos() != pos {
		t.Errorf("unary pos mismatch: %v", unary.Pos())
	}

	bin := &BinaryExpr{Left: ident, Op: token.TokenEq, Right: lit, Position: pos}
	bin.exprNode()
	if bin.Pos() != pos {
		t.Errorf("bin pos mismatch: %v", bin.Pos())
	}

	fa := &FieldAccessExpr{Parent: ident, Field: "city", Position: pos}
	fa.exprNode()
	if fa.Pos() != pos {
		t.Errorf("field access pos mismatch: %v", fa.Pos())
	}

	call := &CallExpr{Func: "count", Args: []CallArg{{Value: ident}}, Position: pos}
	call.exprNode()
	if call.Pos() != pos {
		t.Errorf("call pos mismatch: %v", call.Pos())
	}

	// Pipeline: a sequence of call expressions.
	fromCall := &CallExpr{Func: "from", Args: []CallArg{{Value: ident}}, Position: pos}
	pipe := &PipelineStmt{Calls: []Expr{fromCall, call}, Position: pos}
	pipe.statementNode()
	if pipe.Pos() != pos {
		t.Errorf("pipe pos mismatch: %v", pipe.Pos())
	}
	if !pipe.HasTransforms() {
		t.Error("HasTransforms: got false, want true")
	}

	// A dotted source name is preserved.
	dotted := &FieldAccessExpr{
		Parent:   &IdentExpr{Name: "db", Position: pos},
		Field:    "users",
		Position: pos,
	}
	if got := dotted.DottedName(); got != "db.users" {
		t.Errorf("DottedName: got %q, want %q", got, "db.users")
	}

	cEnum := &CreateEnumStmt{
		Name:     "UserRole",
		Members:  []EnumMember{{Name: "admin", Value: 0}},
		Position: pos,
	}
	cEnum.statementNode()
	if cEnum.Pos() != pos {
		t.Errorf("create enum pos mismatch: %v", cEnum.Pos())
	}

	cType := &CreateTypeStmt{Name: "Address", Type: &NamedType{Name: "string"}, Position: pos}
	cType.statementNode()
	if cType.Pos() != pos {
		t.Errorf("create type pos mismatch: %v", cType.Pos())
	}

	cTable := &CreateTableStmt{
		Name:     "users",
		Columns:  []ColumnDef{{Name: "id", Type: &NamedType{Name: "uuid"}}},
		Position: pos,
	}
	cTable.statementNode()
	if cTable.Pos() != pos {
		t.Errorf("create table pos mismatch: %v", cTable.Pos())
	}

	cIndex := &CreateIndexStmt{
		Name:     "idx_role",
		Table:    "users",
		Columns:  []string{"role"},
		Position: pos,
	}
	cIndex.statementNode()
	if cIndex.Pos() != pos {
		t.Errorf("create index pos mismatch: %v", cIndex.Pos())
	}

	dTable := &DropTableStmt{Name: "users", Position: pos}
	dTable.statementNode()
	if dTable.Pos() != pos {
		t.Errorf("drop table pos mismatch: %v", dTable.Pos())
	}

	dIndex := &DropIndexStmt{Name: "idx_role", Position: pos}
	dIndex.statementNode()
	if dIndex.Pos() != pos {
		t.Errorf("drop index pos mismatch: %v", dIndex.Pos())
	}

	dType := &DropTypeStmt{Name: "address", Position: pos}
	dType.statementNode()
	if dType.Pos() != pos {
		t.Errorf("drop type pos mismatch: %v", dType.Pos())
	}

	dEnum := &DropEnumStmt{Name: "userrole", Position: pos}
	dEnum.statementNode()
	if dEnum.Pos() != pos {
		t.Errorf("drop enum pos mismatch: %v", dEnum.Pos())
	}

	ins := &InsertStmt{
		Table:    "users",
		Rows:     []RowValue{{Fields: map[string]Expr{"id": lit}}},
		Position: pos,
	}
	ins.statementNode()
	if ins.Pos() != pos {
		t.Errorf("insert pos mismatch: %v", ins.Pos())
	}

	upd := &UpdateStmt{
		Source:      *pipe,
		Assignments: []Assignment{{Name: "active", Value: lit}},
		Position:    pos,
	}
	upd.statementNode()
	if upd.Pos() != pos {
		t.Errorf("update pos mismatch: %v", upd.Pos())
	}

	del := &DeleteStmt{Source: *pipe, Position: pos}
	del.statementNode()
	if del.Pos() != pos {
		t.Errorf("delete pos mismatch: %v", del.Pos())
	}

	chk := &CheckpointStmt{Position: pos}
	chk.statementNode()
	if chk.Pos() != pos {
		t.Errorf("checkpoint pos mismatch: %v", chk.Pos())
	}

	fl := &FlushStmt{Target: "indexes", Position: pos}
	fl.statementNode()
	if fl.Pos() != pos {
		t.Errorf("flush pos mismatch: %v", fl.Pos())
	}

	beg := &BeginStmt{Position: pos}
	beg.statementNode()
	if beg.Pos() != pos {
		t.Errorf("begin pos mismatch: %v", beg.Pos())
	}

	com := &CommitStmt{Position: pos}
	com.statementNode()
	if com.Pos() != pos {
		t.Errorf("commit pos mismatch: %v", com.Pos())
	}

	rb := &RollbackStmt{Position: pos}
	rb.statementNode()
	if rb.Pos() != pos {
		t.Errorf("rollback pos mismatch: %v", rb.Pos())
	}
}
