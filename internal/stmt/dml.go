package stmt

import (
	"bytes"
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
	// recent Execute; zero when the statement inserted no identity row. It
	// backs sql.Result.LastInsertId.
	LastInsertID int64
}

// NewDMLExecutor creates a DMLExecutor.
func NewDMLExecutor(provider table.Provider) *DMLExecutor {
	return &DMLExecutor{Provider: provider}
}

// columnExists reports whether a column name matches a schema column exactly
// (case-insensitively).
func columnExists(schema []string, col string) bool {
	for _, c := range schema {
		if strings.EqualFold(c, col) {
			return true
		}
	}
	return false
}

// Execute applies a DML statement (insert, update, delete) and returns the number of affected rows.
func (e *DMLExecutor) Execute(stmt prql.Statement, params ...any) (int64, error) {
	if stmt == nil {
		return 0, errors.New("cannot execute nil DML statement")
	}
	if e.Provider == nil {
		return 0, errors.New("cannot execute DML without table provider")
	}

	switch s := stmt.(type) {
	case *prql.InsertStmt:
		return e.executeInsert(s, params...)
	case *prql.UpdateStmt:
		return e.executeUpdate(s, params...)
	case *prql.DeleteStmt:
		return e.executeDelete(s, params...)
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

func (e *DMLExecutor) executeInsert(stmt *prql.InsertStmt, params ...any) (int64, error) {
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

	evalCtx := &exec.EvalContext{Params: params}
	var newRows [][]any
	var cellUpdates []table.CellUpdate
	var updated int64

	conflictTarget := ""
	if stmt.Conflict != nil {
		conflictTarget = stmt.Conflict.Target
	}

	// The identity column, if any, whose value the last inserted row reports.
	aiIdx := -1
	for i, meta := range view.ColumnMeta() {
		if meta.IsAutoIncrement {
			aiIdx = i
			break
		}
	}
	e.LastInsertID = 0

	// Columns the statement names, so an omitted column can take its default.
	// A composite leaf marks its parent column provided.
	provided := make([]bool, len(view.Schema()))
	for _, t := range targets {
		if t.parentIdx == -1 {
			provided[t.colIdx] = true
		} else {
			provided[t.parentIdx] = true
		}
	}

	// Primary-key collision detection is indexed once per statement: a bulk
	// insert is O(rows) rather than O(rows²). A single-row insert skips the
	// committed scan and falls back to a direct lookup.
	batchSize := len(stmt.Rows)
	if stmt.Source != nil {
		batchSize = 2 // the source is drained below; assume a batch
	}
	pk, err := newPKIndex(view, batchSize > 1)
	if err != nil {
		return 0, err
	}

	// processRow fills defaults, validates, resolves conflicts, and stages one
	// row. It is shared by the row-literal and pipeline-source paths.
	processRow := func(rowSlice []any) error {
		// Fill any omitted identity column before validation, so the generated
		// value satisfies the primary-key/not-null checks.
		if err := e.fillAutoIncrement(view, newRows, rowSlice); err != nil {
			return err
		}

		// Fill any remaining omitted column with its declared default.
		e.fillDefaults(view, rowSlice, provided)

		// Enforce schema constraints and type validation if column metadata is configured.
		for i, colName := range view.Schema() {
			var meta table.ColumnMeta
			if i < len(view.ColumnMeta()) {
				meta = view.ColumnMeta()[i]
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
			conflict, err = e.findConflict(view, pk, newRows, rowSlice, conflictTarget)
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
				n, cells, err := e.applyConflictUpdate(
					view, newRows, conflict, rowSlice, stmt.Conflict.Assignments, params, checks,
				)
				if err != nil {
					return err
				}
				updated += n
				cellUpdates = append(cellUpdates, cells...)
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
		if aiIdx >= 0 && aiIdx < len(rowSlice) {
			if n, ok := rowSlice[aiIdx].(int64); ok {
				e.LastInsertID = n
			}
		}
		return nil
	}

	if stmt.Source != nil {
		srcRows, err := e.drainSource(stmt.Source, params)
		if err != nil {
			return 0, err
		}
		for _, srcRow := range srcRows {
			rowSlice := make([]any, len(view.Schema()))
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
		for _, row := range stmt.Rows {
			rowSlice := make([]any, len(view.Schema()))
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

	if _, _, _, err := view.InsertRows(newRows, e.Catalog); err != nil {
		return 0, err
	}
	if len(cellUpdates) > 0 {
		if _, _, err := view.UpdateRows(cellUpdates, e.Catalog); err != nil {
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
func (e *DMLExecutor) drainSource(p *prql.Pipeline, params []any) ([][]any, error) {
	plan, err := exec.BuildPlan(p, e.Provider, params)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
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
		rows = append(rows, tup.Values)
	}
	return rows, nil
}

// fillDefaults assigns each omitted column its declared default. A column is
// omitted when the insert statement does not name it; an explicit null is not
// replaced.
func (e *DMLExecutor) fillDefaults(view table.View, row []any, provided []bool) {
	metas := view.ColumnMeta()
	for i := range view.Schema() {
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

// nextAutoIncrement returns one past the maximum value of column i across the
// merged view and the pending batch.
func (e *DMLExecutor) nextAutoIncrement(view table.View, newRows [][]any, i int) (int64, error) {
	var max int64
	iter, err := view.Scan()
	if err != nil {
		return 0, err
	}
	for {
		er, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_ = iter.Close()
			return 0, rerr
		}
		if i < len(er.Values) {
			if n, ok := er.Values[i].(int64); ok && n > max {
				max = n
			}
		}
	}
	_ = iter.Close()
	for _, priorRow := range newRows {
		if i < len(priorRow) {
			if n, ok := priorRow[i].(int64); ok && n > max {
				max = n
			}
		}
	}
	return max + 1, nil
}

// conflict describes a uniqueness collision detected while staging an insert.
type conflict struct {
	// existingRowID is the RowID of the colliding committed/staged row; zero
	// when the collision is with a prior row in the same batch.
	existingRowID page.RowID
	// batchIdx is the index into the pending batch of the colliding row, or -1
	// when the collision is with an existing row.
	batchIdx int
	// unique is true when the collision is on a unique index rather than the
	// primary key; name is the column or index name, for the error message.
	unique bool
	name   string
	val    any
}

// err reports the collision as a constraint violation, distinguishing a
// collision with an existing row from one within the same insert batch.
func (c *conflict) err() error {
	if c.unique {
		if c.batchIdx >= 0 {
			return fmt.Errorf(
				"%w: duplicate value %v for unique index %q in insert batch",
				exec.ErrConstraintViolation,
				c.val,
				c.name,
			)
		}
		return fmt.Errorf(
			"%w: duplicate value %v for unique index %q",
			exec.ErrConstraintViolation,
			c.val,
			c.name,
		)
	}
	if c.batchIdx >= 0 {
		return fmt.Errorf(
			"%w: duplicate primary key %v in insert batch for column(s) %q",
			exec.ErrConstraintViolation,
			c.val,
			c.name,
		)
	}
	return fmt.Errorf(
		"%w: duplicate primary key %v for column(s) %q",
		exec.ErrConstraintViolation,
		c.val,
		c.name,
	)
}

// findConflict reports the first uniqueness collision for the proposed row
// against the constraint named by target — the primary key for a bare clause,
// or the primary key / unique index the target column belongs to. It checks
// committed/staged rows and then prior rows in the same batch, and returns nil
// when the row is free to insert.
func (e *DMLExecutor) findConflict(
	view table.View,
	pk *pkIndex,
	newRows [][]any,
	row []any,
	target string,
) (*conflict, error) {
	if target != "" {
		colIdx := -1
		for i, col := range view.Schema() {
			if strings.EqualFold(col, target) {
				colIdx = i
				break
			}
		}
		if colIdx < 0 {
			return nil, fmt.Errorf(
				"%w: conflict target %q not found in table",
				exec.ErrColumnNotFound,
				target,
			)
		}
		metas := view.ColumnMeta()
		if colIdx < len(metas) && metas[colIdx].IsPrimary {
			return pk.find(row)
		}
		for _, idx := range view.Indexes() {
			if idx.IsUnique && len(idx.Columns) == 1 &&
				strings.EqualFold(idx.Columns[0], target) {
				return e.findUniqueIndexConflict(view, newRows, row, idx)
			}
		}
		return nil, fmt.Errorf(
			"%w: conflict target %q is not a primary key or unique index",
			exec.ErrConstraintViolation,
			target,
		)
	}

	// A bare clause covers any primary-key or unique-index collision.
	if c, err := pk.find(row); err != nil || c != nil {
		return c, err
	}
	for _, idx := range view.Indexes() {
		if !idx.IsUnique {
			continue
		}
		c, err := e.findUniqueIndexConflict(view, newRows, row, idx)
		if err != nil || c != nil {
			return c, err
		}
	}
	return nil, nil
}

// pkIndex accelerates primary-key collision checks for one insert statement.
// Committed keys are indexed once (when the batch is large enough to amortize
// the scan) and in-batch keys are tracked as rows are staged, so a bulk insert
// is O(rows) rather than O(rows²).
type pkIndex struct {
	view      table.View
	schema    []string
	cols      []int
	committed map[string]page.RowID // nil => look up committed rows by scan
	batch     map[string]int        // key -> index in the staged batch
}

// newPKIndex builds the primary-key index for a view. buildCommitted controls
// whether committed rows are scanned into a map; a single-row insert skips it
// and falls back to a scan. It returns nil when the table has no primary key.
func newPKIndex(view table.View, buildCommitted bool) (*pkIndex, error) {
	metas := view.ColumnMeta()
	schema := view.Schema()
	var cols []int
	for i := range schema {
		if i < len(metas) && metas[i].IsPrimary {
			cols = append(cols, i)
		}
	}
	if len(cols) == 0 {
		return nil, nil
	}
	pk := &pkIndex{view: view, schema: schema, cols: cols, batch: make(map[string]int)}
	if !buildCommitted {
		return pk, nil
	}
	pk.committed = make(map[string]page.RowID)
	iter, err := view.Scan()
	if err != nil {
		return nil, err
	}
	defer func() { _ = iter.Close() }()
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
		pk.committed[pkKeyString(row.Values, cols)] = row.RowID
	}
	return pk, nil
}

// find reports the first primary-key collision for row, or nil. A composite key
// collides only when every primary-key column matches.
func (pk *pkIndex) find(row []any) (*conflict, error) {
	if pk == nil {
		return nil, nil
	}
	name, val := describeKey(pk.schema, row, pk.cols)
	key := pkKeyString(row, pk.cols)
	if pk.committed != nil {
		if id, ok := pk.committed[key]; ok {
			return &conflict{existingRowID: id, batchIdx: -1, name: name, val: val}, nil
		}
	} else {
		id, found, err := scanForKeys(pk.view, pk.cols, row)
		if err != nil {
			return nil, err
		}
		if found {
			return &conflict{existingRowID: id, batchIdx: -1, name: name, val: val}, nil
		}
	}
	if j, ok := pk.batch[key]; ok {
		return &conflict{batchIdx: j, name: name, val: val}, nil
	}
	return nil, nil
}

// record notes a staged row's key so a later duplicate in the same batch
// collides.
func (pk *pkIndex) record(row []any, batchIdx int) {
	if pk == nil {
		return
	}
	pk.batch[pkKeyString(row, pk.cols)] = batchIdx
}

// pkKeyString encodes a row's primary-key values as a map key. The values are
// already normalized by ValidateAndConvertValue, so a type-tagged encoding is
// unambiguous.
func pkKeyString(row []any, cols []int) string {
	var sb strings.Builder
	for _, i := range cols {
		var v any
		if i < len(row) {
			v = row[i]
		}
		fmt.Fprintf(&sb, "%T\x00%v\x00", v, v)
	}
	return sb.String()
}

// describeKey names the primary-key columns and formats the proposed row's key
// for the constraint-violation message.
func describeKey(schema []string, row []any, pkIdx []int) (string, any) {
	if len(pkIdx) == 1 {
		i := pkIdx[0]
		var val any
		if i < len(row) {
			val = row[i]
		}
		return schema[i], val
	}
	names := make([]string, len(pkIdx))
	parts := make([]string, len(pkIdx))
	for k, i := range pkIdx {
		names[k] = schema[i]
		if i < len(row) {
			parts[k] = fmt.Sprintf("%v", row[i])
		}
	}
	return strings.Join(names, ", "), "(" + strings.Join(parts, ", ") + ")"
}

// keysEqual reports whether every pkIdx column of a and b compare equal.
func keysEqual(a, b []any, pkIdx []int) bool {
	for _, i := range pkIdx {
		if i >= len(a) || i >= len(b) {
			return false
		}
		if exec.CompareValues(a[i], b[i]) != 0 {
			return false
		}
	}
	return true
}

// scanForKeys scans the merged view for a row whose pkIdx columns all equal the
// proposed row's, returning the matching RowID.
func scanForKeys(view table.View, pkIdx []int, row []any) (page.RowID, bool, error) {
	iter, err := view.Scan()
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = iter.Close() }()
	for {
		er, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			return 0, false, nil
		}
		if rerr != nil {
			return 0, false, rerr
		}
		if keysEqual(er.Values, row, pkIdx) {
			return er.RowID, true, nil
		}
	}
}

// findUniqueIndexConflict reports the first collision for the proposed row
// against a unique index, checking the index tree and then prior rows in the
// same batch. A NULL key is excluded from the index and never collides.
func (e *DMLExecutor) findUniqueIndexConflict(
	view table.View,
	newRows [][]any,
	row []any,
	idx table.IndexMeta,
) (*conflict, error) {
	key, ok, err := table.IndexKeyForRow(view, e.Catalog, idx, row)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}

	if tree := view.IndexTree(idx.Name); tree != nil {
		ids, err := tree.LookupAll(key)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			return &conflict{
				existingRowID: ids[0],
				batchIdx:      -1,
				unique:        true,
				name:          idx.Name,
				val:           e.indexConflictValue(view, row, idx),
			}, nil
		}
	}

	for j, priorRow := range newRows {
		priorKey, ok, err := table.IndexKeyForRow(view, e.Catalog, idx, priorRow)
		if err != nil {
			return nil, err
		}
		if ok && bytes.Equal(priorKey, key) {
			return &conflict{
				batchIdx: j,
				unique:   true,
				name:     idx.Name,
				val:      e.indexConflictValue(view, row, idx),
			}, nil
		}
	}
	return nil, nil
}

// indexConflictValue resolves the indexed value(s) for a conflict error
// message: the single value for a single-column index, or the tuple of values
// for a multi-column index.
func (e *DMLExecutor) indexConflictValue(
	view table.View,
	row []any,
	idx table.IndexMeta,
) any {
	if len(idx.Columns) == 1 {
		val, _, err := view.ResolveIndexedValue(row, idx.Columns[0], e.Catalog)
		if err != nil {
			return nil
		}
		return val
	}
	vals := make([]any, len(idx.Columns))
	for i, colPath := range idx.Columns {
		val, _, err := view.ResolveIndexedValue(row, colPath, e.Catalog)
		if err != nil {
			return nil
		}
		vals[i] = val
	}
	return vals
}

// applyConflictUpdate applies a `do update { … }` body to the row that
// collided. A collision with a prior row in the same batch updates that pending
// row in place; a collision with an existing row yields cell updates for its
// RowID. Assignments are evaluated over the existing row, with `excluded.<col>`
// referencing the proposed row. It returns the number of rows updated and any
// cell updates.
func (e *DMLExecutor) applyConflictUpdate(
	view table.View,
	newRows [][]any,
	conflict *conflict,
	proposed []any,
	assignments []prql.Assignment,
	params []any,
	checks []checkPredicate,
) (int64, []table.CellUpdate, error) {
	var existing []any
	if conflict.batchIdx >= 0 {
		existing = newRows[conflict.batchIdx]
	} else {
		row, err := view.RowAt(conflict.existingRowID)
		if err != nil {
			return 0, nil, err
		}
		existing = row
	}

	evalCtx := &exec.EvalContext{
		Tuple:    &exec.Tuple{RowID: conflict.existingRowID, Values: existing},
		Excluded: &exec.Tuple{Values: proposed},
		Params:   params,
	}

	schema := view.Schema()
	metas := view.ColumnMeta()
	// resulting mirrors the row after the assignments, so CHECK predicates see
	// the post-update values rather than the pre-update ones.
	resulting := append([]any(nil), existing...)
	var cells []table.CellUpdate
	for _, assign := range assignments {
		colIdx := -1
		for i, col := range schema {
			if strings.EqualFold(col, assign.Name) {
				colIdx = i
				break
			}
		}
		if colIdx < 0 {
			return 0, nil, fmt.Errorf(
				"%w: column %q not found in table",
				exec.ErrColumnNotFound,
				assign.Name,
			)
		}
		newVal, err := exec.Eval(assign.Value, evalCtx)
		if err != nil {
			return 0, nil, err
		}
		var meta table.ColumnMeta
		if colIdx < len(metas) {
			meta = metas[colIdx]
		} else {
			meta = table.ColumnMeta{Name: assign.Name, IsNullable: true}
		}
		converted, err := ValidateAndConvertUpdateValue(meta, newVal)
		if err != nil {
			return 0, nil, err
		}
		resulting[colIdx] = converted
		if conflict.batchIdx >= 0 {
			existing[colIdx] = converted
		} else {
			cells = append(cells, table.CellUpdate{
				RowID:  conflict.existingRowID,
				ColIdx: colIdx,
				NewVal: converted,
			})
		}
	}
	if err := evalChecks(checks, resulting, params); err != nil {
		return 0, nil, err
	}
	return 1, cells, nil
}

func (e *DMLExecutor) executeUpdate(stmt *prql.UpdateStmt, params ...any) (int64, error) {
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

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return 0, err
	}
	defer func() { _ = plan.Close() }()

	evalCtx := &exec.EvalContext{Params: params}

	var cellUpdates []table.CellUpdate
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
				resulting[colIdx] = convertedVal
				cellUpdates = append(
					cellUpdates,
					table.CellUpdate{RowID: tup.RowID, ColIdx: colIdx, NewVal: convertedVal},
				)
			}
		}
		if err := evalChecks(checks, resulting, params); err != nil {
			return 0, err
		}
		updated++
	}

	if _, _, err := view.UpdateRows(cellUpdates, e.Catalog); err != nil {
		return 0, err
	}
	return updated, nil
}

func (e *DMLExecutor) executeDelete(stmt *prql.DeleteStmt, params ...any) (int64, error) {
	p := stmt.Pipeline
	view, err := e.Provider.GetTable(p.Source)
	if err != nil {
		return 0, err
	}

	refs := e.foreignKeysReferencing(p.Source)

	// Unconditional delete with nothing referencing the table: fast path.
	if len(p.Transforms) == 0 && len(refs) == 0 {
		deleted := int64(view.RowCount())
		if _, _, err := view.DeleteAll(); err != nil {
			return 0, err
		}
		return deleted, nil
	}

	// Collect the rows to delete, keeping their values for cascades.
	var rowIDs []page.RowID
	var rows [][]any
	if len(p.Transforms) == 0 {
		rowIDs, rows, err = e.allRows(view)
	} else {
		rowIDs, rows, err = e.planRows(p, params)
	}
	if err != nil {
		return 0, err
	}
	if len(rowIDs) == 0 {
		return 0, nil
	}

	if err := e.cascadeAndDelete(view, p.Source, rowIDs, rows); err != nil {
		return 0, err
	}
	return int64(len(rowIDs)), nil
}

// allRows returns every row of a view with its RowID.
func (e *DMLExecutor) allRows(view table.View) ([]page.RowID, [][]any, error) {
	iter, err := view.Scan()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = iter.Close() }()
	var rowIDs []page.RowID
	var rows [][]any
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, nil, rerr
		}
		rowIDs = append(rowIDs, row.RowID)
		rows = append(rows, row.Values)
	}
	return rowIDs, rows, nil
}

// planRows drains a delete pipeline, returning the matched rows with their
// RowIDs.
func (e *DMLExecutor) planRows(p *prql.Pipeline, params []any) ([]page.RowID, [][]any, error) {
	plan, err := exec.BuildPlan(p, e.Provider, params)
	if err != nil {
		return nil, nil, err
	}
	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		return nil, nil, err
	}
	defer func() { _ = plan.Close() }()

	var rowIDs []page.RowID
	var rows [][]any
	for {
		tup, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tup == nil {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if tup.RowID.IsZero() {
			continue
		}
		rowIDs = append(rowIDs, tup.RowID)
		rows = append(rows, tup.Values)
	}
	return rowIDs, rows, nil
}

// foreignKeysReferencing returns the foreign keys that reference tableName, or
// nil when no catalog is attached (the executor tolerates a nil catalog).
func (e *DMLExecutor) foreignKeysReferencing(tableName string) []catalog.ForeignKeyRef {
	if e.Catalog == nil {
		return nil
	}
	return e.Catalog.ForeignKeysReferencing(tableName)
}

// cascadeAndDelete enforces each referencing foreign key's ON DELETE action for
// the given rows, then deletes them. Restrict/no-action checks run before any
// mutation; cascade and set-null run after the rows are deleted. Deleting first
// means a self-referencing or cyclic graph terminates: a row already deleted is
// no longer visible to a later scan.
func (e *DMLExecutor) cascadeAndDelete(
	view table.View,
	tableName string,
	rowIDs []page.RowID,
	rows [][]any,
) error {
	refs := e.foreignKeysReferencing(tableName)
	refVals := make([][]any, len(refs))
	for i, fk := range refs {
		refIdx, err := columnIndex(view, fk.RefColumn)
		if err != nil {
			return err
		}
		vals := make([]any, len(rows))
		for j, r := range rows {
			vals[j] = r[refIdx]
		}
		refVals[i] = vals
	}

	// Restrict / no-action: reject before mutating anything.
	for i, fk := range refs {
		if fk.OnDelete == catalog.DeleteCascade || fk.OnDelete == catalog.DeleteSetNull {
			continue
		}
		n, err := e.countChildren(fk.ChildTable, fk.ChildColumn, refVals[i])
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf(
				"%w: %d row(s) in %q reference the deleted rows",
				exec.ErrConstraintViolation,
				n,
				fk.ChildTable,
			)
		}
	}

	if _, _, err := view.DeleteRows(rowIDs, e.Catalog); err != nil {
		return err
	}

	// Cascade / set-null: apply after the parent rows are gone.
	for i, fk := range refs {
		switch fk.OnDelete {
		case catalog.DeleteCascade:
			if err := e.cascadeDelete(fk.ChildTable, fk.ChildColumn, refVals[i]); err != nil {
				return err
			}
		case catalog.DeleteSetNull:
			if err := e.setNullChildren(fk.ChildTable, fk.ChildColumn, refVals[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// cascadeDelete deletes the rows of tableName whose columnName is in values,
// cascading further.
func (e *DMLExecutor) cascadeDelete(tableName, columnName string, values []any) error {
	view, err := e.Provider.GetTable(tableName)
	if err != nil {
		return err
	}
	rowIDs, rows, err := e.matchingRows(view, columnName, values)
	if err != nil {
		return err
	}
	if len(rowIDs) == 0 {
		return nil
	}
	return e.cascadeAndDelete(view, tableName, rowIDs, rows)
}

// matchingRows returns the rows of a view whose columnName value is in values.
func (e *DMLExecutor) matchingRows(
	view table.View,
	columnName string,
	values []any,
) ([]page.RowID, [][]any, error) {
	colIdx, err := columnIndex(view, columnName)
	if err != nil {
		return nil, nil, err
	}
	iter, err := view.Scan()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = iter.Close() }()
	var rowIDs []page.RowID
	var rows [][]any
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, nil, rerr
		}
		if containsValue(values, row.Values[colIdx]) {
			rowIDs = append(rowIDs, row.RowID)
			rows = append(rows, row.Values)
		}
	}
	return rowIDs, rows, nil
}

// countChildren counts the rows of tableName whose columnName value is in
// values.
func (e *DMLExecutor) countChildren(tableName, columnName string, values []any) (int, error) {
	view, err := e.Provider.GetTable(tableName)
	if err != nil {
		return 0, err
	}
	rowIDs, _, err := e.matchingRows(view, columnName, values)
	if err != nil {
		return 0, err
	}
	return len(rowIDs), nil
}

// setNullChildren nulls the columnName of the rows of tableName whose value is
// in values.
func (e *DMLExecutor) setNullChildren(tableName, columnName string, values []any) error {
	view, err := e.Provider.GetTable(tableName)
	if err != nil {
		return err
	}
	colIdx, err := columnIndex(view, columnName)
	if err != nil {
		return err
	}
	rowIDs, _, err := e.matchingRows(view, columnName, values)
	if err != nil {
		return err
	}
	if len(rowIDs) == 0 {
		return nil
	}
	updates := make([]table.CellUpdate, len(rowIDs))
	for i, id := range rowIDs {
		updates[i] = table.CellUpdate{RowID: id, ColIdx: colIdx, NewVal: nil}
	}
	_, _, err = view.UpdateRows(updates, e.Catalog)
	return err
}

// columnIndex returns the index of a column by name.
func columnIndex(view table.View, name string) (int, error) {
	for i, col := range view.Schema() {
		if strings.EqualFold(col, name) {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%w: column %q", exec.ErrColumnNotFound, name)
}

// containsValue reports whether v equals any of values.
func containsValue(values []any, v any) bool {
	for _, val := range values {
		if exec.CompareValues(val, v) == 0 {
			return true
		}
	}
	return false
}
