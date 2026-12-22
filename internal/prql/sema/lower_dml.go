package sema

import (
	"fmt"
	"sort"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// segmentPathKey returns a collision-free, case-insensitive canonical key for
// a discrete segment slice (distinguishing single-segment `a.b` from
// composite a.b).
func segmentPathKey(segs []string) string {
	return strings.ToLower(strings.Join(segs, "\x00"))
}

func lowerInsert(
	st *syntax.InsertStmt,
	provider SchemaProvider,
	env *Env,
	inlineCount *int,
	scalarBudget *int,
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

	s := &scope{provider: provider, env: env, inlineCount: inlineCount, scalarBudget: scalarBudget}

	// `from … | insert target`: the pipeline's output columns are the target
	// columns, positionally.
	if st.Source != nil {
		src, err := resolvePipelineCallsWithCount(st.Source.Calls, provider, env, inlineCount, scalarBudget)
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
		ret, err := lowerReturning(st.Returning, tableCols, provider, env, inlineCount, scalarBudget)
		if err != nil {
			return nil, err
		}
		out.Returning = ret
		return out, nil
	}

	type colMeta struct {
		key  string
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
			key := segmentPathKey(segs)
			if _, dup := fields[key]; dup {
				return nil, fmt.Errorf("%w: duplicate column %q in insert row %d", ErrDuplicateName, f.Name, i)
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
			fields[key] = r
			if !seen[key] {
				seen[key] = true
				colMetas = append(colMetas, colMeta{key: key, name: f.Name, segs: segs})
			}
		}
		resolved[i] = fields
	}
	sort.Slice(colMetas, func(i, j int) bool {
		if colMetas[i].name != colMetas[j].name {
			return colMetas[i].name < colMetas[j].name
		}
		return colMetas[i].key < colMetas[j].key
	})

	columns := make([]string, len(colMetas))
	colSegs := make([][]string, len(colMetas))
	for i, m := range colMetas {
		columns[i] = m.name
		colSegs[i] = m.segs
	}

	rows := make([][]ir.Expr, len(resolved))
	for i, fields := range resolved {
		row := make([]ir.Expr, len(colMetas))
		for j, m := range colMetas {
			row[j] = fields[m.key]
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
	ret, err := lowerReturning(st.Returning, tableCols, provider, env, inlineCount, scalarBudget)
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
	s.sourceCols = tableCols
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
	s.sourceCols = tableCols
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
		dupKey := segmentPathKey(segs)
		if _, dup := seen[dupKey]; dup {
			return fmt.Errorf("%w: duplicate conflict target column %q", ErrDuplicateName, joinStrings(segs))
		}
		seen[dupKey] = struct{}{}
		targetKeys[i] = strings.ToLower(joinStrings(segs))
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
		if segProv, ok := provider.(UniqueConstraintSegmentsProvider); ok {
			if constraints, found := segProv.UniqueConstraintSegments(tableName); found {
				for _, uc := range constraints {
					if constraintSegmentSetMatches(uc, targets) {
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
		delete(set, k)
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
				seenFields := make([]bool, len(col.Fields))
				for fi, tf := range tup.Fields {
					targetIdx := -1
					if tf.Name != "" {
						for idx := range col.Fields {
							if strings.EqualFold(col.Fields[idx].Name, tf.Name) {
								targetIdx = idx
								break
							}
						}
						if targetIdx < 0 {
							return nil, fmt.Errorf(
								"%w: field %q not found in composite column %q",
								ErrUnknownField, tf.Name, col.Name,
							)
						}
					} else {
						if fi >= len(col.Fields) {
							return nil, fmt.Errorf(
								"%w: positional field %d out of range for composite column %q",
								ErrInvalidArgument, fi, col.Name,
							)
						}
						targetIdx = fi
					}
					if seenFields[targetIdx] {
						return nil, fmt.Errorf(
							"%w: duplicate field %q in composite column %q",
							ErrDuplicateName, col.Fields[targetIdx].Name, col.Name,
						)
					}
					seenFields[targetIdx] = true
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
	scalarBudget *int,
) (ir.Statement, error) {
	p, err := resolvePipelineWithCount(&st.Source, provider, env, inlineCount, scalarBudget)
	if err != nil {
		return nil, err
	}
	sc := &scope{provider: provider, env: env, columns: p.Columns, inlineCount: inlineCount, scalarBudget: scalarBudget}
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
	ret, err := lowerReturning(st.Returning, p.Columns, provider, env, inlineCount, scalarBudget)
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
	scalarBudget *int,
) (ir.Statement, error) {
	p, err := resolvePipelineWithCount(&st.Source, provider, env, inlineCount, scalarBudget)
	if err != nil {
		return nil, err
	}
	ret, err := lowerReturning(st.Returning, p.Columns, provider, env, inlineCount, scalarBudget)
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
	enriched := enrichColumns(cols, provider)
	sc := &scope{
		provider:   provider,
		columns:    enriched,
		source:     tableName,
		sourceCols: enriched,
	}
	if sc.isWindowCall(e) {
		return nil, fmt.Errorf("%w: expression cannot contain aggregates or window functions", ErrInvalidArgument)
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
	scalarBudget *int,
) ([]ir.Assignment, error) {
	if len(assigns) == 0 {
		return nil, nil
	}
	s := &scope{provider: provider, env: env, columns: cols, inlineCount: inlineCount, scalarBudget: scalarBudget}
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
