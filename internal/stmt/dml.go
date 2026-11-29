package stmt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// DMLExecutor executes insert, update, and delete statements. The executor is
// durability-agnostic: it evaluates and converts rows, then hands them to the
// provider's views. A staged (workspace) provider stages the changes for
// commit-time apply; the caller owns applying them, framing the touched pages
// for WAL replay, and terminating the transaction in the log.
type DMLExecutor struct {
	Provider table.Provider

	// Catalog resolves declared enum values for composite leaf index keys;
	// may be nil (leaf enum keys then fail loudly rather than silently
	// mis-ordering).
	Catalog *catalog.Catalog

	// LastInsertID is the identity value of the last row inserted by the most
	// recent Execute; zero when the statement inserted no identity row. It backs
	// sql.Result.LastInsertId and never carries the physical rowid, so a table
	// with a caller-supplied primary key reports zero.
	LastInsertID int64

	// ReturningColumns and ReturningRows carry the rows projected by a DML
	// statement's `returning` clause, in statement order. They are nil when the
	// statement has no returning clause.
	ReturningColumns []string
	ReturningRows    [][]any
}

// NewDMLExecutor creates a DMLExecutor.
func NewDMLExecutor(provider table.Provider) *DMLExecutor {
	return &DMLExecutor{Provider: provider}
}

// Execute applies a DML statement (insert, update, delete) and returns the number of affected rows.
func (e *DMLExecutor) Execute(stmt prql.Statement, params ...any) (int64, error) {
	return e.ExecuteContext(context.Background(), stmt, params...)
}

// ExecuteContext applies a DML statement (insert, update, delete), honoring ctx
// cancellation during pipeline scans and returning the number of affected rows.
func (e *DMLExecutor) ExecuteContext(ctx context.Context, stmt prql.Statement, params ...any) (int64, error) {
	if err := exec.CheckContext(ctx); err != nil {
		return 0, err
	}
	if stmt == nil {
		return 0, errors.New("cannot execute nil DML statement")
	}
	if e.Provider == nil {
		return 0, errors.New("cannot execute DML without table provider")
	}

	e.ReturningColumns = nil
	e.ReturningRows = nil

	switch s := stmt.(type) {
	case *prql.InsertStmt:
		return e.executeInsert(ctx, s, params...)
	case *prql.UpdateStmt:
		return e.executeUpdate(ctx, s, params...)
	case *prql.DeleteStmt:
		return e.executeDelete(ctx, s, params...)
	default:
		return 0, fmt.Errorf("unsupported DML statement type %T", stmt)
	}
}

type insertTarget struct {
	colIdx    int
	parentIdx int
	fieldID   catalog.FieldID
	meta      table.ColumnMeta
}

func (e *DMLExecutor) executeInsert(ctx context.Context, stmt *prql.InsertStmt, params ...any) (int64, error) {
	view, err := e.Provider.GetTable(stmt.Table)
	if err != nil {
		return 0, err
	}

	checks, err := compileChecks(view, e.Catalog)
	if err != nil {
		return 0, err
	}

	targets := make([]insertTarget, len(stmt.Columns))
	for j, colName := range stmt.Columns {
		// Direct column match first (handles bare columns as well as flattened names).
		colIdx := -1
		for i, col := range view.Schema() {
			if strings.EqualFold(col, colName) {
				colIdx = i
				break
			}
		}
		if colIdx >= 0 {
			var meta table.ColumnMeta
			if colIdx < len(view.ColumnMeta()) {
				meta = view.ColumnMeta()[colIdx]
			}
			targets[j] = insertTarget{
				colIdx:    colIdx,
				parentIdx: -1,
				meta:      meta,
			}
			continue
		}

		if strings.Contains(colName, ".") {
			parts := strings.SplitN(colName, ".", 2)
			parentName := parts[0]
			leafName := parts[1]

			parentIdx := -1
			for i, col := range view.Schema() {
				if strings.EqualFold(col, parentName) {
					parentIdx = i
					break
				}
			}
			if parentIdx == -1 {
				return 0, fmt.Errorf("%w: column %q not found in table %q", exec.ErrColumnNotFound, colName, stmt.Table)
			}

			var meta table.ColumnMeta
			if parentIdx < len(view.ColumnMeta()) {
				meta = view.ColumnMeta()[parentIdx]
			}
			var fid catalog.FieldID
			for _, f := range meta.CompositeFields {
				if strings.EqualFold(f.Name, leafName) {
					fid = f.ID
					break
				}
			}
			if fid == 0 {
				return 0, fmt.Errorf(
					"%w: field %q not found in composite %q",
					prql.ErrUnknownField,
					leafName,
					parentName,
				)
			}
			targets[j] = insertTarget{
				colIdx:    -1,
				parentIdx: parentIdx,
				fieldID:   fid,
				meta:      meta,
			}
			continue
		}

		return 0, fmt.Errorf("%w: column %q not found in table %q", exec.ErrColumnNotFound, colName, stmt.Table)
	}

	schema := view.Schema()
	metas := view.ColumnMeta()
	schemaWidth := len(schema)

	evalCtx := &exec.EvalContext{Params: params}
	ret := newReturning(stmt.Returning, params)
	defer ret.publish(e)
	var newRows [][]any
	if stmt.Conflict == nil && len(stmt.Rows) > 0 {
		newRows = make([][]any, 0, len(stmt.Rows))
	}
	var cellUpdates []table.CellUpdate
	var updated int64
	var uniqueBatch map[string]map[string]int
	var pendingUpdated map[page.RowID][]any
	hasChildFKs := e.Catalog != nil && e.Catalog.TableHasForeignKeys(stmt.Table)
	conflictState := conflictUpdateState{
		hasChildFKs:  hasChildFKs,
		hasReturning: ret != nil,
	}

	conflictTarget := ""
	if stmt.Conflict != nil {
		conflictTarget = stmt.Conflict.Target
		uniqueBatch = make(map[string]map[string]int)
	}

	// The identity column, if any, whose value the last inserted row reports.
	aiIdx := -1
	aiCount := 0
	for i, meta := range metas {
		if meta.IsAutoIncrement {
			if aiCount == 0 {
				aiIdx = i
			}
			aiCount++
		}
	}
	e.LastInsertID = 0
	var aiMax, aiBatchMax int64
	var aiSeeded bool

	// Columns the statement names, so an omitted column can take its default.
	// A composite leaf marks its parent column provided.
	provided := make([]bool, schemaWidth)
	for _, t := range targets {
		if t.parentIdx == -1 {
			provided[t.colIdx] = true
		} else {
			provided[t.parentIdx] = true
		}
	}
	hasDefaults := false
	for i := range schema {
		if i < len(metas) && i < len(provided) && !provided[i] &&
			(metas[i].Default.Kind == catalog.DefaultNow || metas[i].Default.Kind == catalog.DefaultLiteral) {
			hasDefaults = true
			break
		}
	}

	// Primary-key collision detection is indexed once per statement: a bulk
	// insert is O(rows) rather than O(rows²). A single-row insert skips the
	// committed scan and in-batch map and falls back to a direct lookup.
	batchSize := len(stmt.Rows)
	if stmt.Source != nil {
		batchSize = 2 // the source is drained below; assume a batch
	}
	pk, err := newPKIndex(view, batchSize)
	if err != nil {
		return 0, err
	}

	// processRow fills defaults, validates, resolves conflicts, and stages one
	// row. It is shared by the row-literal and pipeline-source paths.
	processRow := func(rowSlice []any) error {
		// Fill any omitted identity column before validation, so the generated
		// value satisfies the primary-key/not-null checks.
		if aiCount == 1 {
			if rowSlice[aiIdx] == nil {
				if !aiSeeded {
					baseMax, berr := e.baseAutoIncrement(view, aiIdx)
					if berr != nil {
						return berr
					}
					aiMax = max(baseMax, aiBatchMax)
					aiSeeded = true
				}
				aiMax++
				rowSlice[aiIdx] = aiMax
			}
		} else if aiIdx >= 0 {
			if err := e.fillAutoIncrement(view, newRows, rowSlice); err != nil {
				return err
			}
		}

		// Fill any remaining omitted column with its declared default.
		if hasDefaults {
			fillDefaults(schema, metas, rowSlice, provided)
		}

		// Enforce schema constraints and type validation if column metadata is configured.
		for i, colName := range schema {
			var meta table.ColumnMeta
			if i < len(metas) {
				meta = metas[i]
			} else {
				meta = table.ColumnMeta{Name: colName, IsNullable: true}
			}
			convertedVal, err := ValidateAndConvertValue(meta, rowSlice[i])
			if err != nil {
				return err
			}
			rowSlice[i] = convertedVal
		}

		// A plain insert only needs the primary-key check (unique indexes are
		// enforced by InsertRows); a conflict clause widens it to the named
		// constraint or, when bare, every uniqueness constraint.
		var conflict *conflict
		var err error
		if stmt.Conflict != nil {
			conflict, err = e.findConflict(view, pk, uniqueBatch, rowSlice, conflictTarget)
		} else {
			conflict, err = pk.find(rowSlice)
		}
		if err != nil {
			return err
		}
		if conflict != nil {
			switch {
			case stmt.Conflict != nil && stmt.Conflict.DoNothing:
				// `on conflict … do nothing` skips the colliding row instead of
				// failing the statement; RowsAffected counts only inserted rows.
				return nil
			case stmt.Conflict != nil && len(stmt.Conflict.Assignments) > 0:
				n, resulting, err := e.applyConflictUpdate(
					view, schema, metas, pk, uniqueBatch, &pendingUpdated, newRows, conflict, rowSlice,
					stmt.Conflict.Assignments, stmt.Conflict.Where, params, checks,
					&conflictState, &cellUpdates,
				)
				if err != nil {
					return err
				}
				updated += n
				if err := ret.add(resulting); err != nil {
					return err
				}
				return nil
			default:
				return conflict.err()
			}
		}

		// No conflict: the proposed row is written as-is, so its CHECK
		// predicates are evaluated on the row about to be inserted.
		if err := evalChecks(checks, rowSlice, params); err != nil {
			return err
		}

		newRows = append(newRows, rowSlice)
		pk.record(rowSlice, len(newRows)-1)
		if stmt.Conflict != nil {
			if err := e.recordUniqueBatch(view, uniqueBatch, rowSlice, len(newRows)-1); err != nil {
				return err
			}
		}
		if err := ret.add(rowSlice); err != nil {
			return err
		}
		if aiIdx >= 0 && aiIdx < len(rowSlice) {
			if n, ok := rowSlice[aiIdx].(int64); ok {
				e.LastInsertID = n
				aiBatchMax = max(aiBatchMax, n)
				if aiSeeded {
					aiMax = max(aiMax, n)
				}
			}
		}
		return nil
	}

	if stmt.Source != nil {
		srcRows, err := e.drainSource(ctx, stmt.Source, params)
		if err != nil {
			return 0, err
		}
		var rowBacking []any
		if len(srcRows) > 0 && schemaWidth > 0 {
			rowBacking = make([]any, len(srcRows)*schemaWidth)
		}
		for i, srcRow := range srcRows {
			var rowSlice []any
			if schemaWidth > 0 {
				off := i * schemaWidth
				rowSlice = rowBacking[off : off+schemaWidth : off+schemaWidth]
			}
			for j, val := range srcRow {
				if j >= len(targets) {
					break
				}
				assignInsertTarget(rowSlice, targets[j], val)
			}
			if err := processRow(rowSlice); err != nil {
				return 0, err
			}
		}
	} else {
		var rowBacking []any
		if len(stmt.Rows) > 0 && schemaWidth > 0 {
			rowBacking = make([]any, len(stmt.Rows)*schemaWidth)
		}
		for i, row := range stmt.Rows {
			var rowSlice []any
			if schemaWidth > 0 {
				off := i * schemaWidth
				rowSlice = rowBacking[off : off+schemaWidth : off+schemaWidth]
			}
			for j, expr := range row {
				if expr == nil {
					continue
				}
				val, err := exec.Eval(expr, evalCtx)
				if err != nil {
					return 0, err
				}
				assignInsertTarget(rowSlice, targets[j], val)
			}
			if err := processRow(rowSlice); err != nil {
				return 0, err
			}
		}
	}

	fkRows := newRows
	if len(pendingUpdated) > 0 {
		fkRows = make([][]any, 0, len(newRows)+len(pendingUpdated))
		fkRows = append(fkRows, newRows...)
		for _, r := range pendingUpdated {
			fkRows = append(fkRows, r)
		}
	}
	if err := e.validateChildForeignKeys(stmt.Table, fkRows, newRows); err != nil {
		return 0, err
	}
	// Apply conflict updates before inserts so an update that vacates a unique
	// key frees it for a later inserted row in the same batch.
	if len(cellUpdates) > 0 {
		if _, _, err := view.UpdateRows(cellUpdates, e.Catalog); err != nil {
			return 0, err
		}
	}
	if len(newRows) > 0 {
		if _, _, _, err := view.InsertRows(newRows, e.Catalog); err != nil {
			return 0, err
		}
	}
	return int64(len(newRows)) + updated, nil
}

// assignInsertTarget writes val into rowSlice at the target's position,
// assembling a composite record for a dotted leaf target.
func assignInsertTarget(rowSlice []any, target insertTarget, val any) {
	if target.parentIdx == -1 {
		rowSlice[target.colIdx] = val
		return
	}
	cv, ok := rowSlice[target.parentIdx].(*composite.Record)
	if !ok || cv == nil {
		fnMap := make(map[string]catalog.FieldID, len(target.meta.CompositeFields))
		for _, f := range target.meta.CompositeFields {
			fnMap[strings.ToLower(f.Name)] = f.ID
		}
		cv = &composite.Record{
			TypeID:     target.meta.TypeID,
			Fields:     make(map[catalog.FieldID]any, len(target.meta.CompositeFields)),
			FieldNames: fnMap,
		}
		rowSlice[target.parentIdx] = cv
	}
	cv.Fields[target.fieldID] = val
}

// drainSource runs an insert's source pipeline and returns its rows. Unlike
// planRows it keeps every tuple, including derived rows with no RowID.
func (e *DMLExecutor) drainSource(ctx context.Context, p *prql.Pipeline, params []any) ([][]any, error) {
	plan, err := exec.BuildPlan(p, e.Provider, params)
	if err != nil {
		return nil, err
	}
	if err := plan.Init(ctx); err != nil {
		return nil, err
	}
	defer func() { _ = plan.Close() }()

	var rows [][]any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return nil, err
		}
		// The plan hands out borrowed tuples, so copy the values: the source rows
		// outlive the plan and are staged verbatim.
		rows = append(rows, append([]any(nil), tup.Values...))
	}
	return rows, nil
}

// fillDefaults assigns each omitted column its declared default. A column is
// omitted when the insert statement does not name it; an explicit null is not
// replaced.
func fillDefaults(schema []string, metas []table.ColumnMeta, row []any, provided []bool) {
	for i := range schema {
		if i >= len(metas) || i >= len(provided) || provided[i] || row[i] != nil {
			continue
		}
		switch metas[i].Default.Kind {
		case catalog.DefaultNow:
			row[i] = time.Now()
		case catalog.DefaultLiteral:
			row[i] = metas[i].Default.Value
		}
	}
}

// fillAutoIncrement assigns the next value to every omitted auto-increment
// column in the proposed row, derived from the current maximum so the value
// never collides with an existing or pending row.
func (e *DMLExecutor) fillAutoIncrement(view table.View, newRows [][]any, row []any) error {
	metas := view.ColumnMeta()
	for i := range view.Schema() {
		if i >= len(metas) || !metas[i].IsAutoIncrement || row[i] != nil {
			continue
		}
		next, err := e.nextAutoIncrement(view, newRows, i)
		if err != nil {
			return err
		}
		row[i] = next
	}
	return nil
}

// autoIncrementView is implemented by views that report the highest identity
// value of a column across their merged state (the workspace view), so the next
// identity value is max+1 without rescanning the merged rows per insert.
type autoIncrementView interface {
	MaxAutoIncrement(colIdx int) (int64, error)
}

// baseAutoIncrement returns the maximum value of column i currently visible
// in view (excluding pending batch rows).
func (e *DMLExecutor) baseAutoIncrement(view table.View, i int) (int64, error) {
	if av, ok := view.(autoIncrementView); ok {
		return av.MaxAutoIncrement(i)
	}
	var max int64
	iter, err := view.Scan()
	if err != nil {
		return 0, err
	}
	defer func() { _ = iter.Close() }()
	for {
		er, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
		if i < len(er.Values) {
			if n, ok := er.Values[i].(int64); ok && n > max {
				max = n
			}
		}
	}
	return max, nil
}

// nextAutoIncrement returns one past the maximum value of column i across the
// merged view and the pending batch. A view that maintains an identity counter
// answers the merged maximum in O(1); otherwise the view is scanned.
func (e *DMLExecutor) nextAutoIncrement(view table.View, newRows [][]any, i int) (int64, error) {
	max, err := e.baseAutoIncrement(view, i)
	if err != nil {
		return 0, err
	}
	for _, priorRow := range newRows {
		if i < len(priorRow) {
			if n, ok := priorRow[i].(int64); ok && n > max {
				max = n
			}
		}
	}
	return max + 1, nil
}
