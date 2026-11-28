package stmt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"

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

	// Validate target column names
	for _, assign := range stmt.Assignments {
		if !columnExists(view.Schema(), assign.Name) {
			return 0, fmt.Errorf("%w: column %q not found in table %q", exec.ErrColumnNotFound, assign.Name, p.Source)
		}
	}

	resolvedAssigns := stmt.Assignments

	plan, err := exec.BuildPlan(p, e.Provider, params)
	if err != nil {
		return 0, err
	}

	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	evalCtx := &exec.EvalContext{Params: params}
	ret := newReturning(stmt.Returning, params)
	defer ret.publish(e)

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
		// resulting mirrors the row after the assignments, so CHECK predicates
		// see the post-update values.
		resulting := make([]any, len(view.Schema()))
		copy(resulting, tup.Values)
		for _, assign := range resolvedAssigns {
			colIdx := -1
			for i, col := range view.Schema() {
				if strings.EqualFold(col, assign.Name) {
					colIdx = i
					break
				}
			}
			if colIdx >= 0 {
				newVal, err := exec.Eval(assign.Value, evalCtx)
				if err != nil {
					return 0, err
				}
				var meta table.ColumnMeta
				if colIdx < len(view.ColumnMeta()) {
					meta = view.ColumnMeta()[colIdx]
				} else {
					meta = table.ColumnMeta{Name: assign.Name, IsNullable: true}
				}
				convertedVal, err := ValidateAndConvertUpdateValue(meta, newVal)
				if err != nil {
					return 0, err
				}
				resulting[colIdx] = mergeCompositeForUpdate(resulting[colIdx], convertedVal)
				cellUpdates = append(
					cellUpdates,
					table.CellUpdate{RowID: tup.RowID, ColIdx: colIdx, NewVal: convertedVal},
				)
			}
		}
		if err := evalChecks(checks, resulting, params); err != nil {
			return 0, err
		}
		oldRows = append(oldRows, append([]any(nil), tup.Values...))
		newRows = append(newRows, resulting)
		if err := ret.add(resulting); err != nil {
			return 0, err
		}
		updated++
	}

	if err := e.validateChildForeignKeys(p.Source, newRows, nil); err != nil {
		return 0, err
	}
	if err := e.validateParentForeignKeysOnUpdate(view, p.Source, oldRows, newRows); err != nil {
		return 0, err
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
