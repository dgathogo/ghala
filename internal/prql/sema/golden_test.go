package sema

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// updateGolden rewrites the committed snapshots instead of comparing against
// them. Run `go test ./internal/prql/sema/ -run TestGoldenIR -update` after an
// intentional lowering change, then review the diff.
var updateGolden = flag.Bool("update", false, "rewrite the golden IR snapshots")

// goldenProvider is the fixed schema the golden corpus resolves against. It is
// deliberately small but includes a composite column, so dotted access and field
// paths appear in the snapshots.
func goldenProvider() SchemaProvider {
	return fakeProvider{
		"users": {
			{Name: "id", Type: ir.TypeInt},
			{Name: "name", Type: ir.TypeText},
			{Name: "email", Type: ir.TypeText},
			{Name: "location", Type: ir.TypeComposite, Fields: []ir.Column{
				{Name: "city", Type: ir.TypeText, FieldID: 1},
				{Name: "zip", Type: ir.TypeInt, FieldID: 2},
			}},
		},
		"profiles": {
			{Name: "user_id", Type: ir.TypeInt},
			{Name: "bio", Type: ir.TypeText},
		},
	}
}

// TestGoldenIR lowers every input under testdata/golden and compares the
// resolved IR against its committed snapshot. The corpus covers the implemented
// subset — the pipelines, DDL, DML, and admin statements the engine executes —
// so a change to name resolution, typing, or lowering shows up as a diff.
func TestGoldenIR(t *testing.T) {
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
			stmts, err := syntax.ParseStatements(string(src))
			if err != nil {
				t.Fatalf("parse %s: %v", input, err)
			}
			// One environment across the script, so a `let` binding resolves in
			// the statements that follow it.
			env := NewEnv()
			lowered := make([]ir.Statement, len(stmts))
			for i, stmt := range stmts {
				out, err := LowerStatementEnv(stmt, goldenProvider(), env)
				if err != nil {
					t.Fatalf("lower %s: %v", input, err)
				}
				lowered[i] = out
			}

			got := dumpIR(lowered)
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
					"IR snapshot mismatch for %s\n--- got ---\n%s\n--- want ---\n%s",
					name,
					got,
					want,
				)
			}
		})
	}
}

// dumpIR renders resolved statements as a deterministic, indented snapshot.
// Source positions are omitted; the snapshot captures the resolved shape.
func dumpIR(stmts []ir.Statement) string {
	var b strings.Builder
	for i, s := range stmts {
		if i > 0 {
			b.WriteByte('\n')
		}
		dumpIRNode(&b, 0, s)
	}
	return b.String()
}

// dumpIRNode writes one resolved node and its children. It is a type switch
// rather than a reflection walk so the snapshot format is explicit and stable,
// and the default branch makes an unhandled node visible as a diff.
func dumpIRNode(b *strings.Builder, depth int, node any) {
	pad := strings.Repeat("  ", depth)
	line := func(format string, args ...any) {
		b.WriteString(pad)
		fmt.Fprintf(b, format, args...)
		b.WriteByte('\n')
	}
	child := func(n any) { dumpIRNode(b, depth+1, n) }

	switch n := node.(type) {
	// Statements.
	case *ir.PipelineStmt:
		line("PipelineStmt")
		child(n.Pipeline)
	case *ir.CreateTypeStmt:
		line("CreateTypeStmt name=%s", n.Name)
		for _, f := range n.Fields {
			child(f)
		}
	case ir.TypeField:
		line("TypeField name=%s type=%s type_name=%s", n.Name, n.Type, n.TypeName)
	case *ir.CreateEnumStmt:
		line("CreateEnumStmt name=%s", n.Name)
		for _, m := range n.Members {
			child(m)
		}
	case ir.EnumMember:
		line("EnumMember name=%s value=%d", n.Name, n.Value)
	case *ir.CreateTableStmt:
		line("CreateTableStmt name=%s if_not_exists=%t", n.Name, n.IfNotExists)
		for _, c := range n.Columns {
			child(c)
		}
	case ir.ColumnDef:
		line(
			"ColumnDef name=%s type=%s type_name=%s primary_key=%t not_null=%t unique=%t autoincrement=%t has_default=%t",
			n.Name,
			n.Type,
			n.TypeName,
			n.PrimaryKey,
			n.NotNull,
			n.Unique,
			n.AutoIncrement,
			n.Default != nil,
		)
		if n.Default != nil {
			child(n.Default)
		}
		if n.References != nil {
			line("References table=%s column=%s on_delete=%s",
				n.References.Table, n.References.Column, n.References.OnDelete)
		}
	case *ir.CreateIndexStmt:
		colNames := make([]string, 0, len(n.Keys))
		for _, k := range n.Keys {
			if k.Column != "" {
				colNames = append(colNames, k.Column)
			} else if len(k.Segments) > 0 {
				colNames = append(colNames, strings.Join(k.Segments, "."))
			}
		}
		line("CreateIndexStmt name=%s table=%s unique=%t columns=%s if_not_exists=%t",
			n.Name, n.Table, n.Unique, strings.Join(colNames, ","), n.IfNotExists)
	case *ir.DropStmt:
		line("DropStmt kind=%s name=%s", n.Kind, n.Name)
	case *ir.InsertStmt:
		line("InsertStmt table=%s columns=%s", n.Table, strings.Join(n.Columns, ","))
		for _, row := range n.Rows {
			b.WriteString(pad)
			b.WriteString("  Row\n")
			for j, e := range row {
				if e == nil {
					continue
				}
				b.WriteString(pad)
				b.WriteString("    ")
				fmt.Fprintf(b, "Field name=%s\n", n.Columns[j])
				dumpIRNode(b, depth+3, e)
			}
		}
	case *ir.UpdateStmt:
		line("UpdateStmt")
		child(n.Pipeline)
		for _, a := range n.Assignments {
			child(a)
		}
	case *ir.DeleteStmt:
		line("DeleteStmt")
		child(n.Pipeline)
	case *ir.AdminStmt:
		line("AdminStmt kind=%s", n.Kind)
	case *ir.BeginStmt:
		line("BeginStmt read_only=%t", n.ReadOnly)
	case *ir.VacuumStmt:
		line("VacuumStmt")
	case *ir.ReleaseStmt:
		line("ReleaseStmt name=%s", n.Name)
	case *ir.CreateViewStmt:
		line("CreateViewStmt name=%s or_replace=%t if_not_exists=%t", n.Name, n.OrReplace, n.IfNotExists)
		child(n.Pipeline)
	case *ir.DropViewStmt:
		line("DropViewStmt name=%s if_exists=%t", n.Name, n.IfExists)
	case *ir.LetStmt:
		line("LetStmt name=%s relation=%t", n.Name, n.Relation)

	// Pipeline structure.
	case *ir.Pipeline:
		line("Pipeline source=%q", n.Source)
		if n.Relation != nil {
			child(n.Relation)
		}
		if n.Subquery != nil {
			child(n.Subquery)
		}
		line("Columns")
		for _, c := range n.Columns {
			child(c)
		}
		line("Transforms")
		for _, tr := range n.Transforms {
			child(tr)
		}
	case *ir.Relation:
		line("Relation")
		for _, c := range n.Columns {
			child(c)
		}
		for _, row := range n.Rows {
			line("Row")
			for _, e := range row {
				child(e)
			}
		}
	case ir.Column:
		line("Column name=%s type=%s field_id=%d", n.Name, n.Type, n.FieldID)
		for _, f := range n.Fields {
			child(f)
		}

	// Transforms.
	case *ir.Filter:
		line("Filter")
		child(n.Predicate)
	case *ir.Select:
		line("Select")
		for i, f := range n.Fields {
			name := ""
			if i < len(n.Names) {
				name = n.Names[i]
			}
			line("Projection name=%s", name)
			child(f)
		}
	case *ir.Derive:
		line("Derive")
		for _, a := range n.Assignments {
			child(a)
		}
	case *ir.Window:
		line("Window")
		for _, a := range n.Assignments {
			child(a)
		}
	case ir.Assignment:
		line("Assignment name=%s", n.Name)
		child(n.Value)
	case *ir.Sort:
		line("Sort")
		for _, f := range n.Fields {
			child(f)
		}
	case ir.SortField:
		line("SortField desc=%t", n.Desc)
		child(n.Expr)
	case *ir.Take:
		line("Take")
		if n.Start != nil {
			line("Start")
			child(n.Start)
		}
		if n.End != nil {
			line("End")
			child(n.End)
		}
	case *ir.Join:
		line("Join table=%s alias=%s side=%s", n.Table, n.Alias, n.Side)
		child(n.On)
		for _, c := range n.Columns {
			child(c)
		}
	case *ir.SetOp:
		line("SetOp kind=%s by_name=%t", n.Kind, n.ByName)
		child(n.Relation)
	case *ir.SearchTransform:
		line("SearchTransform mode=%s score=%s index=%s", n.Mode, n.Score, n.Index)
		child(n.Query)

	// Expressions.
	case *ir.ColumnRef:
		line("ColumnRef index=%d name=%s type=%s path=%v", n.Index, n.Name, n.Type, n.Path)
	case *ir.Literal:
		line("Literal type=%s value=%s", n.Type, formatValue(n.Value))
	case *ir.BlobLit:
		line("BlobLit hex=%s", n.Hex)
	case *ir.Param:
		line("Param name=%s index=%d type=%s", n.Name, n.Index, n.Type)
	case *ir.Unary:
		line("Unary op=%s type=%s", n.Op, n.Type)
		child(n.Expr)
	case *ir.Binary:
		line("Binary op=%s type=%s", n.Op, n.Type)
		child(n.Left)
		child(n.Right)
	case *ir.IsNull:
		line("IsNull not=%t", n.Not)
		child(n.Expr)
	case *ir.Call:
		line("Call func=%s type=%s", n.Func, n.Type)
		for _, a := range n.Args {
			child(a)
		}
	case ir.CallArg:
		if n.Name == "" {
			line("CallArg")
		} else {
			line("CallArg name=%s", n.Name)
		}
		child(n.Value)
	case *ir.FString:
		line("FString type=%s", n.Type)
		for _, p := range n.Parts {
			child(p)
		}
	case ir.FStringPart:
		if p := n.Expr; p == nil {
			line("Text %q", n.Text)
		} else {
			line("Interpolation")
			child(p)
		}
	case *ir.Array:
		line("Array type=%s", n.Type)
		for _, it := range n.Items {
			child(it)
		}
	case *ir.Tuple:
		line("Tuple type=%s", n.Type)
		for _, f := range n.Fields {
			child(f)
		}
	case ir.TupleField:
		line("TupleField name=%s", n.Name)
		child(n.Value)
	case *ir.Range:
		line("Range type=%s", n.Type)
		if n.Start != nil {
			child(n.Start)
		}
		if n.End != nil {
			child(n.End)
		}
	case *ir.RowRef:
		line("RowRef which=%s offset=%d names=%v type=%s", n.Which, n.Offset, n.Names, n.Type)
	case *ir.EnumRef:
		line("EnumRef enum_id=%d member=%s index=%d type=%s", n.EnumID, n.Member, n.Index, n.Type)
	case *ir.Case:
		line("Case type=%s", n.Type)
		for _, b := range n.Branches {
			line("CaseBranch")
			child(b.Condition)
			child(b.Value)
		}

	default:
		line("UNHANDLED %T", node)
	}
}

// formatValue renders a resolved literal value deterministically.
func formatValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(x)
	default:
		return fmt.Sprintf("%v", x)
	}
}
