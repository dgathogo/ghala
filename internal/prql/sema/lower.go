package sema

import (
	"fmt"
	"hash/fnv"
	"math"
	"sort"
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
	switch st := stmt.(type) {
	case *syntax.PipelineStmt:
		p, err := resolvePipelineWithCount(st, provider, env, inlineCount)
		if err != nil {
			return nil, err
		}
		return &ir.PipelineStmt{Pipeline: p}, nil

	case *syntax.LetStmt:
		return lowerLet(st, provider, env, inlineCount)

	case *syntax.CreateTypeStmt:
		return lowerCreateType(st, provider)
	case *syntax.CreateEnumStmt:
		return lowerCreateEnum(st)
	case *syntax.CreateTableStmt:
		return lowerCreateTable(st, provider)
	case *syntax.ImportTableStmt:
		return lowerImportTable(st)
	case *syntax.CreateViewStmt:
		return lowerCreateView(st, provider, env, inlineCount)
	case *syntax.CreateIndexStmt:
		return lowerCreateIndex(st, provider, env, inlineCount)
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
		return lowerInsert(st, provider, env, inlineCount)
	case *syntax.UpdateStmt:
		return lowerUpdate(st, provider, env, inlineCount)
	case *syntax.DeleteStmt:
		return lowerDelete(st, provider, env, inlineCount)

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
) (ir.Statement, error) {
	if fn, ok := st.Value.(*syntax.FuncExpr); ok {
		return lowerFuncLet(st.Name, fn, env)
	}

	p, ok, err := relationValue(st.Value, provider, env, inlineCount)
	if err != nil {
		return nil, err
	}
	if ok {
		env.bindRelation(st.Name, p)
		return &ir.LetStmt{Name: st.Name, Relation: true}, nil
	}

	scalarBudget := MaxExpandedASTNodes
	scalarScope := &scope{provider: provider, env: env, inlineCount: inlineCount, scalarBudget: &scalarBudget}
	v, err := scalarScope.resolveExpr(st.Value)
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
// resolved pipeline.
func relationValue(
	e syntax.Expr,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
) (*ir.Pipeline, bool, error) {
	if call, ok := e.(*syntax.CallExpr); ok && env != nil {
		if _, isUF := env.lookupUserFunc(call.Func); isUF {
			helper := &scope{provider: provider, env: env, inlineCount: inlineCount}
			expanded, err := helper.expandUserFuncsAST(call)
			if err != nil {
				return nil, false, err
			}
			e = expanded
		}
	} else if id, ok := e.(*syntax.IdentExpr); ok && !id.Quoted && env != nil {
		if _, isRel := env.relation(id.Name); !isRel {
			if uf, isUF := env.lookupUserFunc(id.Name); isUF && len(uf.params) == 0 {
				helper := &scope{provider: provider, env: env, inlineCount: inlineCount}
				expanded, err := helper.expandUserFuncsAST(id)
				if err != nil {
					return nil, false, err
				}
				e = expanded
			}
		}
	}

	switch v := e.(type) {
	case *syntax.ArrayExpr:
		if len(v.Items) == 0 {
			return nil, false, nil
		}
		if _, isTuple := v.Items[0].(*syntax.TupleExpr); !isTuple {
			return nil, false, nil
		}
		rel, err := resolveRelationWithCount(v.Items, env, inlineCount)
		if err != nil {
			return nil, false, err
		}
		return &ir.Pipeline{Relation: rel, Columns: rel.Columns}, true, nil

	case *syntax.IdentExpr:
		if !v.Quoted && env != nil {
			if rel, ok := env.relation(v.Name); ok {
				return rel, true, nil
			}
		}
		return nil, false, nil

	case *syntax.CallExpr:
		calls, err := flattenPipelineExprWithScope(v, &scope{provider: provider, env: env, inlineCount: inlineCount})
		if err == nil && len(calls) > 0 {
			if head, ok := calls[0].(*syntax.CallExpr); ok && isFromCall(head) {
				p, err := resolvePipelineCallsWithCount(calls, provider, env, inlineCount)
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
				visited := map[string]bool{strings.ToLower(st.Name): true}
				if err := checkTypeCycle(f.TypeName, provider, visited); err != nil {
					return nil, err
				}
			}
		}
	}
	return &ir.CreateTypeStmt{Name: st.Name, Fields: fields}, nil
}

func checkTypeCycle(typeName string, provider SchemaProvider, visited map[string]bool) error {
	key := strings.ToLower(typeName)
	if visited[key] {
		return fmt.Errorf("%w: cyclic composite type reference involving %q", ErrInvalidArgument, typeName)
	}
	fields, ok := provider.Composite(typeName)
	if !ok {
		return nil
	}
	visited[key] = true
	defer delete(visited, key)
	for _, f := range fields {
		if f.TypeName != "" && (f.Type == ir.TypeComposite || f.Type == ir.TypeUnknown) {
			if err := checkTypeCycle(f.TypeName, provider, visited); err != nil {
				return err
			}
		}
	}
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
	p, err := resolvePipelineWithCount(st.Query, provider, env, inlineCount)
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
				provider:    provider,
				env:         env,
				columns:     tableCols,
				source:      st.Table,
				sourceCols:  tableCols,
				inlineCount: inlineCount,
			}
			expandedExpr, err := sc.expandUserFuncsAST(k.Expr)
			if err != nil {
				return nil, err
			}
			if isWindowCall(expandedExpr) {
				return nil, fmt.Errorf(
					"%w: index expression key cannot contain aggregates or window functions",
					ErrInvalidArgument,
				)
			}
			resolved, err := sc.resolveExpr(expandedExpr)
			if err != nil {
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

func lowerInsert(
	st *syntax.InsertStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
) (ir.Statement, error) {
	var tableCols []ir.Column
	if provider != nil {
		var err error
		tableCols, err = provider.Schema(st.Table)
		if err != nil {
			return nil, err
		}
		tableCols = enrichColumns(tableCols, provider)
	}

	tblSegs := identsToStrings(st.TableSegments)
	if len(tblSegs) == 0 && st.Table != "" {
		tblSegs = []string{st.Table}
	}

	s := &scope{provider: provider, env: env, inlineCount: inlineCount}

	// `from … | insert target`: the pipeline's output columns are the target
	// columns, positionally.
	if st.Source != nil {
		src, err := resolvePipelineCallsWithCount(st.Source.Calls, provider, env, inlineCount)
		if err != nil {
			return nil, err
		}
		columns := make([]string, len(src.Columns))
		colSegs := make([][]string, len(src.Columns))
		for i, c := range src.Columns {
			columns[i] = c.Name
			colSegs[i] = effectiveSegments(c)
		}
		out := &ir.InsertStmt{
			Table:          st.Table,
			TableSegments:  tblSegs,
			Columns:        columns,
			ColumnSegments: colSegs,
			Source:         src,
		}
		if err := lowerInsertConflict(st, s, tableCols, out); err != nil {
			return nil, err
		}
		ret, err := lowerReturning(st.Returning, tableCols, provider, env, inlineCount)
		if err != nil {
			return nil, err
		}
		out.Returning = ret
		return out, nil
	}

	type colMeta struct {
		name string
		segs []string
	}
	resolved := make([]map[string]ir.Expr, len(st.Rows))
	seen := make(map[string]bool, 8)
	colMetas := make([]colMeta, 0, 8)

	for i, row := range st.Rows {
		fields := make(map[string]ir.Expr, len(row.OrderedFields))
		for _, f := range row.OrderedFields {
			segs := identsToStrings(f.Segments)
			if len(segs) == 0 && f.Name != "" {
				segs = []string{f.Name}
			}
			var targetCol *ir.Column
			if tableCols != nil {
				var err error
				targetCol, err = validateInsertFieldSegments(segs, f.Name, f.Value, tableCols, st.Table, provider)
				if err != nil {
					return nil, err
				}
			}
			r, err := s.resolveExpr(f.Value)
			if err != nil {
				return nil, err
			}
			if targetCol != nil {
				r, err = s.coerceAndCheckTargetType(
					r,
					targetCol.Type,
					targetCol.TypeName,
					targetCol.EnumID,
					"column "+f.Name,
				)
				if err != nil {
					return nil, err
				}
			}
			fields[f.Name] = r
			if !seen[f.Name] {
				seen[f.Name] = true
				colMetas = append(colMetas, colMeta{name: f.Name, segs: segs})
			}
		}
		resolved[i] = fields
	}
	sort.Slice(colMetas, func(i, j int) bool {
		return colMetas[i].name < colMetas[j].name
	})

	columns := make([]string, len(colMetas))
	colSegs := make([][]string, len(colMetas))
	for i, m := range colMetas {
		columns[i] = m.name
		colSegs[i] = m.segs
	}

	rows := make([][]ir.Expr, len(resolved))
	for i, fields := range resolved {
		row := make([]ir.Expr, len(columns))
		for j, name := range columns {
			row[j] = fields[name]
		}
		rows[i] = row
	}

	out := &ir.InsertStmt{
		Table:          st.Table,
		TableSegments:  tblSegs,
		Columns:        columns,
		ColumnSegments: colSegs,
		Rows:           rows,
	}
	if err := lowerInsertConflict(st, s, tableCols, out); err != nil {
		return nil, err
	}
	ret, err := lowerReturning(st.Returning, tableCols, provider, env, inlineCount)
	if err != nil {
		return nil, err
	}
	out.Returning = ret
	return out, nil
}

// lowerInsertConflict resolves an insert's optional `on conflict` clause into
// out.Conflict.
func lowerInsertConflict(
	st *syntax.InsertStmt,
	s *scope,
	tableCols []ir.Column,
	out *ir.InsertStmt,
) error {
	if st.Conflict == nil {
		return nil
	}
	targets := make([][]string, 0, len(st.Conflict.Targets))
	for _, segs := range st.Conflict.Targets {
		targets = append(targets, identsToStrings(segs))
	}

	if err := validateConflictTargets(targets, tableCols, st.Table, s.provider); err != nil {
		return err
	}
	clause := &ir.ConflictClause{
		Targets: targets,
	}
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
			clause.Filter = where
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

// lowerConflictAssignments resolves the `do update { … }` body.
func (s *scope) lowerConflictAssignments(
	assignments []syntax.Assignment,
	tableCols []ir.Column,
	tableName string,
) ([]ir.Assignment, error) {
	s.columns = tableCols
	s.source = tableName
	s.excludedCols = tableCols
	out := make([]ir.Assignment, 0, len(assignments))
	for _, a := range assignments {
		segs := identsToStrings(a.Segments)
		if len(segs) == 0 && a.Name != "" {
			segs = []string{a.Name}
		}
		var targetCol *ir.Column
		if tableCols != nil {
			var err error
			targetCol, err = validateInsertFieldSegments(segs, a.Name, a.Value, tableCols, tableName, s.provider)
			if err != nil {
				return nil, err
			}
		}
		v, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, err
		}
		if targetCol != nil {
			v, err = s.coerceAndCheckTargetType(
				v,
				targetCol.Type,
				targetCol.TypeName,
				targetCol.EnumID,
				"column "+a.Name,
			)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, ir.Assignment{Name: a.Name, Segments: segs, Value: v})
	}
	return out, nil
}

// lowerConflictWhere resolves the optional `filter` guard on a `do update`
// clause.
func (s *scope) lowerConflictWhere(
	where syntax.Expr,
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
	if t := ir.ExprType(resolved); t != ir.TypeBool && t != ir.TypeUnknown && t != ir.TypeNull {
		return nil, fmt.Errorf(
			"%w: on conflict filter must be boolean, got %s",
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

// validateConflictTargets validates single or composite `on conflict` targets
// against table columns and SchemaProvider.UniqueConstraints.
func validateConflictTargets(
	targets [][]string,
	tableCols []ir.Column,
	tableName string,
	provider SchemaProvider,
) error {
	if len(targets) == 0 {
		return nil
	}

	targetKeys := make([]string, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for i, segs := range targets {
		key := strings.ToLower(joinStrings(segs))
		if _, dup := seen[key]; dup {
			return fmt.Errorf("%w: duplicate conflict target column %q", ErrDuplicateName, joinStrings(segs))
		}
		seen[key] = struct{}{}
		targetKeys[i] = key
		if tableCols != nil {
			if _, err := resolveInColumnsSegments(tableCols, segs, joinStrings(segs), 0, false, provider); err != nil {
				return fmt.Errorf(
					"%w: conflict target %q not found in table %q",
					ErrColumnNotFound,
					joinStrings(segs),
					tableName,
				)
			}
		}
	}

	if provider != nil {
		if constraints, ok := provider.UniqueConstraints(tableName); ok {
			for _, uc := range constraints {
				if constraintSetMatches(uc, targetKeys) {
					return nil
				}
			}
			if len(targets) == 1 {
				return fmt.Errorf(
					"%w: conflict target %q is not a primary key or unique index of table %q",
					ErrUnimplemented, joinStrings(targets[0]), tableName,
				)
			}
			return fmt.Errorf(
				"%w: composite conflict target %v does not match any unique constraint of table %q",
				ErrInvalidArgument, targetKeys, tableName,
			)
		}
	}

	if tableCols == nil {
		return nil
	}

	if len(targets) == 1 {
		targetSegs := targets[0]
		targetDisp := joinStrings(targetSegs)
		for idx := range tableCols {
			if segmentsEqualFold(effectiveSegments(tableCols[idx]), targetSegs) {
				if !tableCols[idx].PrimaryKey && !tableCols[idx].Unique {
					return fmt.Errorf(
						"%w: conflict target %q is not a primary key or unique index of table %q",
						ErrUnimplemented, targetDisp, tableName,
					)
				}
				return nil
			}
		}
		return fmt.Errorf("%w: conflict target %q not found in table %q", ErrColumnNotFound, targetDisp, tableName)
	}

	// Fallback when SchemaProvider doesn't populate UniqueConstraints: match
	// composite primary key columns.
	var pkColsSegs [][]string
	for idx := range tableCols {
		if tableCols[idx].PrimaryKey {
			pkColsSegs = append(pkColsSegs, effectiveSegments(tableCols[idx]))
		}
	}
	if len(pkColsSegs) > 1 && constraintSegmentSetMatches(pkColsSegs, targets) {
		return nil
	}
	return fmt.Errorf(
		"%w: composite conflict target %v does not match any unique constraint of table %q",
		ErrInvalidArgument, targetKeys, tableName,
	)
}

func constraintSegmentSetMatches(constraintSegs, targetSegs [][]string) bool {
	if len(constraintSegs) != len(targetSegs) {
		return false
	}
	used := make([]bool, len(targetSegs))
	for _, cs := range constraintSegs {
		matched := false
		for j, ts := range targetSegs {
			if !used[j] && segmentsEqualFold(cs, ts) {
				used[j] = true
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func constraintSetMatches(constraint, targetKeys []string) bool {
	if len(constraint) != len(targetKeys) {
		return false
	}
	set := make(map[string]struct{}, len(constraint))
	for _, c := range constraint {
		set[strings.ToLower(c)] = struct{}{}
	}
	if len(set) != len(targetKeys) {
		return false
	}
	for _, k := range targetKeys {
		if _, ok := set[k]; !ok {
			return false
		}
	}
	return true
}

// validateInsertFieldSegments validates an insert field path against tableCols
// using discrete segments, returning the resolved leaf column if found.
func validateInsertFieldSegments(
	segs []string,
	displayName string,
	expr syntax.Expr,
	tableCols []ir.Column,
	tableName string,
	provider SchemaProvider,
) (*ir.Column, error) {
	if len(segs) == 0 {
		segs = []string{displayName}
	}
	// Exact 1-segment or column-segment match first (e.g. quoted `a.b`).
	if idx, col, err := lookupColumnSegments(tableCols, segs); err != nil {
		return nil, err
	} else if idx >= 0 {
		if tup, ok := expr.(*syntax.TupleExpr); ok {
			if len(col.Fields) == 0 && col.TypeName != "" && provider != nil {
				if fields, ok := provider.Composite(col.TypeName); ok {
					col.Fields = fields
				}
			}
			if len(col.Fields) > 0 {
				for _, tf := range tup.Fields {
					leafFound := false
					for idx := range col.Fields {
						if strings.EqualFold(col.Fields[idx].Name, tf.Name) {
							leafFound = true
							break
						}
					}
					if !leafFound {
						return nil, fmt.Errorf(
							"%w: field %q not found in composite column %q",
							ErrUnknownField, tf.Name, col.Name,
						)
					}
				}
			}
		}
		return &col, nil
	}

	if len(segs) > 1 {
		parentName := segs[0]
		var parentCol *ir.Column
		for idx := range tableCols {
			if strings.EqualFold(tableCols[idx].Name, parentName) {
				c := tableCols[idx]
				parentCol = &c
				break
			}
		}
		if parentCol == nil {
			return nil, fmt.Errorf("%w: column %q in table %q", ErrColumnNotFound, parentName, tableName)
		}
		curr := *parentCol
		for _, part := range segs[1:] {
			if len(curr.Fields) == 0 && curr.TypeName != "" && provider != nil {
				if fields, ok := provider.Composite(curr.TypeName); ok {
					curr.Fields = fields
				}
			}
			if len(curr.Fields) == 0 {
				return nil, fmt.Errorf("%w: column %q is not composite", ErrUnknownField, curr.Name)
			}
			var found *ir.Column
			for idx := range curr.Fields {
				if strings.EqualFold(curr.Fields[idx].Name, part) {
					c := curr.Fields[idx]
					found = &c
					break
				}
			}
			if found == nil {
				return nil, fmt.Errorf(
					"%w: field %q not found in composite %q",
					ErrUnknownField, part, curr.Name,
				)
			}
			curr = *found
		}
		return &curr, nil
	}

	return nil, fmt.Errorf("%w: column %q in table %q", ErrColumnNotFound, displayName, tableName)
}

func lowerUpdate(
	st *syntax.UpdateStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
) (ir.Statement, error) {
	p, err := resolvePipelineWithCount(&st.Source, provider, env, inlineCount)
	if err != nil {
		return nil, err
	}
	sc := &scope{provider: provider, env: env, columns: p.Columns, inlineCount: inlineCount}
	assigns := make([]ir.Assignment, len(st.Assignments))
	for i, a := range st.Assignments {
		segs := identsToStrings(a.Segments)
		if len(segs) == 0 && a.Name != "" {
			segs = []string{a.Name}
		}
		targetCol, err := resolveTargetColumnIfPresent(segs, a.Value, p.Columns, provider)
		if err != nil {
			return nil, err
		}
		v, err := sc.resolveExpr(a.Value)
		if err != nil {
			return nil, err
		}
		if targetCol != nil {
			v, err = sc.coerceAndCheckTargetType(
				v,
				targetCol.Type,
				targetCol.TypeName,
				targetCol.EnumID,
				"column "+a.Name,
			)
			if err != nil {
				return nil, err
			}
		}
		assigns[i] = ir.Assignment{Name: a.Name, Segments: segs, Value: v}
	}
	ret, err := lowerReturning(st.Returning, p.Columns, provider, env, inlineCount)
	if err != nil {
		return nil, err
	}
	return &ir.UpdateStmt{Pipeline: p, Assignments: assigns, Returning: ret}, nil
}

func resolveTargetColumnIfPresent(
	segs []string,
	expr syntax.Expr,
	cols []ir.Column,
	provider SchemaProvider,
) (*ir.Column, error) {
	if len(cols) == 0 || len(segs) == 0 {
		return nil, nil
	}
	if idx, _, err := lookupColumnSegments(cols, segs); err != nil {
		return nil, err
	} else if idx >= 0 {
		return validateInsertFieldSegments(segs, joinStrings(segs), expr, cols, "", provider)
	}
	if len(segs) > 1 && hasColumn(cols, segs[0]) {
		return validateInsertFieldSegments(segs, joinStrings(segs), expr, cols, "", provider)
	}
	return nil, nil
}

func lowerDelete(
	st *syntax.DeleteStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
) (ir.Statement, error) {
	p, err := resolvePipelineWithCount(&st.Source, provider, env, inlineCount)
	if err != nil {
		return nil, err
	}
	ret, err := lowerReturning(st.Returning, p.Columns, provider, env, inlineCount)
	if err != nil {
		return nil, err
	}
	return &ir.DeleteStmt{Pipeline: p, Returning: ret}, nil
}

// isSchemaNotFoundErr reports whether a SchemaProvider.Schema error is a
// missing-table error rather than an underlying I/O or catalog failure.
func isSchemaNotFoundErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "not found")
}

func checkColumnFromDef(col ir.ColumnDef, t ir.Type, provider SchemaProvider) ir.Column {
	var fields []ir.Column
	enumID := 0
	if t == ir.TypeUnknown && col.TypeName != "" && provider != nil {
		if et, ok := provider.Enum(col.TypeName); ok {
			t = ir.TypeEnum
			enumID = et.ID
		} else if flds, ok := provider.Composite(col.TypeName); ok {
			t = ir.TypeComposite
			fields = flds
		}
	}
	return ir.Column{
		Name:     col.Name,
		Segments: []string{col.Name},
		Type:     t,
		TypeName: col.TypeName,
		EnumID:   enumID,
		Fields:   fields,
	}
}

// ResolveDefaultExpr resolves and coerces a standalone column default expression
// against the given target type (or typeName via provider for enums/composites).
func ResolveDefaultExpr(
	e syntax.Expr,
	targetType ir.Type,
	typeName string,
	provider SchemaProvider,
) (ir.Expr, error) {
	return resolveDefaultExpr(e, targetType, typeName, "default expression", provider)
}

func resolveDefaultExpr(
	e syntax.Expr,
	targetType ir.Type,
	typeName, targetLabel string,
	provider SchemaProvider,
) (ir.Expr, error) {
	sc := &scope{provider: provider}
	def, err := sc.resolveExpr(e)
	if err != nil {
		return nil, err
	}
	resolvedTyp := targetType
	if resolvedTyp == ir.TypeUnknown && typeName != "" {
		resolvedTyp = resolveTypeName(&syntax.NamedType{Name: typeName})
	}
	resolvedEnumID := 0
	if typeName != "" && provider != nil {
		if et, isEnum := provider.Enum(typeName); isEnum {
			resolvedTyp = ir.TypeEnum
			resolvedEnumID = et.ID
		} else if _, isComp := provider.Composite(typeName); isComp {
			resolvedTyp = ir.TypeComposite
		}
	}
	return sc.coerceAndCheckTargetType(def, resolvedTyp, typeName, resolvedEnumID, targetLabel)
}

// ResolveTableExpr resolves a standalone expression in the scope of a table's columns.
func ResolveTableExpr(
	e syntax.Expr,
	tableName string,
	cols []ir.Column,
	provider SchemaProvider,
) (ir.Expr, error) {
	if isWindowCall(e) {
		return nil, fmt.Errorf("%w: expression cannot contain aggregates or window functions", ErrInvalidArgument)
	}
	enriched := enrichColumns(cols, provider)
	sc := &scope{
		provider:   provider,
		columns:    enriched,
		source:     tableName,
		sourceCols: enriched,
	}
	return sc.resolveExpr(e)
}

func validateColumnCheck(col syntax.ColumnDef, checkCols []ir.Column, provider SchemaProvider) (string, error) {
	if col.Check == nil {
		return "", nil
	}
	checkScope := &scope{provider: provider, columns: checkCols}
	resolved, err := checkScope.resolveExpr(col.Check)
	if err != nil {
		return "", fmt.Errorf(
			"%w: check constraint on column %q: %w",
			ErrInvalidArgument, col.Name, err,
		)
	}
	if t := ir.ExprType(resolved); t != ir.TypeBool && t != ir.TypeUnknown && t != ir.TypeNull {
		return "", fmt.Errorf(
			"%w: check constraint on column %q must be boolean, got %s",
			ErrInvalidArgument, col.Name, t,
		)
	}
	if err := validatePureExpr(resolved, "check constraint"); err != nil {
		return "", fmt.Errorf(
			"%w: check constraint on column %q: %w",
			ErrInvalidArgument, col.Name, err,
		)
	}
	return ir.FormatExpr(resolved)
}

func (s *scope) coerceAndCheckTargetType(
	val ir.Expr,
	targetType ir.Type,
	targetTypeName string,
	targetEnumID int,
	targetLabel string,
) (ir.Expr, error) {
	if targetType == ir.TypeUnknown {
		return val, nil
	}
	if coerced, ok, err := s.coerceOperandTo(val, targetType, targetTypeName, targetEnumID); err != nil {
		return nil, err
	} else if ok {
		val = coerced
	}
	vt, vName, vEnumID := exprTypeIdentity(val)
	if targetType == ir.TypeComposite && vt == ir.TypeTuple {
		return val, nil
	}
	if !sameTypeFamily(vt, targetType) ||
		!sameTypeIdentity(vt, vName, vEnumID, targetType, targetTypeName, targetEnumID, s.provider) {
		return nil, fmt.Errorf(
			"%w: %s expects %s, got %s",
			ErrTypeMismatch, targetLabel, targetType, vt,
		)
	}
	return val, nil
}

// lowerReturning resolves a DML statement's `returning` projection against the
// affected row's columns.
func lowerReturning(
	assigns []syntax.Assignment,
	cols []ir.Column,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
) ([]ir.Assignment, error) {
	if len(assigns) == 0 {
		return nil, nil
	}
	s := &scope{provider: provider, env: env, columns: cols, inlineCount: inlineCount}
	out := make([]ir.Assignment, len(assigns))
	for i, a := range assigns {
		e, err := s.resolveExpr(a.Value)
		if err != nil {
			return nil, err
		}
		name := a.Name
		var segs []string
		if name == "" {
			name, err = s.inferName(a.Value)
			if err != nil {
				return nil, err
			}
			segs = s.inferSegments(a.Value, name)
		} else {
			segs = identsToStrings(a.Segments)
			if len(segs) == 0 {
				segs = []string{name}
			}
		}
		out[i] = ir.Assignment{Name: name, Segments: segs, Value: e}
	}
	return out, nil
}
