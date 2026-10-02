package sema

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
)

// ErrUnimplemented is returned for valid PRQL that ZenithDB cannot execute. The
// parser accepts the full grammar; sema is the backend gate that decides what
// the engine runs.
var ErrUnimplemented = errors.New("prql: not implemented")

// unimplemented wraps ErrUnimplemented with a description of what is not
// supported.
func unimplemented(what string) error {
	return fmt.Errorf("%w: %s", ErrUnimplemented, what)
}

// unknownFunc reports a name that is not a stdlib function.
func unknownFunc(name string) error {
	return fmt.Errorf("sema: unknown function %q", name)
}

// LowerStatement lowers a parsed statement into resolved IR. It is the backend
// gate: the switch below is the single source of truth for what the engine can
// execute, and every other statement is reported unimplemented.
func LowerStatement(stmt ast.Statement, provider SchemaProvider) (ir.Statement, error) {
	switch st := stmt.(type) {
	case *ast.PipelineStmt:
		p, err := Resolve(st, provider)
		if err != nil {
			return nil, err
		}
		return &ir.PipelineStmt{Pipeline: p}, nil

	case *ast.CreateTypeStmt:
		return lowerCreateType(st)
	case *ast.CreateEnumStmt:
		return lowerCreateEnum(st)
	case *ast.CreateTableStmt:
		return lowerCreateTable(st)
	case *ast.CreateIndexStmt:
		return lowerCreateIndex(st)

	case *ast.DropTableStmt:
		return &ir.DropStmt{Kind: "table", Name: st.Name}, nil
	case *ast.DropIndexStmt:
		return &ir.DropStmt{Kind: "index", Name: st.Name}, nil
	case *ast.DropTypeStmt:
		return &ir.DropStmt{Kind: "type", Name: st.Name}, nil
	case *ast.DropEnumStmt:
		return &ir.DropStmt{Kind: "enum", Name: st.Name}, nil

	case *ast.InsertStmt:
		return lowerInsert(st)
	case *ast.UpdateStmt:
		return lowerUpdate(st, provider)
	case *ast.DeleteStmt:
		return lowerDelete(st, provider)

	case *ast.CheckpointStmt:
		return &ir.AdminStmt{Kind: "checkpoint"}, nil
	case *ast.FlushStmt:
		return &ir.AdminStmt{Kind: "flush"}, nil
	case *ast.BeginStmt:
		return &ir.AdminStmt{Kind: "begin"}, nil
	case *ast.CommitStmt:
		return &ir.AdminStmt{Kind: "commit"}, nil
	case *ast.RollbackStmt:
		return &ir.AdminStmt{Kind: "rollback"}, nil

	default:
		return nil, unimplemented(describeStmt(stmt))
	}
}

// describeStmt names a statement node for an unimplemented error.
func describeStmt(stmt ast.Statement) string {
	switch stmt.(type) {
	case *ast.LetStmt:
		return "let declarations"
	case *ast.FuncStmt:
		return "func declarations"
	case *ast.ModuleStmt:
		return "module declarations"
	case *ast.ImportStmt:
		return "import declarations"
	case *ast.InternalStmt:
		return "internal declarations"
	case *ast.IntoExpr:
		return "into bindings"
	default:
		return fmt.Sprintf("statement %T", stmt)
	}
}

func lowerCreateType(st *ast.CreateTypeStmt) (ir.Statement, error) {
	return &ir.CreateTypeStmt{Name: st.Name, Fields: lowerTypeFields(st.Type)}, nil
}

// lowerTypeFields resolves the fields of a composite type body. A body that is
// not a tuple type has no fields.
func lowerTypeFields(typ ast.TypeExpr) []ir.TypeField {
	tup, ok := typ.(*ast.TupleType)
	if !ok {
		return nil
	}
	fields := make([]ir.TypeField, len(tup.Fields))
	for i, f := range tup.Fields {
		fields[i] = ir.TypeField{Name: f.Name, Type: resolveTypeName(f.Type)}
	}
	return fields
}

func lowerCreateEnum(st *ast.CreateEnumStmt) (ir.Statement, error) {
	members := make([]ir.EnumMember, len(st.Members))
	for i, m := range st.Members {
		members[i] = ir.EnumMember{Name: m.Name, Value: m.Value}
	}
	return &ir.CreateEnumStmt{Name: st.Name, Members: members}, nil
}

func lowerCreateTable(st *ast.CreateTableStmt) (ir.Statement, error) {
	cols := make([]ir.ColumnDef, len(st.Columns))
	for i, c := range st.Columns {
		cols[i] = ir.ColumnDef{
			Name:       c.Name,
			Type:       resolveTypeName(c.Type),
			PrimaryKey: c.PrimaryKey,
			NotNull:    c.NotNull,
			Unique:     c.Unique,
		}
	}
	return &ir.CreateTableStmt{Name: st.Name, Columns: cols}, nil
}

func lowerCreateIndex(st *ast.CreateIndexStmt) (ir.Statement, error) {
	return &ir.CreateIndexStmt{
		Name:    st.Name,
		Table:   st.Table,
		Columns: st.Columns,
		Unique:  st.Unique,
	}, nil
}

func lowerInsert(st *ast.InsertStmt) (ir.Statement, error) {
	rows := make([]map[string]ir.Expr, len(st.Rows))
	for i, row := range st.Rows {
		fields := make(map[string]ir.Expr, len(row.Fields))
		for name, e := range row.Fields {
			r, err := ResolveExpr(e, nil)
			if err != nil {
				return nil, err
			}
			fields[name] = r
		}
		rows[i] = fields
	}
	return &ir.InsertStmt{Table: st.Table, Rows: rows}, nil
}

func lowerUpdate(st *ast.UpdateStmt, provider SchemaProvider) (ir.Statement, error) {
	p, err := Resolve(&st.Source, provider)
	if err != nil {
		return nil, err
	}
	assigns := make([]ir.Assignment, len(st.Assignments))
	for i, a := range st.Assignments {
		v, err := ResolveExpr(a.Value, p.Columns)
		if err != nil {
			return nil, err
		}
		assigns[i] = ir.Assignment{Name: a.Name, Value: v}
	}
	return &ir.UpdateStmt{Pipeline: p, Assignments: assigns}, nil
}

func lowerDelete(st *ast.DeleteStmt, provider SchemaProvider) (ir.Statement, error) {
	p, err := Resolve(&st.Source, provider)
	if err != nil {
		return nil, err
	}
	return &ir.DeleteStmt{Pipeline: p}, nil
}

// resolveTypeName maps a type expression to the front-end type. The full type
// registry (including the ZenithDB extensions and declared types) is added with
// the type registry.
func resolveTypeName(typ ast.TypeExpr) ir.Type {
	named, ok := typ.(*ast.NamedType)
	if !ok {
		return ir.TypeUnknown
	}
	switch strings.ToLower(named.Name) {
	case "int":
		return ir.TypeInt
	case "float":
		return ir.TypeFloat
	case "bool":
		return ir.TypeBool
	case "text":
		return ir.TypeText
	case "date":
		return ir.TypeDate
	case "timestamp":
		return ir.TypeTimestamp
	default:
		return ir.TypeUnknown
	}
}
