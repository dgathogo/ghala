package catalog

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/page"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
)

func (b *Builder) validateForeignKeys(cat *Catalog) error {
	for _, t := range cat.Tables() {
		for i := range t.ForeignKeys {
			if err := validateForeignKeyDef(cat, t, &t.ForeignKeys[i], true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Builder) buildIndexes(cat *Catalog) error {
	for _, rawIdx := range b.indexes {
		if err := checkValidObjectName(rawIdx.Name); err != nil {
			return err
		}
		nameKey := strings.ToLower(rawIdx.Name)
		if _, dup := cat.indexes[nameKey]; dup {
			return fmt.Errorf("%w: duplicate index %q", ErrAlreadyExists, rawIdx.Name)
		}
		if _, dup := cat.textIndexes[nameKey]; dup {
			return fmt.Errorf("%w: index %q collides with text index", ErrAlreadyExists, rawIdx.Name)
		}
		tbl, ok := cat.Table(rawIdx.TableName)
		if !ok {
			return fmt.Errorf("%w: index %q references unknown table %q",
				ErrInvalidSchema, rawIdx.Name, rawIdx.TableName)
		}
		if rawIdx.RootPageID == page.SuperblockPageID {
			return fmt.Errorf("%w: index %q requires non-zero RootPageID", ErrInvalidSchema, rawIdx.Name)
		}
		if len(rawIdx.Keys) == 0 || len(rawIdx.Keys) > prql.MaxIndexKeys {
			return fmt.Errorf("%w: index %q key count %d", ErrInvalidSchema, rawIdx.Name, len(rawIdx.Keys))
		}
		if len(rawIdx.Include) > prql.MaxColumns {
			return fmt.Errorf("%w: too many include columns on index %q", ErrInvalidSchema, rawIdx.Name)
		}
		idx := rawIdx.clone()
		idx.TableName = tbl.Name
		if err := resolveIndexKeys(cat, tbl, idx.Name, idx.Keys); err != nil {
			return err
		}
		seenInc := make(map[string]struct{}, len(idx.Include))
		for i, inc := range idx.Include {
			col, _, ok := tbl.Column(inc)
			if !ok {
				return fmt.Errorf("%w: index %q include column %q not found in %q",
					ErrInvalidSchema, idx.Name, inc, tbl.Name)
			}
			ik := strings.ToLower(col.Name)
			if _, dup := seenInc[ik]; dup {
				return fmt.Errorf("%w: duplicate include column %q on index %q",
					ErrInvalidSchema, inc, idx.Name)
			}
			seenInc[ik] = struct{}{}
			idx.Include[i] = col.Name
		}
		tbl.Indexes = append(tbl.Indexes, idx)
		cat.indexes[nameKey] = indexLookup{
			idx: &tbl.Indexes[len(tbl.Indexes)-1],
			tbl: tbl,
		}
	}
	return nil
}

func (b *Builder) buildTextIndexes(cat *Catalog) error {
	for _, rawIdx := range b.textIndexes {
		if err := checkValidObjectName(rawIdx.Name); err != nil {
			return err
		}
		nameKey := strings.ToLower(rawIdx.Name)
		if _, dup := cat.textIndexes[nameKey]; dup {
			return fmt.Errorf("%w: duplicate text index %q", ErrAlreadyExists, rawIdx.Name)
		}
		if _, dup := cat.indexes[nameKey]; dup {
			return fmt.Errorf("%w: text index %q collides with index", ErrAlreadyExists, rawIdx.Name)
		}
		tbl, ok := cat.Table(rawIdx.TableName)
		if !ok {
			return fmt.Errorf("%w: text index %q references unknown table %q",
				ErrInvalidSchema, rawIdx.Name, rawIdx.TableName)
		}
		if len(rawIdx.Columns) == 0 {
			return fmt.Errorf("%w: text index %q requires at least one column", ErrInvalidSchema, rawIdx.Name)
		}
		tidx := rawIdx.clone()
		tidx.TableName = tbl.Name
		if tidx.Tokenizer == "" {
			tidx.Tokenizer = "words"
		}
		if tidx.Tokenizer != "words" && tidx.Tokenizer != "trigram" {
			return fmt.Errorf("%w: invalid tokenizer %q on text index %q",
				ErrInvalidSchema, tidx.Tokenizer, tidx.Name)
		}
		for i, colName := range tidx.Columns {
			col, _, ok := tbl.Column(colName)
			if !ok {
				return fmt.Errorf("%w: text index %q column %q not found in %q",
					ErrInvalidSchema, tidx.Name, colName, tbl.Name)
			}
			if col.Type != ir.TypeText {
				return fmt.Errorf("%w: text index %q column %q has type %s, want text",
					ErrInvalidSchema, tidx.Name, colName, col.Type)
			}
			tidx.Columns[i] = col.Name
		}
		tbl.TextIndexes = append(tbl.TextIndexes, tidx)
		cat.textIndexes[nameKey] = textIndexLookup{
			idx: &tbl.TextIndexes[len(tbl.TextIndexes)-1],
			tbl: tbl,
		}
	}
	return nil
}

func resolveIndexKeys(cat *Catalog, tbl *TableDef, idxName string, keys []IndexKeyDef) error {
	for i := range keys {
		k := &keys[i]
		if k.Expr != nil || k.ExprText != "" {
			if k.Expr != nil {
				if err := validateExprPurity(k.Expr, true, false); err != nil {
					return fmt.Errorf("%w: index %q expression key: %w", ErrInvalidSchema, idxName, err)
				}
				if k.ExprText == "" {
					exprText, err := ir.FormatExpr(k.Expr)
					if err != nil {
						return fmt.Errorf("%w: index %q expression key: %w", ErrInvalidSchema, idxName, err)
					}
					k.ExprText = exprText
				}
			} else {
				expr, normText, err := compileIndexKeyExpr(cat, tbl, k.ExprText)
				if err != nil {
					return fmt.Errorf("%w: index %q key %q: %w", ErrInvalidSchema, idxName, k.ExprText, err)
				}
				k.Expr = expr
				k.ExprText = normText
			}
			if err := validateExprPurity(k.Expr, true, false); err != nil {
				return fmt.Errorf("%w: index %q expression key: %w", ErrInvalidSchema, idxName, err)
			}
			typ := ir.ExprType(k.Expr)
			if typ != ir.TypeUnknown {
				recType, ok := prqlTypeToRecordType(typ)
				if !ok || !recType.KeyOrderable() {
					return fmt.Errorf("%w: index %q expression key returns non-orderable type %s",
						ErrInvalidSchema, idxName, typ)
				}
			}
			continue
		}
		segs, err := validateIndexColumnPath(cat, tbl, k.ColumnName, k.Segments)
		if err != nil {
			return fmt.Errorf("%w: index %q: %w", ErrInvalidSchema, idxName, err)
		}
		k.Segments = segs
		if k.ColumnName == "" {
			k.ColumnName = strings.Join(segs, ".")
		}
	}
	return nil
}

// ResolveCompositePath traverses path starting from startType/startTypeName,
// returning the leaf PRQL type, leaf type name, and canonicalized path segments.
func (c *Catalog) ResolveCompositePath(
	startType ir.Type,
	startTypeName string,
	path []string,
) (ir.Type, string, []string, error) {
	if c == nil && len(path) > 0 {
		return ir.TypeUnknown, "", nil, errors.New("catalog is nil")
	}
	curType := startType
	curTypeName := startTypeName
	canonical := slices.Clone(path)
	for i, seg := range canonical {
		if curType != ir.TypeComposite || curTypeName == "" {
			return ir.TypeUnknown, "", nil, fmt.Errorf("cannot traverse field %q on non-composite %s", seg, curType)
		}
		comp, ok := c.Type(curTypeName)
		if !ok {
			return ir.TypeUnknown, "", nil, fmt.Errorf("unknown composite type %q", curTypeName)
		}
		found := false
		for _, f := range comp.Fields {
			if strings.EqualFold(f.Name, seg) {
				canonical[i] = f.Name
				curType = f.Type
				curTypeName = f.TypeName
				found = true
				break
			}
		}
		if !found {
			return ir.TypeUnknown, "", nil, fmt.Errorf("field %q not found in composite type %q", seg, comp.Name)
		}
	}
	return curType, curTypeName, canonical, nil
}

func validateIndexColumnPath(cat *Catalog, tbl *TableDef, colName string, segs []string) ([]string, error) {
	resolvedSegs := slices.Clone(segs)
	if len(resolvedSegs) == 0 {
		if colName == "" {
			return nil, fmt.Errorf("empty index key column on %q", tbl.Name)
		}
		if _, _, ok := tbl.Column(colName); ok {
			resolvedSegs = []string{colName}
		} else if strings.Contains(colName, ".") {
			resolvedSegs = strings.Split(colName, ".")
		} else {
			resolvedSegs = []string{colName}
		}
	}
	col, _, ok := tbl.Column(resolvedSegs[0])
	if !ok {
		return nil, fmt.Errorf("index column %q not found in %q", resolvedSegs[0], tbl.Name)
	}
	resolvedSegs[0] = col.Name
	curType, _, tail, err := cat.ResolveCompositePath(col.Type, col.TypeName, resolvedSegs[1:])
	if err != nil {
		return nil, err
	}
	copy(resolvedSegs[1:], tail)
	recType, ok := prqlTypeToRecordType(curType)
	if !ok || !recType.KeyOrderable() {
		return nil, fmt.Errorf("column %q of type %s cannot be indexed in a B+Tree",
			strings.Join(resolvedSegs, "."), curType)
	}
	return resolvedSegs, nil
}

func compileIndexKeyExpr(cat *Catalog, tbl *TableDef, exprText string) (ir.Expr, string, error) {
	expr, err := prql.CompileTableExpr(exprText, tbl.Name, cat.TablePRQLColumns(tbl), cat)
	if err != nil {
		return nil, "", fmt.Errorf("compile expression key: %w", err)
	}
	normText, err := ir.FormatExpr(expr)
	if err != nil {
		return nil, "", fmt.Errorf("format expression key: %w", err)
	}
	return expr, normText, nil
}

func validatePKBackingIndexes(cat *Catalog) error {
	for _, tbl := range cat.Tables() {
		needPKBacking := !tbl.ClusteredPK && len(tbl.PKColumns) > 0
		pkBackingCount := 0
		for _, idx := range tbl.Indexes {
			if !idx.IsPKBacking {
				continue
			}
			if !needPKBacking {
				return fmt.Errorf("%w: unexpected PK backing index %q on table %q",
					ErrInvalidSchema, idx.Name, tbl.Name)
			}
			if !idx.Unique || !pkKeysMatch(idx.Keys, tbl.PKColumns) {
				return fmt.Errorf("%w: PK backing index %q does not match PK columns on %q",
					ErrInvalidSchema, idx.Name, tbl.Name)
			}
			pkBackingCount++
		}
		if needPKBacking && pkBackingCount != 1 {
			return fmt.Errorf("%w: non-clustered PK table %q requires 1 PK backing unique index, got %d",
				ErrInvalidSchema, tbl.Name, pkBackingCount)
		}
	}
	return nil
}

func pkKeysMatch(keys []IndexKeyDef, pkCols []string) bool {
	if len(keys) != len(pkCols) {
		return false
	}
	for i, k := range keys {
		if k.Expr != nil || k.ExprText != "" {
			return false
		}
		name := k.ColumnName
		if len(k.Segments) == 1 {
			name = k.Segments[0]
		} else if len(k.Segments) > 1 {
			return false
		}
		if !strings.EqualFold(name, pkCols[i]) {
			return false
		}
	}
	return true
}

func (b *Builder) buildViews(cat *Catalog) error {
	pending := make([]ViewDef, 0, len(b.views))
	seen := make(map[string]struct{}, len(b.views))
	for _, v := range b.views {
		if err := checkValidObjectName(v.Name); err != nil {
			return err
		}
		key := strings.ToLower(v.Name)
		if _, isTbl := cat.tables[key]; isTbl {
			return fmt.Errorf("%w: view %q collides with table", ErrAlreadyExists, v.Name)
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("%w: duplicate view %q", ErrAlreadyExists, v.Name)
		}
		seen[key] = struct{}{}
		pending = append(pending, *v.clone())
	}

	var lastErr error
	for len(pending) > 0 {
		progressed := false
		var nextPending []ViewDef
		for _, v := range pending {
			p, err := prql.CompilePipeline(v.CanonicalQuery, cat)
			if err != nil {
				lastErr = err
				nextPending = append(nextPending, v)
				continue
			}
			if p.Explain {
				return fmt.Errorf("%w: view %q requires a non-explain pipeline", ErrInvalidSchema, v.Name)
			}
			canonQuery, err := ir.FormatPipeline(p)
			if err != nil {
				return fmt.Errorf("%w: view %q format pipeline: %w", ErrInvalidSchema, v.Name, err)
			}
			cv := &ir.CreateViewStmt{
				Name:           v.Name,
				Pipeline:       p,
				CanonicalQuery: canonQuery,
			}
			canonDDL, err := ir.FormatCanonicalDDL(cv)
			if err != nil {
				return fmt.Errorf("%w: view %q format: %w", ErrInvalidSchema, v.Name, err)
			}
			refs := collectPipelineRefs(p)
			viewDef := &ViewDef{
				Name:              v.Name,
				CanonicalQuery:    canonQuery,
				Columns:           clonePRQLColumns(p.Columns),
				ReferencedObjects: refs,
				canonicalDDL:      canonDDL,
			}
			key := strings.ToLower(viewDef.Name)
			cat.views[key] = viewDef
			cat.viewOrder = append(cat.viewOrder, key)
			progressed = true
		}
		if !progressed {
			return fmt.Errorf("%w: view %q failed resolution: %w", ErrInvalidSchema, pending[0].Name, lastErr)
		}
		pending = nextPending
	}
	return nil
}

func collectPipelineRefs(p *ir.Pipeline) []string {
	var refs []string
	seen := make(map[string]struct{})
	add := func(name string) {
		if name == "" {
			return
		}
		k := strings.ToLower(name)
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		refs = append(refs, name)
	}
	var walk func(*ir.Pipeline)
	walk = func(pl *ir.Pipeline) {
		if pl == nil {
			return
		}
		add(pl.Source)
		if pl.Subquery != nil {
			walk(pl.Subquery)
		}
		for _, tr := range pl.Transforms {
			switch x := tr.(type) {
			case *ir.Join:
				if x.Relation != nil {
					walk(x.Relation)
				} else {
					add(x.Table)
				}
			case *ir.SetOp:
				walk(x.Relation)
			}
		}
	}
	walk(p)
	return refs
}
