package stmt

import (
	"context"
	"errors"
	"io"
	"maps"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

func (e *DMLExecutor) executeUpdate(ctx context.Context, stmt *prql.UpdateStmt, params ...any) (int64, error) {
	p := stmt.Pipeline
	view, err := e.Provider.GetTable(p.Source)
	if err != nil {
		return 0, err
	}

	checks, err := compileChecks(view, e.Catalog)
	if err != nil {
		return 0, err
	}

	schema := view.Schema()
	metas := view.ColumnMeta()
	targets, err := resolveConflictTargets(schema, metas, stmt.Assignments)
	if err != nil {
		return 0, err
	}

	evalCtx := &exec.EvalContext{Params: params}
	ret := newReturning(stmt.Returning, params)
	defer ret.publish(e)

	hasChildFK := e.Catalog != nil && e.Catalog.TableHasForeignKeys(p.Source)
	hasParentFK := e.Catalog != nil && e.Catalog.HasIncomingForeignKeys(p.Source)
	needOldRows := hasParentFK
	needResulting := len(checks) > 0 || ret != nil || hasChildFK || hasParentFK

	var plan tupleSource
	fastSrc, fastOK, err := tryIndexedDMLSource(ctx, view, p, params, func(keyColIdx, width int) []bool {
		if needResulting || needOldRows {
			return nil
		}
		proj := make([]bool, width)
		proj[keyColIdx] = true
		for _, target := range targets {
			if !markExprColumnRefs(target.value, proj) {
				return nil
			}
		}
		return proj
	})
	if err != nil {
		return 0, err
	}
	if fastOK {
		plan = fastSrc
	} else {
		built, berr := exec.BuildPlan(p, e.Provider, params)
		if berr != nil {
			return 0, berr
		}
		if ierr := built.Init(ctx); ierr != nil {
			return 0, ierr
		}
		plan = built
	}
	defer func() { _ = plan.Close() }()

	var cellUpdates []table.CellUpdate
	var oldRows [][]any
	var newRows [][]any
	var updated int64

	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return 0, err
		}

		if tup.RowID.IsZero() {
			continue
		}

		evalCtx.Tuple = tup
		var resulting []any
		if needResulting {
			resulting = make([]any, len(schema))
			copy(resulting, tup.Values)
		}
		for _, target := range targets {
			newVal, err := exec.Eval(target.value, evalCtx)
			if err != nil {
				return 0, err
			}
			convertedVal, err := ValidateAndConvertUpdateValue(target.meta, newVal)
			if err != nil {
				return 0, err
			}
			if needResulting {
				resulting[target.colIdx] = mergeCompositeForUpdate(resulting[target.colIdx], convertedVal)
			}
			cellUpdates = append(
				cellUpdates,
				table.CellUpdate{RowID: tup.RowID, ColIdx: target.colIdx, NewVal: convertedVal},
			)
		}
		if len(checks) > 0 {
			if err := evalChecks(checks, resulting, params); err != nil {
				return 0, err
			}
		}
		if needOldRows {
			oldRows = append(oldRows, append([]any(nil), tup.Values...))
		}
		if needResulting {
			newRows = append(newRows, resulting)
			if err := ret.add(resulting); err != nil {
				return 0, err
			}
		}
		updated++
	}

	if hasChildFK {
		if err := e.validateChildForeignKeys(p.Source, newRows, nil); err != nil {
			return 0, err
		}
	}
	if hasParentFK {
		if err := e.validateParentForeignKeysOnUpdate(view, p.Source, oldRows, newRows); err != nil {
			return 0, err
		}
	}
	if _, _, err := view.UpdateRows(cellUpdates, e.Catalog); err != nil {
		return 0, err
	}
	return updated, nil
}

// mergeCompositeForUpdate overlays a partial composite update onto an existing
// composite record so CHECK constraints and RETURNING see the merged fields.
func mergeCompositeForUpdate(existing, updated any) any {
	patch, ok := updated.(*composite.Record)
	if !ok || patch == nil {
		return updated
	}
	base, ok := existing.(*composite.Record)
	if !ok || base == nil {
		return updated
	}
	merged := &composite.Record{
		TypeID:     base.TypeID,
		Fields:     make(map[catalog.FieldID]any, len(base.Fields)+len(patch.Fields)),
		FieldNames: make(map[string]catalog.FieldID, len(base.FieldNames)+len(patch.FieldNames)),
	}
	maps.Copy(merged.Fields, base.Fields)
	maps.Copy(merged.FieldNames, base.FieldNames)
	maps.Copy(merged.Fields, patch.Fields)
	maps.Copy(merged.FieldNames, patch.FieldNames)
	return merged
}
