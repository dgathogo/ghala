package sema

import (
	"fmt"
	"hash/fnv"
	"math"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

const (
	// MaxColumns is the frozen maximum number of columns in a table or fields
	// in a composite type.
	MaxColumns = 2048
	// MaxEnumMembers is the frozen maximum number of members in an enum
	// (matching signed int16 ordinals [-32768 .. 32767]).
	MaxEnumMembers = 65536
	// MaxIndexKeys is the maximum number of key expressions/columns in an index.
	MaxIndexKeys = 32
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

func unknownTransform(name string) error {
	switch strings.ToLower(name) {
	case "where":
		return fmt.Errorf("%w: %q (PRQL uses 'filter' instead of SQL 'WHERE')", ErrUnknownFunction, name)
	case "order", "order_by":
		return fmt.Errorf("%w: %q (PRQL uses 'sort' instead of SQL 'ORDER BY')", ErrUnknownFunction, name)
	case "limit":
		return fmt.Errorf("%w: %q (PRQL uses 'take' instead of SQL 'LIMIT')", ErrUnknownFunction, name)
	default:
		return unknownFunc(name)
	}
}

// LowerStatement lowers a parsed statement into resolved IR against a fresh
// compilation environment. It is the backend gate: the switch below is the
// single source of truth for what the engine can execute, and every other
// statement is reported unimplemented.
func LowerStatement(stmt syntax.Statement, provider SchemaProvider) (ir.Statement, error) {
	return LowerStatementEnv(stmt, provider, NewEnv())
}

// LowerStatementEnv lowers a parsed statement against env, so `let` bindings
// declared by earlier statements resolve. A nil env behaves as an empty one.
func LowerStatementEnv(
	stmt syntax.Statement,
	provider SchemaProvider,
	env *Env,
) (ir.Statement, error) {
	if env == nil {
		env = NewEnv()
	}
	inlineCount := new(int)
	scalarBudget := MaxExpandedASTNodes
	switch st := stmt.(type) {
	case *syntax.PipelineStmt:
		p, err := resolvePipelineWithCount(st, provider, env, inlineCount, &scalarBudget)
		if err != nil {
			return nil, err
		}
		return &ir.PipelineStmt{Pipeline: p}, nil

	case *syntax.LetStmt:
		return lowerLet(st, provider, env, inlineCount, &scalarBudget)

	case *syntax.CreateTypeStmt:
		return lowerCreateType(st, provider)
	case *syntax.CreateEnumStmt:
		return lowerCreateEnum(st)
	case *syntax.CreateTableStmt:
		return lowerCreateTable(st, provider)
	case *syntax.ImportTableStmt:
		return lowerImportTable(st)
	case *syntax.CreateViewStmt:
		return lowerCreateView(st, provider, env, inlineCount, &scalarBudget)
	case *syntax.CreateIndexStmt:
		return lowerCreateIndex(st, provider, env, inlineCount, &scalarBudget)
	case *syntax.AlterTableStmt:
		return lowerAlterTable(st, provider)

	case *syntax.DropTableStmt:
		return &ir.DropStmt{Kind: "table", Name: st.Name, IfExists: st.IfExists}, nil
	case *syntax.DropViewStmt:
		return &ir.DropViewStmt{Name: st.Name, IfExists: st.IfExists}, nil
	case *syntax.DropIndexStmt:
		return &ir.DropStmt{Kind: "index", Name: st.Name, IfExists: st.IfExists}, nil
	case *syntax.DropTypeStmt:
		return &ir.DropStmt{Kind: "type", Name: st.Name, IfExists: st.IfExists}, nil
	case *syntax.DropEnumStmt:
		return &ir.DropStmt{Kind: "enum", Name: st.Name, IfExists: st.IfExists}, nil

	case *syntax.InsertStmt:
		return lowerInsert(st, provider, env, inlineCount, &scalarBudget)
	case *syntax.UpdateStmt:
		return lowerUpdate(st, provider, env, inlineCount, &scalarBudget)
	case *syntax.DeleteStmt:
		return lowerDelete(st, provider, env, inlineCount, &scalarBudget)

	case *syntax.CheckpointStmt:
		return &ir.AdminStmt{Kind: "checkpoint"}, nil
	case *syntax.BackupStmt:
		return &ir.AdminStmt{
			Kind:       "backup",
			Name:       st.Path,
			ParamIndex: st.ParamIndex,
			ParamName:  st.ParamName,
		}, nil
	case *syntax.VacuumStmt:
		return &ir.VacuumStmt{}, nil
	case *syntax.BeginStmt:
		return &ir.BeginStmt{ReadOnly: st.ReadOnly}, nil
	case *syntax.CommitStmt:
		return &ir.AdminStmt{Kind: "commit"}, nil
	case *syntax.RollbackStmt:
		if st.To != "" {
			return &ir.AdminStmt{Kind: "rollback_to", Name: st.To}, nil
		}
		return &ir.AdminStmt{Kind: "rollback"}, nil
	case *syntax.SavepointStmt:
		return &ir.AdminStmt{Kind: "savepoint", Name: st.Name}, nil
	case *syntax.ReleaseStmt:
		return &ir.ReleaseStmt{Name: st.Name}, nil

	default:
		return nil, unimplemented(describeStmt(stmt))
	}
}

// describeStmt names a statement node for an unimplemented error.
func describeStmt(stmt syntax.Statement) string {
	return fmt.Sprintf("statement %T", stmt)
}

// lowerLet lowers a `let` binding into the compilation environment and returns a
// marker statement.
func lowerLet(
	st *syntax.LetStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (ir.Statement, error) {
	if fn, ok := st.Value.(*syntax.FuncExpr); ok {
		return lowerFuncLet(st.Name, fn, env)
	}

	p, expandedVal, ok, err := relationValue(st.Value, provider, env, inlineCount, scalarBudget)
	if err != nil {
		return nil, err
	}
	if ok {
		env.bindRelation(st.Name, p)
		return &ir.LetStmt{Name: st.Name, Relation: true}, nil
	}

	if scalarBudget == nil {
		b := MaxExpandedASTNodes
		scalarBudget = &b
	}
	scalarScope := &scope{provider: provider, env: env, inlineCount: inlineCount, scalarBudget: scalarBudget}
	v, err := scalarScope.resolveExpr(expandedVal)
	if err != nil {
		return nil, err
	}
	budget := MaxExpandedASTNodes
	if err := chargeIRExpr(v, &budget); err != nil {
		return nil, err
	}
	env.bindScalar(st.Name, v)
	return &ir.LetStmt{Name: st.Name}, nil
}

// lowerFuncLet binds a user-defined function.
func lowerFuncLet(name string, fn *syntax.FuncExpr, env *Env) (ir.Statement, error) {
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
// resolved pipeline. When it is not a relation, the returned syntax.Expr holds
// any macro-expanded AST so the caller does not re-expand it.
func relationValue(
	e syntax.Expr,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (*ir.Pipeline, syntax.Expr, bool, error) {
	if call, ok := e.(*syntax.CallExpr); ok && env != nil {
		if _, isUF := env.lookupUserFunc(call.Func); isUF {
			helper := &scope{provider: provider, env: env, inlineCount: inlineCount, scalarBudget: scalarBudget}
			expanded, err := helper.expandUserFuncsAST(call)
			if err != nil {
				return nil, nil, false, err
			}
			e = expanded
		}
	} else if id, ok := e.(*syntax.IdentExpr); ok && !id.Quoted && env != nil {
		if _, isRel := env.relation(id.Name); !isRel {
			if uf, isUF := env.lookupUserFunc(id.Name); isUF && len(uf.params) == 0 {
				helper := &scope{provider: provider, env: env, inlineCount: inlineCount, scalarBudget: scalarBudget}
				expanded, err := helper.expandUserFuncsAST(id)
				if err != nil {
					return nil, nil, false, err
				}
				e = expanded
			}
		}
	}

	switch v := e.(type) {
	case *syntax.ArrayExpr:
		if len(v.Items) == 0 {
			return nil, e, false, nil
		}
		if _, isTuple := v.Items[0].(*syntax.TupleExpr); !isTuple {
			return nil, e, false, nil
		}
		rel, err := resolveRelationWithCount(v.Items, env, inlineCount, scalarBudget)
		if err != nil {
			return nil, nil, false, err
		}
		return &ir.Pipeline{Relation: rel, Columns: rel.Columns}, e, true, nil

	case *syntax.IdentExpr:
		if !v.Quoted && env != nil {
			if rel, ok := env.relation(v.Name); ok {
				return rel, e, true, nil
			}
		}
		return nil, e, false, nil

	case *syntax.CallExpr:
		var probeCount int
		if inlineCount != nil {
			probeCount = *inlineCount
		}
		calls, err := flattenPipelineExprWithScope(v, &scope{
			provider:     provider,
			env:          env,
			inlineCount:  &probeCount,
			scalarBudget: scalarBudget,
		})
		if err == nil && len(calls) > 0 {
			if head, ok := calls[0].(*syntax.CallExpr); ok && isFromCall(head) {
				if inlineCount != nil {
					*inlineCount = probeCount
				}
				p, err := resolvePipelineCallsWithCount(calls, provider, env, inlineCount, scalarBudget)
				if err != nil {
					return nil, nil, false, err
				}
				return p, e, true, nil
			}
		}
		return nil, e, false, nil

	default:
		return nil, e, false, nil
	}
}

func lowerCreateType(st *syntax.CreateTypeStmt, provider SchemaProvider) (ir.Statement, error) {
	tup, ok := st.Type.(*syntax.TupleType)
	if !ok {
		return nil, fmt.Errorf("%w: create type %q requires a struct body", ErrInvalidArgument, st.Name)
	}
	if len(tup.Fields) == 0 {
		return nil, fmt.Errorf("%w: create type %q requires at least one field", ErrInvalidArgument, st.Name)
	}
	if len(tup.Fields) > MaxColumns {
		return nil, fmt.Errorf(
			"%w: type %q has %d fields, maximum is %d",
			ErrColumnLimitExceeded, st.Name, len(tup.Fields), MaxColumns,
		)
	}
	fields, err := lowerTypeFields(tup)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(fields))
	visiting := map[string]bool{strings.ToLower(st.Name): true}
	done := make(map[string]bool)
	for _, f := range fields {
		if f.Name == "" {
			return nil, fmt.Errorf("%w: create type %q fields must be named", ErrInvalidArgument, st.Name)
		}
		key := strings.ToLower(f.Name)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%w: duplicate field %q in type %q", ErrDuplicateName, f.Name, st.Name)
		}
		seen[key] = struct{}{}
		if f.Type == ir.TypeUnknown && f.TypeName != "" {
			if strings.EqualFold(f.TypeName, st.Name) {
				return nil, fmt.Errorf("%w: recursive composite type %q", ErrInvalidArgument, st.Name)
			}
			if provider != nil {
				if err := checkTypeCycle(f.TypeName, provider, visiting, done); err != nil {
					return nil, err
				}
			}
		}
	}
	return &ir.CreateTypeStmt{Name: st.Name, Fields: fields}, nil
}

func checkTypeCycle(typeName string, provider SchemaProvider, visiting, done map[string]bool) error {
	key := strings.ToLower(typeName)
	if done[key] {
		return nil
	}
	if visiting[key] {
		return fmt.Errorf("%w: cyclic composite type reference involving %q", ErrInvalidArgument, typeName)
	}
	fields, ok := provider.Composite(typeName)
	if !ok {
		done[key] = true
		return nil
	}
	visiting[key] = true
	defer delete(visiting, key)
	for _, f := range fields {
		if f.TypeName != "" && (f.Type == ir.TypeComposite || f.Type == ir.TypeUnknown) {
			if err := checkTypeCycle(f.TypeName, provider, visiting, done); err != nil {
				return err
			}
		}
	}
	done[key] = true
	return nil
}

// lowerTypeFields resolves the fields of a composite type body.
func lowerTypeFields(typ syntax.TypeExpr) ([]ir.TypeField, error) {
	tup, ok := typ.(*syntax.TupleType)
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

// columnTypeName resolves a column or composite-field type expression.
func columnTypeName(column string, typ syntax.TypeExpr) (ir.Type, string, error) {
	switch typ.(type) {
	case *syntax.ArrayType:
		return ir.TypeUnknown, "", fmt.Errorf(
			"%w: column %q is an array; arrays are not supported as column types, use a json column",
			ErrUnsupportedColumnType,
			column,
		)
	case *syntax.TupleType:
		return ir.TypeUnknown, "", fmt.Errorf(
			"%w: column %q is a tuple; declare a composite type with `create type` and use it by name",
			ErrUnsupportedColumnType,
			column,
		)
	case *syntax.FuncType:
		return ir.TypeUnknown, "", fmt.Errorf(
			"%w: column %q is a function type; functions are not column types",
			ErrUnsupportedColumnType,
			column,
		)
	default:
		return resolveTypeName(typ), typeNameOf(typ), nil
	}
}

func lowerCreateEnum(st *syntax.CreateEnumStmt) (ir.Statement, error) {
	if len(st.Members) > MaxEnumMembers {
		return nil, fmt.Errorf(
			"%w: %d members, maximum is %d",
			ErrEnumMemberLimit,
			len(st.Members),
			MaxEnumMembers,
		)
	}
	members := make([]ir.EnumMember, len(st.Members))
	seenNames := make(map[string]struct{}, len(st.Members))
	for i, m := range st.Members {
		key := strings.ToLower(m.Name)
		if _, dup := seenNames[key]; dup {
			return nil, fmt.Errorf("%w: duplicate enum member %q", ErrDuplicateName, m.Name)
		}
		seenNames[key] = struct{}{}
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
// and foreign key.
func lowerColumnDef(c syntax.ColumnDef, provider SchemaProvider) (ir.ColumnDef, ir.Type, error) {
	typ, typeName, err := columnTypeName(c.Name, c.Type)
	if err != nil {
		return ir.ColumnDef{}, ir.TypeUnknown, err
	}
	var def ir.Expr
	if c.Default != nil {
		def, err = resolveDefaultExpr(c.Default, typ, typeName, "default for column "+c.Name, provider)
		if err != nil {
			return ir.ColumnDef{}, ir.TypeUnknown, err
		}
	}
	var ref *ir.ForeignKey
	if c.References != nil {
		tblSegs := identsToStrings(c.References.TableSegments)
		if len(tblSegs) == 0 && c.References.Table != "" {
			tblSegs = []string{c.References.Table}
		}
		colSegs := identsToStrings(c.References.ColumnSegments)
		if len(colSegs) == 0 && c.References.Column != "" {
			colSegs = []string{c.References.Column}
		}
		ref = &ir.ForeignKey{
			Table:          c.References.Table,
			TableSegments:  tblSegs,
			Column:         c.References.Column,
			ColumnSegments: colSegs,
			OnDelete:       c.References.OnDelete,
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

func lowerAlterTable(st *syntax.AlterTableStmt, provider SchemaProvider) (ir.Statement, error) {
	tblSegs := []string{st.Table}
	if st.Rename != nil {
		var colSegs []string
		if st.Rename.Column != "" {
			colSegs = []string{st.Rename.Column}
		}
		var toSegs []string
		if st.Rename.To != "" {
			toSegs = []string{st.Rename.To}
		}
		return &ir.AlterTableStmt{
			Table:         st.Table,
			TableSegments: tblSegs,
			Rename: &ir.RenameAction{
				Column:         st.Rename.Column,
				ColumnSegments: colSegs,
				To:             st.Rename.To,
				ToSegments:     toSegs,
			},
		}, nil
	}
	if st.Drop != "" {
		return &ir.AlterTableStmt{
			Table:         st.Table,
			TableSegments: tblSegs,
			Drop:          st.Drop,
			DropSegments:  []string{st.Drop},
		}, nil
	}
	if st.Restart != nil {
		if st.Restart.Value < 1 {
			return nil, fmt.Errorf("%w: restart value must be >= 1, got %d", ErrInvalidArgument, st.Restart.Value)
		}
		return &ir.AlterTableStmt{
			Table:         st.Table,
			TableSegments: tblSegs,
			Restart: &ir.RestartAction{
				Column:         st.Restart.Column,
				ColumnSegments: []string{st.Restart.Column},
				Value:          st.Restart.Value,
			},
		}, nil
	}
	if st.Add == nil {
		return nil, fmt.Errorf("%w: alter table requires an action", ErrInvalidArgument)
	}
	var existingCols []ir.Column
	hasExisting := false
	if provider != nil {
		existing, schemaErr := provider.Schema(st.Table)
		if schemaErr == nil {
			hasExisting = true
			if len(existing)+1 > MaxColumns {
				return nil, fmt.Errorf(
					"%w: table %q exceeds maximum %d columns",
					ErrColumnLimitExceeded, st.Table, MaxColumns,
				)
			}
			if hasColumn(existing, st.Add.Name) {
				return nil, fmt.Errorf(
					"%w: column %q already exists in table %q",
					ErrDuplicateName, st.Add.Name, st.Table,
				)
			}
			existingCols = enrichColumns(existing, provider)
		} else if !isSchemaNotFoundErr(schemaErr) {
			return nil, schemaErr
		}
	}
	col, typ, err := lowerColumnDef(*st.Add, provider)
	if err != nil {
		return nil, err
	}
	if st.Add.Check != nil && (hasExisting || provider == nil) {
		newCheckCol := checkColumnFromDef(col, typ, provider)
		checkCols := append(existingCols, newCheckCol)
		checkText, err := validateColumnCheck(*st.Add, checkCols, provider)
		if err != nil {
			return nil, err
		}
		col.CheckText = checkText
	}
	return &ir.AlterTableStmt{Table: st.Table, TableSegments: tblSegs, Add: &col}, nil
}

func lowerCreateTable(st *syntax.CreateTableStmt, provider SchemaProvider) (ir.Statement, error) {
	if len(st.Columns) == 0 {
		return nil, fmt.Errorf("%w: create table %q requires at least one column", ErrInvalidArgument, st.Name)
	}
	if len(st.Columns) > MaxColumns {
		return nil, fmt.Errorf(
			"%w: table %q has %d columns, maximum is %d",
			ErrColumnLimitExceeded, st.Name, len(st.Columns), MaxColumns,
		)
	}
	cols := make([]ir.ColumnDef, len(st.Columns))
	types := make([]ir.Type, len(st.Columns))
	byName := make(map[string]int, len(st.Columns))
	for i, c := range st.Columns {
		key := strings.ToLower(c.Name)
		if _, dup := byName[key]; dup {
			return nil, fmt.Errorf("%w: duplicate column %q in table %q", ErrDuplicateName, c.Name, st.Name)
		}
		col, typ, err := lowerColumnDef(c, provider)
		if err != nil {
			return nil, err
		}
		cols[i] = col
		types[i] = typ
		byName[key] = i
	}

	// Fold a table-level `primary_key { … }` into the named columns.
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

	// Resolve every CHECK predicate against the table's columns.
	checkCols := make([]ir.Column, len(cols))
	for i := range cols {
		checkCols[i] = checkColumnFromDef(cols[i], types[i], provider)
	}
	for i := range cols {
		checkText, err := validateColumnCheck(st.Columns[i], checkCols, provider)
		if err != nil {
			return nil, err
		}
		if st.Columns[i].Check != nil {
			cols[i].CheckText = checkText
		}
	}

	pkSegs := make([][]string, len(st.PrimaryKeySegments))
	for i, segs := range st.PrimaryKeySegments {
		pkSegs[i] = identsToStrings(segs)
	}

	return &ir.CreateTableStmt{
		Name:               st.Name,
		NameSegments:       []string{st.Name},
		Columns:            cols,
		PrimaryKeySegments: pkSegs,
		IfNotExists:        st.IfNotExists,
	}, nil
}

func lowerCreateView(
	st *syntax.CreateViewStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (ir.Statement, error) {
	if st.OrReplace && st.IfNotExists {
		return nil, fmt.Errorf(
			"%w: 'or replace' and 'if not exists' are mutually exclusive in 'create view'",
			ErrInvalidArgument,
		)
	}
	if st.Name == "" {
		return nil, fmt.Errorf("%w: create view requires a name", ErrInvalidArgument)
	}
	if st.Query == nil || st.Query.Explain {
		return nil, fmt.Errorf("%w: create view requires a non-explain pipeline", ErrInvalidArgument)
	}
	p, err := resolvePipelineWithCount(st.Query, provider, env, inlineCount, scalarBudget)
	if err != nil {
		return nil, err
	}
	canonQuery, err := ir.FormatPipeline(p)
	if err != nil {
		return nil, err
	}
	return &ir.CreateViewStmt{
		Name:           st.Name,
		Pipeline:       p,
		CanonicalQuery: canonQuery,
		OrReplace:      st.OrReplace,
		IfNotExists:    st.IfNotExists,
	}, nil
}

func lowerCreateIndex(
	st *syntax.CreateIndexStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
) (ir.Statement, error) {
	keyCount := len(st.Keys)
	if keyCount == 0 {
		return nil, fmt.Errorf("%w: index requires at least one key", ErrInvalidArgument)
	}
	if keyCount > MaxIndexKeys {
		return nil, fmt.Errorf(
			"%w: index has %d keys, maximum is %d",
			ErrColumnLimitExceeded, keyCount, MaxIndexKeys,
		)
	}
	if len(st.Include) > MaxColumns {
		return nil, fmt.Errorf(
			"%w: index include has %d columns, maximum is %d",
			ErrColumnLimitExceeded, len(st.Include), MaxColumns,
		)
	}

	tokenizer := st.Tokenizer
	if st.Text {
		if st.Unique {
			return nil, fmt.Errorf("%w: text index cannot be unique", ErrInvalidArgument)
		}
		if len(st.Include) > 0 {
			return nil, fmt.Errorf("%w: text index cannot have include columns", ErrInvalidArgument)
		}
		if tokenizer == "" {
			tokenizer = "words"
		} else if tokenizer != "words" && tokenizer != "trigram" {
			return nil, fmt.Errorf("%w: invalid text index tokenizer %q", ErrInvalidArgument, tokenizer)
		}
	} else if tokenizer != "" {
		return nil, fmt.Errorf("%w: tokenizer option is only valid on text indexes", ErrInvalidArgument)
	}

	include := make([]string, len(st.Include))
	includeSegs := make([][]string, len(st.Include))
	seenInc := make(map[string]struct{}, len(st.Include))
	for i, inc := range st.Include {
		key := strings.ToLower(inc.Name)
		if _, dup := seenInc[key]; dup {
			return nil, fmt.Errorf("%w: duplicate include column %q", ErrDuplicateName, inc.Name)
		}
		seenInc[key] = struct{}{}
		include[i] = inc.Name
		includeSegs[i] = []string{inc.Name}
	}

	var (
		tableCols []ir.Column
		schemaErr error
	)
	if provider != nil {
		tableCols, schemaErr = provider.Schema(st.Table)
		if schemaErr == nil {
			tableCols = enrichColumns(tableCols, provider)
			for _, inc := range st.Include {
				idx, _, err := lookupColumnSegments(tableCols, []string{inc.Name})
				if err != nil {
					return nil, err
				}
				if idx < 0 {
					return nil, fmt.Errorf(
						"%w: include column %q not found in table %q",
						ErrColumnNotFound, inc.Name, st.Table,
					)
				}
			}
		} else if !isSchemaNotFoundErr(schemaErr) {
			return nil, schemaErr
		}
	}

	keys := make([]ir.IndexKey, 0, keyCount)
	seenKeys := make(map[string]struct{}, len(st.Keys))
	for _, k := range st.Keys {
		if k.Expr != nil {
			if st.Text {
				return nil, fmt.Errorf("%w: text index cannot use expression keys", ErrInvalidArgument)
			}
			if provider != nil && schemaErr != nil {
				return nil, schemaErr
			}
			sc := &scope{
				provider:     provider,
				env:          env,
				columns:      tableCols,
				source:       st.Table,
				sourceCols:   tableCols,
				inlineCount:  inlineCount,
				scalarBudget: scalarBudget,
			}
			expandedExpr, err := sc.expandUserFuncsAST(k.Expr)
			if err != nil {
				return nil, err
			}
			if sc.isWindowCall(expandedExpr) {
				return nil, fmt.Errorf(
					"%w: index expression key cannot contain aggregates or window functions",
					ErrInvalidArgument,
				)
			}
			resolved, err := sc.resolveExpr(expandedExpr)
			if err != nil {
				return nil, err
			}
			keyBudget := MaxExpandedASTNodes
			if err := chargeIRExpr(resolved, &keyBudget); err != nil {
				return nil, err
			}
			if err := validateIndexExpr(resolved); err != nil {
				return nil, err
			}
			exprText, err := ir.FormatExpr(resolved)
			if err != nil {
				return nil, err
			}
			dupKey := "expr:" + strings.ToLower(exprText)
			if _, dup := seenKeys[dupKey]; dup {
				return nil, fmt.Errorf("%w: duplicate index expression key %q", ErrDuplicateName, exprText)
			}
			seenKeys[dupKey] = struct{}{}
			keys = append(keys, ir.IndexKey{
				Expr:     resolved,
				ExprText: exprText,
			})
			continue
		}

		segs := identsToStrings(k.Segments)
		if len(segs) == 0 && k.Column != "" {
			segs = []string{k.Column}
		}
		dupKey := "col:" + strings.ToLower(strings.Join(segs, "\x00"))
		if _, dup := seenKeys[dupKey]; dup {
			return nil, fmt.Errorf("%w: duplicate index key column %q", ErrDuplicateName, joinStrings(segs))
		}
		seenKeys[dupKey] = struct{}{}

		if provider != nil && schemaErr == nil {
			resolved, err := resolveInColumnsSegments(tableCols, segs, joinStrings(segs), 0, false, provider)
			if err != nil {
				return nil, err
			}
			if st.Text && ir.ExprType(resolved) != ir.TypeText {
				return nil, fmt.Errorf(
					"%w: text index key column %q must have text type, got %s",
					ErrTypeMismatch, joinStrings(segs), ir.ExprType(resolved),
				)
			}
		}
		keys = append(keys, ir.IndexKey{
			Column:   k.Column,
			Segments: segs,
		})
	}

	name := st.Name
	if name == "" {
		name = synthesizeIndexName(st.Table, keys, st.Unique, st.Text)
	}
	tblSegs := identsToStrings(st.TableSegments)
	if len(tblSegs) == 0 && st.Table != "" {
		tblSegs = []string{st.Table}
	}

	return &ir.CreateIndexStmt{
		Name:            name,
		Table:           st.Table,
		TableSegments:   tblSegs,
		Keys:            keys,
		Include:         include,
		IncludeSegments: includeSegs,
		Unique:          st.Unique,
		IsText:          st.Text,
		Tokenizer:       tokenizer,
		IfNotExists:     st.IfNotExists,
	}, nil
}

func validateIndexExpr(e ir.Expr) error {
	return validatePureExpr(e, "index expression key")
}

func validatePureExpr(e ir.Expr, kind string) error {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *ir.Param:
		return fmt.Errorf("%w: %s cannot contain bound parameters", ErrInvalidArgument, kind)
	case *ir.RowRef, *ir.ExcludedRef:
		return fmt.Errorf("%w: %s cannot reference whole rows", ErrInvalidArgument, kind)
	case *ir.Unary:
		return validatePureExpr(ex.Expr, kind)
	case *ir.Binary:
		if err := validatePureExpr(ex.Left, kind); err != nil {
			return err
		}
		return validatePureExpr(ex.Right, kind)
	case *ir.IsNull:
		return validatePureExpr(ex.Expr, kind)
	case *ir.Call:
		if fn, ok := lookupFunc(ex.Func); ok {
			if fn.Kind == FuncAggregate {
				return fmt.Errorf(
					"%w: %s cannot contain aggregate/window function %q",
					ErrInvalidArgument, kind, ex.Func,
				)
			}
			if fn.Kind == FuncTransform {
				return fmt.Errorf(
					"%w: %s cannot contain subquery/transform %q",
					ErrInvalidArgument, kind, ex.Func,
				)
			}
		}
		if ex.Func == "std.date.now" {
			return fmt.Errorf(
				"%w: %s must be deterministic (cannot use date.now)",
				ErrInvalidArgument, kind,
			)
		}
		for _, a := range ex.Args {
			if err := validatePureExpr(a.Value, kind); err != nil {
				return err
			}
		}
	case *ir.FString:
		for _, p := range ex.Parts {
			if err := validatePureExpr(p.Expr, kind); err != nil {
				return err
			}
		}
	case *ir.Array:
		for _, it := range ex.Items {
			if err := validatePureExpr(it, kind); err != nil {
				return err
			}
		}
	case *ir.Tuple:
		for _, f := range ex.Fields {
			if err := validatePureExpr(f.Value, kind); err != nil {
				return err
			}
		}
	case *ir.Range:
		if err := validatePureExpr(ex.Start, kind); err != nil {
			return err
		}
		return validatePureExpr(ex.End, kind)
	case *ir.Case:
		for _, br := range ex.Branches {
			if err := validatePureExpr(br.Condition, kind); err != nil {
				return err
			}
			if err := validatePureExpr(br.Value, kind); err != nil {
				return err
			}
		}
	}
	return nil
}

func synthesizeIndexName(table string, keys []ir.IndexKey, unique, text bool) string {
	prefix := "idx"
	if text {
		prefix = "tidx"
	} else if unique {
		prefix = "uidx"
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(prefix))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.ToLower(table)))

	var b strings.Builder
	b.WriteString(prefix)
	b.WriteByte('_')
	b.WriteString(sanitizeIdentPart(table))

	hasExpr := false
	for _, k := range keys {
		_, _ = h.Write([]byte{0})
		if k.Expr != nil {
			hasExpr = true
			_, _ = h.Write([]byte("expr:"))
			_, _ = h.Write([]byte(k.ExprText))
			b.WriteString("_expr")
			continue
		}
		colPart := strings.Join(k.Segments, "_")
		if colPart == "" {
			colPart = k.Column
		}
		_, _ = h.Write([]byte(strings.ToLower(colPart)))
		b.WriteByte('_')
		b.WriteString(sanitizeIdentPart(colPart))
	}

	candidate := b.String()
	const maxIdent = 128
	if hasExpr || len(candidate) > maxIdent {
		suffix := fmt.Sprintf("_%08x", h.Sum32())
		if len(candidate)+len(suffix) > maxIdent {
			candidate = candidate[:maxIdent-len(suffix)]
		}
		candidate += suffix
	}
	return candidate
}

func sanitizeIdentPart(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "x"
	}
	return b.String()
}
