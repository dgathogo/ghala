package parser

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"ghala.dev/internal/prql/ast"
)

// updateGolden rewrites the committed snapshots instead of comparing against
// them. Run `go test ./internal/prql/parser/ -run TestGoldenAST -update` after an
// intentional AST change, then review the diff.
var updateGolden = flag.Bool("update", false, "rewrite the golden AST snapshots")

// TestGoldenAST parses every input under testdata/golden and compares the
// resulting AST against its committed snapshot. The corpus covers the full
// grammar — pipelines, expressions, declarations, DDL, DML, and admin
// statements — not just the subset the engine executes, so a regression in any
// production of the grammar shows up as a snapshot diff.
func TestGoldenAST(t *testing.T) {
	inputs, err := filepath.Glob(filepath.Join("testdata", "golden", "*.prql"))
	if err != nil {
		t.Fatalf("glob golden inputs: %v", err)
	}
	if len(inputs) == 0 {
		t.Fatal("no golden inputs found under testdata/golden")
	}

	for _, input := range inputs {
		name := strings.TrimSuffix(filepath.Base(input), ".prql")
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(input)
			if err != nil {
				t.Fatalf("read %s: %v", input, err)
			}
			stmts, err := ParseStatements(string(src))
			if err != nil {
				t.Fatalf("parse %s: %v", input, err)
			}

			got := dumpStatements(stmts)
			golden := strings.TrimSuffix(input, ".prql") + ".golden"

			if *updateGolden {
				if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
					t.Fatalf("write %s: %v", golden, err)
				}
				return
			}

			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read %s (run with -update to create it): %v", golden, err)
			}
			if got != string(want) {
				t.Errorf(
					"AST snapshot mismatch for %s\n--- got ---\n%s\n--- want ---\n%s",
					name,
					got,
					want,
				)
			}
		})
	}
}

// dumpStatements renders statements as a deterministic, indented snapshot.
// Source positions are omitted: the snapshot captures structure, and positions
// are covered by the lexer and error tests.
func dumpStatements(stmts []ast.Statement) string {
	var b strings.Builder
	for i, s := range stmts {
		if i > 0 {
			b.WriteByte('\n')
		}
		dumpNode(&b, 0, s)
	}
	return b.String()
}

// dumpNode writes one node and its children. It is a type switch rather than a
// reflection walk so the snapshot format is explicit and stable, and the default
// branch makes an unhandled node visible as a diff.
func dumpNode(b *strings.Builder, depth int, node any) {
	pad := strings.Repeat("  ", depth)
	line := func(format string, args ...any) {
		b.WriteString(pad)
		fmt.Fprintf(b, format, args...)
		b.WriteByte('\n')
	}
	child := func(n any) { dumpNode(b, depth+1, n) }

	switch n := node.(type) {
	// Expressions.
	case *ast.IdentExpr:
		line("IdentExpr name=%s", n.Name)
	case *ast.LiteralExpr:
		line("LiteralExpr type=%s value=%q", n.Type, n.Value)
	case *ast.FStringExpr:
		line("FStringExpr")
		for _, p := range n.Parts {
			child(p)
		}
	case ast.FStringPart:
		if n.Expr == nil {
			line("Text %q", n.Text)
		} else {
			line("Interpolation")
			child(n.Expr)
		}
	case *ast.ArrayExpr:
		line("ArrayExpr")
		for _, it := range n.Items {
			child(it)
		}
	case *ast.TupleExpr:
		line("TupleExpr")
		for _, f := range n.Fields {
			child(f)
		}
	case ast.TupleField:
		if n.Name == "" {
			line("TupleField")
		} else {
			line("TupleField name=%s", n.Name)
		}
		child(n.Value)
	case *ast.RangeExpr:
		line("RangeExpr")
		if n.Start != nil {
			child(n.Start)
		}
		if n.End != nil {
			child(n.End)
		}
	case *ast.ParamExpr:
		line("ParamExpr name=%s index=%d", n.Name, n.Index)
	case *ast.UnaryExpr:
		line("UnaryExpr op=%s", n.Op)
		child(n.Expr)
	case *ast.BinaryExpr:
		line("BinaryExpr op=%s", n.Op)
		child(n.Left)
		child(n.Right)
	case *ast.FieldAccessExpr:
		line("FieldAccessExpr field=%s", n.Field)
		child(n.Parent)
	case *ast.CallExpr:
		line("CallExpr func=%s", n.Func)
		for _, a := range n.Args {
			child(a)
		}
	case ast.CallArg:
		switch {
		case n.Name != "":
			line("CallArg name=%s", n.Name)
		case n.Alias != "":
			line("CallArg alias=%s", n.Alias)
		default:
			line("CallArg")
		}
		child(n.Value)
	case *ast.CaseExpr:
		line("CaseExpr")
		for _, br := range n.Branches {
			child(br)
		}
	case ast.CaseBranch:
		line("CaseBranch")
		child(n.Condition)
		child(n.Value)
	case *ast.FuncExpr:
		line("FuncExpr")
		for _, p := range n.Params {
			child(p)
		}
		child(n.Body)
	case ast.FuncParam:
		line("FuncParam name=%s", n.Name)
		if n.Annotation != nil {
			child(n.Annotation)
		}
		if n.Default != nil {
			child(n.Default)
		}

	// Type expressions.
	case *ast.NamedType:
		line("NamedType name=%s", n.Name)
	case *ast.ArrayType:
		line("ArrayType")
		child(n.Elem)
	case *ast.TupleType:
		line("TupleType")
		for _, f := range n.Fields {
			child(f)
		}
	case ast.TypeField:
		if n.Name == "" {
			line("TypeField")
		} else {
			line("TypeField name=%s", n.Name)
		}
		child(n.Type)
	case *ast.FuncType:
		line("FuncType")
		child(n.Param)
		child(n.Ret)
	case *ast.TypeAnnotation:
		line("TypeAnnotation")
		child(n.Type)

	// Statements.
	case *ast.PipelineStmt:
		line("PipelineStmt")
		for _, c := range n.Calls {
			child(c)
		}
	case *ast.LetStmt:
		line("LetStmt name=%s", n.Name)
		if n.Annotation != nil {
			child(n.Annotation)
		}
		child(n.Value)
	case *ast.CreateTypeStmt:
		line("CreateTypeStmt name=%s", n.Name)
		child(n.Type)
	case *ast.CreateEnumStmt:
		line("CreateEnumStmt name=%s", n.Name)
		for _, m := range n.Members {
			child(m)
		}
	case *ast.CreateViewStmt:
		line("CreateViewStmt name=%s or_replace=%t if_not_exists=%t", n.Name, n.OrReplace, n.IfNotExists)
		child(n.Query)
	case ast.EnumMember:
		line("EnumMember name=%s value=%d", n.Name, n.Value)
	case *ast.CreateTableStmt:
		line("CreateTableStmt name=%s primary_key=%s if_not_exists=%t",
			n.Name, strings.Join(n.PrimaryKey, ","), n.IfNotExists)
		for _, c := range n.Columns {
			child(c)
		}
	case ast.ColumnDef:
		line("ColumnDef name=%s type=%s primary_key=%t not_null=%t unique=%t autoincrement=%t has_default=%t",
			n.Name, n.Type.String(), n.PrimaryKey, n.NotNull, n.Unique, n.AutoIncrement, n.Default != nil)
		if n.Default != nil {
			child(n.Default)
		}
		if n.References != nil {
			line("References table=%s column=%s on_delete=%s",
				n.References.Table, n.References.Column, n.References.OnDelete)
		}
	case *ast.ImportTableStmt:
		line("ImportTableStmt name=%s if_not_exists=%t", n.Name, n.IfNotExists)
		child(n.Source)
	case *ast.CreateIndexStmt:
		colNames := make([]string, 0, len(n.Keys))
		for _, k := range n.Keys {
			if k.Column != "" {
				colNames = append(colNames, k.Column)
			}
		}
		line("CreateIndexStmt name=%s table=%s unique=%t text=%t columns=%s if_not_exists=%t",
			n.Name, n.Table, n.Unique, n.Text, strings.Join(colNames, ","), n.IfNotExists)
		for _, k := range n.Keys {
			if k.Expr != nil {
				line("IndexKeyExpr text=%q", k.ExprText)
				child(k.Expr)
			}
		}
		if len(n.Include) > 0 {
			inc := make([]string, len(n.Include))
			for i, id := range n.Include {
				inc[i] = id.Name
			}
			line("Include columns=%s", strings.Join(inc, ","))
		}
		if n.Tokenizer != "" {
			line("Tokenizer value=%s", n.Tokenizer)
		}
	case *ast.DropTableStmt:
		line("DropTableStmt name=%s if_exists=%t", n.Name, n.IfExists)
	case *ast.DropViewStmt:
		line("DropViewStmt name=%s if_exists=%t", n.Name, n.IfExists)
	case *ast.DropIndexStmt:
		line("DropIndexStmt name=%s if_exists=%t", n.Name, n.IfExists)
	case *ast.DropTypeStmt:
		line("DropTypeStmt name=%s if_exists=%t", n.Name, n.IfExists)
	case *ast.DropEnumStmt:
		line("DropEnumStmt name=%s if_exists=%t", n.Name, n.IfExists)
	case *ast.InsertStmt:
		line("InsertStmt table=%s", n.Table)
		if n.Conflict != nil {
			target := ""
			if len(n.Conflict.Targets) > 0 {
				segs := make([]string, len(n.Conflict.Targets[0]))
				for i, id := range n.Conflict.Targets[0] {
					segs[i] = id.Name
				}
				target = strings.Join(segs, ".")
			}
			line("Conflict target=%s action=%s", target, n.Conflict.Action)
			for _, a := range n.Conflict.Assignments {
				child(a)
			}
			if n.Conflict.Filter != nil {
				line("ConflictFilter")
				child(n.Conflict.Filter)
			}
		}
		for _, r := range n.Rows {
			child(r)
		}
		if len(n.Returning) > 0 {
			line("Returning")
			for _, a := range n.Returning {
				child(a)
			}
		}
	case ast.RowValue:
		line("RowValue")
		fields := append([]ast.Assignment(nil), n.OrderedFields...)
		sort.Slice(fields, func(i, j int) bool {
			return fields[i].Name < fields[j].Name
		})
		for _, f := range fields {
			b.WriteString(pad)
			b.WriteString("  ")
			fmt.Fprintf(b, "Field name=%s\n", f.Name)
			dumpNode(b, depth+2, f.Value)
		}
	case *ast.UpdateStmt:
		line("UpdateStmt")
		child(&n.Source)
		for _, a := range n.Assignments {
			child(a)
		}
		if len(n.Returning) > 0 {
			line("Returning")
			for _, a := range n.Returning {
				child(a)
			}
		}
	case ast.Assignment:
		line("Assignment name=%s", n.Name)
		child(n.Value)
	case *ast.DeleteStmt:
		line("DeleteStmt")
		child(&n.Source)
		if len(n.Returning) > 0 {
			line("Returning")
			for _, a := range n.Returning {
				child(a)
			}
		}
	case *ast.CheckpointStmt:
		line("CheckpointStmt")
	case *ast.BackupStmt:
		line("BackupStmt path=%s", n.Path)
	case *ast.VacuumStmt:
		line("VacuumStmt")
	case *ast.BeginStmt:
		if n.ReadOnly {
			line("BeginStmt read_only=true")
		} else {
			line("BeginStmt")
		}
	case *ast.CommitStmt:
		line("CommitStmt")
	case *ast.RollbackStmt:
		if n.To != "" {
			line("RollbackStmt to=%s", n.To)
		} else {
			line("RollbackStmt")
		}
	case *ast.SavepointStmt:
		line("SavepointStmt name=%s", n.Name)
	case *ast.ReleaseStmt:
		line("ReleaseStmt name=%s", n.Name)

	default:
		line("UNHANDLED %T", node)
	}
}
