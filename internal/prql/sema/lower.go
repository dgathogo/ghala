package sema

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/ir"
)

// unimplemented wraps ErrUnimplemented with a description of what is not
// supported.
func unimplemented(what string) error {
	return fmt.Errorf("%w: %s", ErrUnimplemented, what)
}

// unknownFunc reports a name that is not a stdlib function.
func unknownFunc(name string) error {
	return fmt.Errorf("%w: %q", ErrUnknownFunction, name)
}

// LowerStatement lowers a parsed statement into resolved IR against a fresh
// compilation environment. It is the backend gate: the switch below is the
// single source of truth for what the engine can execute, and every other
// statement is reported unimplemented.
func LowerStatement(stmt ast.Statement, provider SchemaProvider) (ir.Statement, error) {
	return LowerStatementEnv(stmt, provider, NewEnv())
}

// LowerStatementEnv lowers a parsed statement against env, so `let` bindings
// declared by earlier statements resolve. A nil env behaves as an empty one.
func LowerStatementEnv(
	stmt ast.Statement,
	provider SchemaProvider,
	env *Env,
) (ir.Statement, error) {
	if env == nil {
		env = NewEnv()
	}
	switch st := stmt.(type) {
	case *ast.PipelineStmt:
		p, err := resolvePipeline(st, provider, env)
		if err != nil {
			return nil, err
		}
		return &ir.PipelineStmt{Pipeline: p}, nil

	case *ast.LetStmt:
		return lowerLet(st, provider, env)

	case *ast.CreateTypeStmt:
		return lowerCreateType(st)
	case *ast.CreateEnumStmt:
		return lowerCreateEnum(st)
	case *ast.CreateTableStmt:
		return lowerCreateTable(st)
	case *ast.ImportTableStmt:
		return lowerImportTable(st)
	case *ast.CreateIndexStmt:
		return lowerCreateIndex(st)
	case *ast.CreateViewStmt:
		return nil, unimplemented("views")
	case *ast.AlterTableStmt:
		return lowerAlterTable(st)

	case *ast.DropTableStmt:
		if st.IfExists {
			return nil, unimplemented("drop if exists")
		}
		return &ir.DropStmt{Kind: "table", Name: st.Name}, nil
	case *ast.DropViewStmt:
		return nil, unimplemented("views")
	case *ast.DropIndexStmt:
		if st.IfExists {
			return nil, unimplemented("drop if exists")
		}
		return &ir.DropStmt{Kind: "index", Name: st.Name}, nil
	case *ast.DropTypeStmt:
		if st.IfExists {
			return nil, unimplemented("drop if exists")
		}
		return &ir.DropStmt{Kind: "type", Name: st.Name}, nil
	case *ast.DropEnumStmt:
		if st.IfExists {
			return nil, unimplemented("drop if exists")
		}
		return &ir.DropStmt{Kind: "enum", Name: st.Name}, nil

	case *ast.InsertStmt:
		return lowerInsert(st, provider, env)
	case *ast.UpdateStmt:
		return lowerUpdate(st, provider, env)
	case *ast.DeleteStmt:
		return lowerDelete(st, provider, env)

	case *ast.CheckpointStmt:
		return &ir.AdminStmt{Kind: "checkpoint"}, nil
	case *ast.BackupStmt:
		return &ir.AdminStmt{Kind: "backup", Name: st.Path, ParamIndex: st.ParamIndex}, nil
	case *ast.VacuumStmt:
		return nil, unimplemented("vacuum")
	case *ast.BeginStmt:
		if st.ReadOnly {
			return nil, unimplemented("read-only transactions")
		}
		return &ir.AdminStmt{Kind: "begin"}, nil
	case *ast.CommitStmt:
		return &ir.AdminStmt{Kind: "commit"}, nil
	case *ast.RollbackStmt:
		if st.To != "" {
			return &ir.AdminStmt{Kind: "rollback_to", Name: st.To}, nil
		}
		return &ir.AdminStmt{Kind: "rollback"}, nil
	case *ast.SavepointStmt:
		return &ir.AdminStmt{Kind: "savepoint", Name: st.Name}, nil
	case *ast.ReleaseStmt:
		return nil, unimplemented("release savepoint")

	default:
		return nil, unimplemented(describeStmt(stmt))
	}
}

// describeStmt names a statement node for an unimplemented error.
func describeStmt(stmt ast.Statement) string {
	switch stmt.(type) {
	case *ast.FuncStmt:
		return "func declarations"
	default:
		return fmt.Sprintf("statement %T", stmt)
	}
}

// lowerLet lowers a `let` binding into the compilation environment and returns a
// marker statement. The value is either a relation — a `from` pipeline or a
// relation literal — or a scalar expression resolved against an empty column set
// (so it may reference earlier bindings, parameters, and enum members, but not
// pipeline columns).
func lowerLet(st *ast.LetStmt, provider SchemaProvider, env *Env) (ir.Statement, error) {
	if fn, ok := st.Value.(*ast.FuncExpr); ok {
		return lowerFuncLet(st.Name, fn, env)
	}

	p, ok, err := relationValue(st.Value, provider, env)
	if err != nil {
		return nil, err
	}
	if ok {
		env.bindRelation(st.Name, p)
		return &ir.LetStmt{Name: st.Name, Relation: true}, nil
	}

	scalarScope := &scope{provider: provider, env: env}
	v, err := scalarScope.resolveExpr(st.Value)
	if err != nil {
		return nil, err
	}
	env.bindScalar(st.Name, v)
	return &ir.LetStmt{Name: st.Name}, nil
}

// lowerFuncLet binds a user-defined function. The body is stored unresolved so
// its free identifiers resolve against the caller's scope at each call site.
// The first slice supports positional parameters only: defaults, named
// arguments, and recursion are rejected.
func lowerFuncLet(name string, fn *ast.FuncExpr, env *Env) (ir.Statement, error) {
	if _, ok := lookupFunc(name); ok {
		return nil, fmt.Errorf(
			"%w: function %q shadows a standard library function",
			ErrInvalidArgument, name,
		)
	}
	params := make([]string, len(fn.Params))
	seen := make(map[string]struct{}, len(fn.Params))
	for i, p := range fn.Params {
		if p.Default != nil {
			return nil, unimplemented("function parameter defaults")
		}
		if _, dup := seen[p.Name]; dup {
			return nil, fmt.Errorf(
				"%w: duplicate parameter %q in function %q",
				ErrInvalidArgument, p.Name, name,
			)
		}
		seen[p.Name] = struct{}{}
		params[i] = p.Name
	}
	env.bindFunc(name, &userFunc{params: params, body: fn.Body})
	return &ir.LetStmt{Name: name, Func: true}, nil
}

// relationValue reports whether a `let` value is a relation, returning its
// resolved pipeline. A value is a relation when it is a `from`-rooted pipeline
// or a relation literal (an array of tuples, not an array of scalars).
func relationValue(e ast.Expr, provider SchemaProvider, env *Env) (*ir.Pipeline, bool, error) {
	switch v := e.(type) {
	case *ast.ArrayExpr:
		if len(v.Items) == 0 {
			return nil, false, nil
		}
		if _, isTuple := v.Items[0].(*ast.TupleExpr); !isTuple {
			return nil, false, nil
		}
		rel, err := resolveRelation(v.Items, env)
		if err != nil {
			return nil, false, err
		}
		return &ir.Pipeline{Relation: rel, Columns: rel.Columns}, true, nil

	case *ast.CallExpr:
		// flattenPipelineExpr succeeds only for a `from`-rooted transform chain;
		// any other call shape is a scalar expression, not a relation.
		calls, err := flattenPipelineExpr(v)
		if err == nil && len(calls) > 0 {
			if head, ok := calls[0].(*ast.CallExpr); ok && isFromCall(head) {
				p, err := resolvePipelineCalls(calls, provider, env)
				if err != nil {
					return nil, false, err
				}
				return p, true, nil
			}
		}
		return nil, false, nil

	default:
		return nil, false, nil
	}
}

func lowerCreateType(st *ast.CreateTypeStmt) (ir.Statement, error) {
	fields, err := lowerTypeFields(st.Type)
	if err != nil {
		return nil, err
	}
	return &ir.CreateTypeStmt{Name: st.Name, Fields: fields}, nil
}

// lowerTypeFields resolves the fields of a composite type body. A body that is
// not a tuple type has no fields. Each field's type is gated: arrays, tuples,
// and function types are not column types.
func lowerTypeFields(typ ast.TypeExpr) ([]ir.TypeField, error) {
	tup, ok := typ.(*ast.TupleType)
	if !ok {
		return nil, nil
	}
	fields := make([]ir.TypeField, len(tup.Fields))
	for i, f := range tup.Fields {
		t, typeName, err := columnTypeName(f.Name, f.Type)
		if err != nil {
			return nil, err
		}
		fields[i] = ir.TypeField{
			Name:     f.Name,
			Type:     t,
			TypeName: typeName,
		}
	}
	return fields, nil
}

// columnTypeName resolves a column or composite-field type expression. Array,
// tuple, and function types are rejected with ErrUnsupportedColumnType and a
// message naming the supported alternative; a named type resolves through the
// registry (declared user types cross as TypeUnknown + name for the backend
// to resolve by identity).
func columnTypeName(column string, typ ast.TypeExpr) (ir.Type, string, error) {
	switch typ.(type) {
	case *ast.ArrayType:
		return ir.TypeUnknown, "", fmt.Errorf(
			"%w: column %q is an array; arrays are not supported as column types, use a json column",
			ErrUnsupportedColumnType,
			column,
		)
	case *ast.TupleType:
		return ir.TypeUnknown, "", fmt.Errorf(
			"%w: column %q is a tuple; declare a composite type with `create type` and use it by name",
			ErrUnsupportedColumnType,
			column,
		)
	case *ast.FuncType:
		return ir.TypeUnknown, "", fmt.Errorf(
			"%w: column %q is a function type; functions are not column types",
			ErrUnsupportedColumnType,
			column,
		)
	default:
		return resolveTypeName(typ), typeNameOf(typ), nil
	}
}

// maxEnumMembers is the hard bound on enum size. Enum values are stored as
// 16-bit indices, so a declaration cannot exceed the addressable range.
const maxEnumMembers = 1000

func lowerCreateEnum(st *ast.CreateEnumStmt) (ir.Statement, error) {
	if len(st.Members) > maxEnumMembers {
		return nil, fmt.Errorf(
			"%w: %d members, maximum is %d",
			ErrEnumMemberLimit,
			len(st.Members),
			maxEnumMembers,
		)
	}
	members := make([]ir.EnumMember, len(st.Members))
	for i, m := range st.Members {
		if m.Value < math.MinInt16 || m.Value > math.MaxInt16 {
			return nil, fmt.Errorf(
				"%w: member %q has value %d",
				ErrEnumValueOutOfRange,
				m.Name,
				m.Value,
			)
		}
		members[i] = ir.EnumMember{Name: m.Name, Value: m.Value}
	}
	return &ir.CreateEnumStmt{Name: st.Name, Members: members}, nil
}

// lowerColumnDef resolves one column definition: its type, default expression,
// and foreign key. A default is a constant expression, resolved against no
// columns so a column reference is rejected.
func lowerColumnDef(c ast.ColumnDef) (ir.ColumnDef, ir.Type, error) {
	typ, typeName, err := columnTypeName(c.Name, c.Type)
	if err != nil {
		return ir.ColumnDef{}, ir.TypeUnknown, err
	}
	var def ir.Expr
	if c.Default != nil {
		def, err = ResolveExpr(c.Default, nil)
		if err != nil {
			return ir.ColumnDef{}, ir.TypeUnknown, err
		}
	}
	var ref *ir.ForeignKey
	if c.References != nil {
		ref = &ir.ForeignKey{
			Table:    c.References.Table,
			Column:   c.References.Column,
			OnDelete: c.References.OnDelete,
		}
	}
	return ir.ColumnDef{
		Name:          c.Name,
		Type:          typ,
		TypeName:      typeName,
		PrimaryKey:    c.PrimaryKey,
		NotNull:       c.NotNull,
		Unique:        c.Unique,
		AutoIncrement: c.AutoIncrement,
		Default:       def,
		References:    ref,
		CheckText:     c.CheckText,
	}, typ, nil
}

func lowerAlterTable(st *ast.AlterTableStmt) (ir.Statement, error) {
	if st.Rename != nil {
		return &ir.AlterTableStmt{
			Table:  st.Table,
			Rename: &ir.RenameAction{Column: st.Rename.Column, To: st.Rename.To},
		}, nil
	}
	if st.Drop != "" {
		return &ir.AlterTableStmt{Table: st.Table, Drop: st.Drop}, nil
	}
	if st.Add == nil {
		return nil, fmt.Errorf("%w: alter table requires an action", ErrInvalidArgument)
	}
	col, _, err := lowerColumnDef(*st.Add)
	if err != nil {
		return nil, err
	}
	return &ir.AlterTableStmt{Table: st.Table, Add: &col}, nil
}

func lowerCreateTable(st *ast.CreateTableStmt) (ir.Statement, error) {
	cols := make([]ir.ColumnDef, len(st.Columns))
	types := make([]ir.Type, len(st.Columns))
	byName := make(map[string]int, len(st.Columns))
	for i, c := range st.Columns {
		col, typ, err := lowerColumnDef(c)
		if err != nil {
			return nil, err
		}
		cols[i] = col
		types[i] = typ
		byName[strings.ToLower(c.Name)] = i
	}

	// Fold a table-level `primary key { … }` into the named columns; the
	// executor and catalog see only per-column primary-key flags.
	for _, name := range st.PrimaryKey {
		idx, ok := byName[strings.ToLower(name)]
		if !ok {
			return nil, fmt.Errorf(
				"%w: primary key column %q not found in table %q",
				ErrColumnNotFound,
				name,
				st.Name,
			)
		}
		if cols[idx].PrimaryKey {
			return nil, fmt.Errorf(
				"%w: column %q is both a column and table primary key",
				ErrInvalidArgument,
				name,
			)
		}
		cols[idx].PrimaryKey = true
	}

	for i := range cols {
		if !cols[i].AutoIncrement {
			continue
		}
		if !cols[i].PrimaryKey {
			return nil, fmt.Errorf(
				"%w: autoincrement column %q must be a primary key",
				ErrInvalidArgument,
				cols[i].Name,
			)
		}
		if types[i] != ir.TypeInt {
			return nil, fmt.Errorf(
				"%w: autoincrement column %q must be an int",
				ErrInvalidArgument,
				cols[i].Name,
			)
		}
	}

	// Resolve every CHECK predicate against the table's columns so a bad
	// predicate fails at DDL time, not on the first write. The predicate must
	// be boolean (an unknown type is permissive).
	checkCols := make([]ir.Column, len(cols))
	for i := range cols {
		checkCols[i] = ir.Column{Name: cols[i].Name, Type: types[i]}
	}
	for i := range cols {
		if st.Columns[i].Check == nil {
			continue
		}
		resolved, err := ResolveExpr(st.Columns[i].Check, checkCols)
		if err != nil {
			return nil, fmt.Errorf(
				"%w: check constraint on column %q: %w",
				ErrInvalidArgument, cols[i].Name, err,
			)
		}
		if t := exprType(resolved); t != ir.TypeBool && t != ir.TypeUnknown && t != ir.TypeNull {
			return nil, fmt.Errorf(
				"%w: check constraint on column %q must be boolean, got %s",
				ErrInvalidArgument, cols[i].Name, t,
			)
		}
	}

	return &ir.CreateTableStmt{
		Name:        st.Name,
		Columns:     cols,
		IfNotExists: st.IfNotExists,
	}, nil
}

func lowerCreateIndex(st *ast.CreateIndexStmt) (ir.Statement, error) {
	if st.Name == "" || len(st.Include) > 0 || st.Tokenizer != "" {
		return nil, unimplemented("extended v1.0 index options")
	}
	for _, k := range st.Keys {
		if k.Expr != nil {
			return nil, unimplemented("expression index keys")
		}
	}
	return &ir.CreateIndexStmt{
		Name:        st.Name,
		Table:       st.Table,
		Columns:     st.Columns,
		Unique:      st.Unique,
		Text:        st.Text,
		IfNotExists: st.IfNotExists,
	}, nil
}

func lowerInsert(st *ast.InsertStmt, provider SchemaProvider, env *Env) (ir.Statement, error) {
	var tableCols []ir.Column
	if provider != nil {
		var err error
		tableCols, err = provider.Schema(st.Table)
		if err != nil {
			return nil, err
		}
	}

	s := &scope{provider: provider, env: env}

	// `from … | insert target`: the pipeline's output columns are the target
	// columns, positionally.
	if st.Source != nil {
		src, err := resolvePipelineCalls(st.Source.Calls, provider, env)
		if err != nil {
			return nil, err
		}
		columns := make([]string, len(src.Columns))
		for i, c := range src.Columns {
			columns[i] = c.Name
		}
		out := &ir.InsertStmt{Table: st.Table, Columns: columns, Source: src}
		if err := lowerInsertConflict(st, s, tableCols, out); err != nil {
			return nil, err
		}
		ret, err := lowerReturning(st.Returning, tableCols, provider, env)
		if err != nil {
			return nil, err
		}
		out.Returning = ret
		return out, nil
	}

	resolved := make([]map[string]ir.Expr, len(st.Rows))
	seen := make(map[string]bool, 8)
	columns := make([]string, 0, 8)

	for i, row := range st.Rows {
		fields := make(map[string]ir.Expr, len(row.Fields))
		for name, e := range row.Fields {
			if tableCols != nil {
				if err := validateInsertField(name, e, tableCols, st.Table); err != nil {
					return nil, err
				}
			}
			r, err := s.resolveExpr(e)
			if err != nil {
				return nil, err
			}
			fields[name] = r
			if !seen[name] {
				seen[name] = true
				columns = append(columns, name)
			}
		}
		resolved[i] = fields
	}
	sort.Strings(columns)

	rows := make([][]ir.Expr, len(resolved))
	for i, fields := range resolved {
		row := make([]ir.Expr, len(columns))
		for j, name := range columns {
			row[j] = fields[name]
		}
		rows[i] = row
	}

	out := &ir.InsertStmt{Table: st.Table, Columns: columns, Rows: rows}
	if err := lowerInsertConflict(st, s, tableCols, out); err != nil {
		return nil, err
	}
	ret, err := lowerReturning(st.Returning, tableCols, provider, env)
	if err != nil {
		return nil, err
	}
	out.Returning = ret
	return out, nil
}

// lowerInsertConflict resolves an insert's optional `on conflict` clause into
// out.Conflict.
func lowerInsertConflict(
	st *ast.InsertStmt,
	s *scope,
	tableCols []ir.Column,
	out *ir.InsertStmt,
) error {
	if st.Conflict == nil {
		return nil
	}
	if len(st.Conflict.Targets) > 1 {
		return unimplemented("composite on conflict target")
	}
	if tableCols != nil {
		if err := validateConflictTarget(st.Conflict.Target, tableCols, st.Table); err != nil {
			return err
		}
	}
	clause := &ir.ConflictClause{Target: st.Conflict.Target}
	switch st.Conflict.Action {
	case "nothing":
		clause.DoNothing = true
	case "update":
		assignments, err := s.lowerConflictAssignments(st.Conflict.Assignments, tableCols, st.Table)
		if err != nil {
			return err
		}
		clause.Assignments = assignments
		if st.Conflict.Filter != nil {
			where, err := s.lowerConflictWhere(st.Conflict.Filter, tableCols, st.Table)
			if err != nil {
				return err
			}
			clause.Where = where
		}
	default:
		return fmt.Errorf(
			"%w: unknown on conflict action %q",
			ErrInvalidArgument,
			st.Conflict.Action,
		)
	}
	out.Conflict = clause
	return nil
}

// lowerConflictAssignments resolves the `do update { … }` body. Each assignment
// target must name a table column, and the value is resolved with the
// `excluded.<col>` qualifier enabled so it can reference the proposed row.
func (s *scope) lowerConflictAssignments(
	assignments []ast.Assignment,
	tableCols []ir.Column,
	tableName string,
) ([]ir.Assignment, error) {
	// The existing row is the assignment context: bare references resolve to
	// its columns, and `excluded.<col>` to the proposed row.
	s.columns = tableCols
	s.source = tableName
	s.excludedCols = tableCols
	out := make([]ir.Assignment, 0, len(assignments))
	for _, a := range assignments {
		if tableCols != nil && !hasColumn(tableCols, a.Name) {
			return nil, fmt.Errorf(
				"%w: column %q not found in table %q",
				ErrColumnNotFound,
				a.Name,
				tableName,
			)
		}
		v, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, ir.Assignment{Name: a.Name, Value: v})
	}
	return out, nil
}

// lowerConflictWhere resolves the optional `where` guard on a `do update`
// clause. It is resolved in the same context as the assignments — the existing
// row, with `excluded.<col>` enabled — and must be boolean.
func (s *scope) lowerConflictWhere(
	where ast.Expr,
	tableCols []ir.Column,
	tableName string,
) (ir.Expr, error) {
	s.columns = tableCols
	s.source = tableName
	s.excludedCols = tableCols
	resolved, err := s.resolveExpr(where)
	if err != nil {
		return nil, err
	}
	if t := exprType(resolved); t != ir.TypeBool && t != ir.TypeUnknown && t != ir.TypeNull {
		return nil, fmt.Errorf(
			"%w: on conflict where must be boolean, got %s",
			ErrInvalidArgument, t,
		)
	}
	return resolved, nil
}

// hasColumn reports whether name matches a top-level column (case-insensitively).
func hasColumn(cols []ir.Column, name string) bool {
	for idx := range cols {
		if strings.EqualFold(cols[idx].Name, name) {
			return true
		}
	}
	return false
}

// validateConflictTarget checks that an `on conflict <target>` clause names a
// primary-key column or a unique-index column of the target table. A bare
// `on conflict` (empty target) is always valid.
func validateConflictTarget(target string, tableCols []ir.Column, tableName string) error {
	if target == "" {
		return nil
	}
	for idx := range tableCols {
		if strings.EqualFold(tableCols[idx].Name, target) {
			if !tableCols[idx].PrimaryKey && !tableCols[idx].Unique {
				return fmt.Errorf(
					"%w: conflict target %q is not a primary key or unique index of table %q",
					ErrUnimplemented,
					target,
					tableName,
				)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: conflict target %q not found in table %q", ErrColumnNotFound, target, tableName)
}

// validateInsertField checks that an insert field name matches the table schema,
// verifying composite column leaves and rejecting undeclared fields.
func validateInsertField(
	name string,
	expr ast.Expr,
	tableCols []ir.Column,
	tableName string,
) error {
	// Direct column match first (handles bare columns as well as flattened dotted column names).
	var directCol *ir.Column
	for idx := range tableCols {
		if strings.EqualFold(tableCols[idx].Name, name) {
			directCol = &tableCols[idx]
			break
		}
	}
	if directCol != nil {
		if tup, ok := expr.(*ast.TupleExpr); ok && len(directCol.Fields) > 0 {
			for _, tf := range tup.Fields {
				leafFound := false
				for idx := range directCol.Fields {
					if strings.EqualFold(directCol.Fields[idx].Name, tf.Name) {
						leafFound = true
						break
					}
				}
				if !leafFound {
					return fmt.Errorf(
						"%w: field %q not found in composite column %q",
						ErrUnknownField,
						tf.Name,
						directCol.Name,
					)
				}
			}
		}
		return nil
	}

	if strings.Contains(name, ".") {
		parts := strings.Split(name, ".")
		parentName := parts[0]
		var parentCol *ir.Column
		for idx := range tableCols {
			if strings.EqualFold(tableCols[idx].Name, parentName) {
				parentCol = &tableCols[idx]
				break
			}
		}
		if parentCol == nil {
			return fmt.Errorf("%w: column %q in table %q", ErrColumnNotFound, parentName, tableName)
		}

		curr := parentCol
		for _, part := range parts[1:] {
			if len(curr.Fields) == 0 {
				return fmt.Errorf("%w: column %q is not composite", ErrUnknownField, curr.Name)
			}
			var found *ir.Column
			for idx := range curr.Fields {
				if strings.EqualFold(curr.Fields[idx].Name, part) {
					found = &curr.Fields[idx]
					break
				}
			}
			if found == nil {
				return fmt.Errorf(
					"%w: field %q not found in composite %q",
					ErrUnknownField,
					part,
					curr.Name,
				)
			}
			curr = found
		}
		return nil
	}

	return fmt.Errorf("%w: column %q in table %q", ErrColumnNotFound, name, tableName)
}

func lowerUpdate(st *ast.UpdateStmt, provider SchemaProvider, env *Env) (ir.Statement, error) {
	p, err := resolvePipeline(&st.Source, provider, env)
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
	ret, err := lowerReturning(st.Returning, p.Columns, provider, env)
	if err != nil {
		return nil, err
	}
	return &ir.UpdateStmt{Pipeline: p, Assignments: assigns, Returning: ret}, nil
}

func lowerDelete(st *ast.DeleteStmt, provider SchemaProvider, env *Env) (ir.Statement, error) {
	p, err := resolvePipeline(&st.Source, provider, env)
	if err != nil {
		return nil, err
	}
	ret, err := lowerReturning(st.Returning, p.Columns, provider, env)
	if err != nil {
		return nil, err
	}
	return &ir.DeleteStmt{Pipeline: p, Returning: ret}, nil
}

// lowerReturning resolves a DML statement's `returning` projection against the
// affected row's columns. A bare field infers its name from the value; an
// unknown column is rejected.
func lowerReturning(
	assigns []ast.Assignment,
	cols []ir.Column,
	provider SchemaProvider,
	env *Env,
) ([]ir.Assignment, error) {
	if len(assigns) == 0 {
		return nil, nil
	}
	s := &scope{provider: provider, env: env, columns: cols}
	out := make([]ir.Assignment, len(assigns))
	for i, a := range assigns {
		e, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, err
		}
		name := a.Name
		if name == "" {
			name, err = s.inferName(a.Value)
			if err != nil {
				return nil, err
			}
		}
		out[i] = ir.Assignment{Name: name, Value: e}
	}
	return out, nil
}
