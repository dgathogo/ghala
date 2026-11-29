package stmt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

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
	uniqueBatch map[string]map[string]int,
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
				return e.findUniqueIndexConflict(view, uniqueBatch, row, idx)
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
		c, err := e.findUniqueIndexConflict(view, uniqueBatch, row, idx)
		if err != nil || c != nil {
			return c, err
		}
	}
	return nil, nil
}

// primaryKeyLookup is implemented by views that maintain a merged-state
// primary-key index (the workspace view), so a transaction of N insert
// statements does not rescan the accumulated staged rows.
type primaryKeyLookup interface {
	LookupPrimaryKey(row []any) (page.RowID, bool, error)
}

// pkIndex accelerates primary-key collision checks for one insert statement.
// The rows visible before the statement are indexed once — by the workspace
// when it maintains a merged-state index, or by a scan otherwise — and in-batch
// keys are tracked as rows are staged, so a bulk insert is O(rows) rather than
// O(rows²).
type pkIndex struct {
	view          table.View
	schema        []string
	cols          []int
	singleIntCol  int // >= 0 when single TypeInt PK column, else -1
	lookup        primaryKeyLookup
	pkTreeMeta    table.IndexMeta
	pkTree        *index.Tree
	keyBuf        []byte
	idBuf         []page.RowID
	committed     map[string]page.RowID // fallback: committed keys by scan
	committedInt  map[int64]page.RowID
	batch         map[string]int // key -> index in the staged batch
	batchInt      map[int64]int
	trackBatch    bool
	lastKey       string
	hasLastKey    bool
	lastIntKey    int64
	hasLastIntKey bool
}

// newPKIndex builds the primary-key index for a view. batchSize controls
// whether committed rows are scanned into a map when the view does not maintain
// its own index (batchSize > 1) and whether in-batch keys need tracking. It
// returns nil when the table has no primary key.
func newPKIndex(view table.View, batchSize int) (*pkIndex, error) {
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
	singleIntCol := -1
	if len(cols) == 1 && cols[0] < len(metas) && metas[cols[0]].TypeID == encoding.TypeInt {
		singleIntCol = cols[0]
	}
	trackBatch := batchSize > 1
	pk := &pkIndex{
		view:         view,
		schema:       schema,
		cols:         cols,
		singleIntCol: singleIntCol,
		trackBatch:   trackBatch,
	}
	if trackBatch {
		if singleIntCol >= 0 {
			pk.batchInt = make(map[int64]int, batchSize)
		} else {
			pk.batch = make(map[string]int, batchSize)
		}
	}
	if lk, ok := view.(primaryKeyLookup); ok {
		pk.lookup = lk
		return pk, nil
	}
	if idxMeta, tree, ok := findPKTreeIndex(view, schema, metas, cols); ok {
		pk.pkTreeMeta = idxMeta
		pk.pkTree = tree
	}
	if !trackBatch {
		return pk, nil
	}
	if singleIntCol >= 0 {
		pk.committedInt = make(map[int64]page.RowID)
	} else {
		pk.committed = make(map[string]page.RowID)
	}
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
		if pk.committedInt != nil {
			if k, ok := int64At(row.Values, singleIntCol); ok {
				pk.committedInt[k] = row.RowID
				continue
			}
			// Fallback to generic string map if a row value is not int64.
			pk.committed = make(map[string]page.RowID, len(pk.committedInt)+1)
			for ik, id := range pk.committedInt {
				pk.committed[table.PrimaryKeyKey([]any{ik}, []int{0})] = id
			}
			pk.committedInt = nil
			pk.singleIntCol = -1
			if pk.batchInt != nil {
				pk.batch = make(map[string]int, batchSize)
				pk.batchInt = nil
			}
		}
		pk.committed[table.PrimaryKeyKey(row.Values, cols)] = row.RowID
	}
	return pk, nil
}

func findPKTreeIndex(
	view table.View,
	schema []string,
	metas []table.ColumnMeta,
	pkCols []int,
) (table.IndexMeta, *index.Tree, bool) {
	if _, isOverlay := view.(table.IndexOverlay); isOverlay {
		return table.IndexMeta{}, nil, false
	}
	for _, idx := range view.Indexes() {
		if idx.IsText || len(idx.Columns) != len(pkCols) || !idx.KeyUnique(metas) {
			continue
		}
		tree := view.IndexTree(idx.Name)
		if tree == nil {
			continue
		}
		allMatch := true
		for _, c := range idx.Columns {
			matched := false
			for _, p := range pkCols {
				if p < len(schema) && strings.EqualFold(schema[p], c) {
					matched = true
					break
				}
			}
			if !matched {
				allMatch = false
				break
			}
		}
		if allMatch {
			return idx, tree, true
		}
	}
	return table.IndexMeta{}, nil, false
}

func int64At(row []any, col int) (int64, bool) {
	if col < 0 || col >= len(row) {
		return 0, false
	}
	v, ok := row[col].(int64)
	return v, ok
}

// find reports the first primary-key collision for row, or nil. A composite key
// collides only when every primary-key column matches.
func (pk *pkIndex) find(row []any) (*conflict, error) {
	if pk == nil {
		return nil, nil
	}
	pk.hasLastKey = false
	pk.hasLastIntKey = false
	var key string
	switch {
	case pk.lookup != nil:
		id, ok, err := pk.lookup.LookupPrimaryKey(row)
		if err != nil {
			return nil, err
		}
		if ok {
			name, val := describeKey(pk.schema, row, pk.cols)
			return &conflict{existingRowID: id, batchIdx: -1, name: name, val: val}, nil
		}
	case pk.committedInt != nil:
		if ik, ok := int64At(row, pk.singleIntCol); ok {
			pk.lastIntKey = ik
			pk.hasLastIntKey = true
			if id, found := pk.committedInt[ik]; found {
				name, val := describeKey(pk.schema, row, pk.cols)
				return &conflict{existingRowID: id, batchIdx: -1, name: name, val: val}, nil
			}
			break
		}
		key = table.PrimaryKeyKey(row, pk.cols)
		pk.lastKey = key
		pk.hasLastKey = true
		if id, ok := pk.committed[key]; ok {
			name, val := describeKey(pk.schema, row, pk.cols)
			return &conflict{existingRowID: id, batchIdx: -1, name: name, val: val}, nil
		}
	case pk.committed != nil:
		key = table.PrimaryKeyKey(row, pk.cols)
		pk.lastKey = key
		pk.hasLastKey = true
		if id, ok := pk.committed[key]; ok {
			name, val := describeKey(pk.schema, row, pk.cols)
			return &conflict{existingRowID: id, batchIdx: -1, name: name, val: val}, nil
		}
	default:
		if pk.pkTree != nil {
			treeKey, encOK, err := table.IndexKeyForRowInto(pk.keyBuf[:0], pk.view, nil, pk.pkTreeMeta, row)
			if err == nil && encOK {
				pk.keyBuf = treeKey
				ids, lerr := pk.pkTree.LookupRangeInto(pk.idBuf[:0], treeKey, treeKey, true, true)
				if lerr != nil {
					return nil, lerr
				}
				pk.idBuf = ids
				if len(ids) > 0 {
					name, val := describeKey(pk.schema, row, pk.cols)
					return &conflict{existingRowID: ids[0], batchIdx: -1, name: name, val: val}, nil
				}
				break
			}
		}
		id, found, err := scanForKeys(pk.view, pk.cols, row)
		if err != nil {
			return nil, err
		}
		if found {
			name, val := describeKey(pk.schema, row, pk.cols)
			return &conflict{existingRowID: id, batchIdx: -1, name: name, val: val}, nil
		}
	}
	if pk.trackBatch {
		if pk.batchInt != nil {
			ik := pk.lastIntKey
			if !pk.hasLastIntKey {
				var ok bool
				ik, ok = int64At(row, pk.singleIntCol)
				if ok {
					pk.lastIntKey = ik
					pk.hasLastIntKey = true
				}
			}
			if pk.hasLastIntKey {
				if j, ok := pk.batchInt[ik]; ok {
					name, val := describeKey(pk.schema, row, pk.cols)
					return &conflict{batchIdx: j, name: name, val: val}, nil
				}
				return nil, nil
			}
		}
		if !pk.hasLastKey {
			key = table.PrimaryKeyKey(row, pk.cols)
			pk.lastKey = key
			pk.hasLastKey = true
		}
		if pk.batch != nil {
			if j, ok := pk.batch[key]; ok {
				name, val := describeKey(pk.schema, row, pk.cols)
				return &conflict{batchIdx: j, name: name, val: val}, nil
			}
		}
	}
	return nil, nil
}

// record notes a staged row's key so a later duplicate in the same batch
// collides.
func (pk *pkIndex) record(row []any, batchIdx int) {
	if pk == nil || !pk.trackBatch {
		return
	}
	if pk.batchInt != nil {
		ik := pk.lastIntKey
		if !pk.hasLastIntKey {
			ik, pk.hasLastIntKey = int64At(row, pk.singleIntCol)
		}
		if pk.hasLastIntKey {
			pk.hasLastIntKey = false
			pk.batchInt[ik] = batchIdx
			return
		}
	}
	pk.hasLastIntKey = false
	key := pk.lastKey
	if !pk.hasLastKey {
		key = table.PrimaryKeyKey(row, pk.cols)
	}
	pk.hasLastKey = false
	if pk.batch != nil {
		pk.batch[key] = batchIdx
	}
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
// updateBatch moves a batch row's key in pk.batch after an in-place
// ON CONFLICT DO UPDATE modifies a primary-key column.
func (pk *pkIndex) updateBatch(batchIdx int, oldRow, newRow []any) {
	if pk == nil {
		return
	}
	oldKey := table.PrimaryKeyKey(oldRow, pk.cols)
	newKey := table.PrimaryKeyKey(newRow, pk.cols)
	if oldKey == newKey {
		return
	}
	if cur, ok := pk.batch[oldKey]; ok && cur == batchIdx {
		delete(pk.batch, oldKey)
	}
	pk.batch[newKey] = batchIdx
}

// recordUniqueBatch records all unique-index keys for row at batchIdx.
func (e *DMLExecutor) recordUniqueBatch(
	view table.View,
	uniqueBatch map[string]map[string]int,
	row []any,
	batchIdx int,
) error {
	for _, idx := range view.Indexes() {
		if !idx.IsUnique || idx.IsText {
			continue
		}
		key, ok, err := table.IndexKeyForRow(view, e.Catalog, idx, row)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		m := uniqueBatch[idx.Name]
		if m == nil {
			m = make(map[string]int)
			uniqueBatch[idx.Name] = m
		}
		m[string(key)] = batchIdx
	}
	return nil
}

// updateUniqueBatch moves unique-index keys for batchIdx after an in-place update.
func (e *DMLExecutor) updateUniqueBatch(
	view table.View,
	uniqueBatch map[string]map[string]int,
	oldRow, newRow []any,
	batchIdx int,
) error {
	for _, idx := range view.Indexes() {
		if !idx.IsUnique || idx.IsText {
			continue
		}
		oldKey, oldOK, err := table.IndexKeyForRow(view, e.Catalog, idx, oldRow)
		if err != nil {
			return err
		}
		newKey, newOK, err := table.IndexKeyForRow(view, e.Catalog, idx, newRow)
		if err != nil {
			return err
		}
		if oldOK && newOK && bytes.Equal(oldKey, newKey) {
			continue
		}
		m := uniqueBatch[idx.Name]
		if oldOK && m != nil {
			if cur, ok := m[string(oldKey)]; ok && cur == batchIdx {
				delete(m, string(oldKey))
			}
		}
		if newOK {
			if m == nil {
				m = make(map[string]int)
				uniqueBatch[idx.Name] = m
			}
			m[string(newKey)] = batchIdx
		}
	}
	return nil
}

func (e *DMLExecutor) findUniqueIndexConflict(
	view table.View,
	uniqueBatch map[string]map[string]int,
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

	// Check staged inserts and patched committed rows when inside a workspace.
	if ov, ok := view.(table.IndexOverlay); ok {
		staged, serr := ov.StagedIndexCandidates(idx.Name, key, key, true, true)
		if serr != nil {
			return nil, serr
		}
		if len(staged) > 0 {
			return &conflict{
				existingRowID: staged[0],
				batchIdx:      -1,
				unique:        true,
				name:          idx.Name,
				val:           e.indexConflictValue(view, row, idx),
			}, nil
		}
	}

	if tree := view.IndexTree(idx.Name); tree != nil {
		ids, err := tree.LookupAll(key)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			// Verify the committed row is still live in the view (not deleted
			// or patched to a different key in the current transaction).
			cur, rerr := view.RowAt(id)
			if rerr != nil {
				continue
			}
			curKey, curOK, kerr := table.IndexKeyForRow(view, e.Catalog, idx, cur)
			if kerr != nil || !curOK || !bytes.Equal(curKey, key) {
				continue
			}
			return &conflict{
				existingRowID: id,
				batchIdx:      -1,
				unique:        true,
				name:          idx.Name,
				val:           e.indexConflictValue(view, row, idx),
			}, nil
		}
	}

	if m := uniqueBatch[idx.Name]; m != nil {
		if j, exists := m[string(key)]; exists {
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

type conflictAssignTarget struct {
	colIdx int
	meta   table.ColumnMeta
	value  prql.Expr
}

type conflictUpdateState struct {
	resolved         bool
	skipExistingRead bool
	hasChildFKs      bool
	hasReturning     bool
	targets          []conflictAssignTarget
	evalCtx          exec.EvalContext
	existing         exec.Tuple
	excluded         exec.Tuple
}

func exprRefsExistingColumn(e prql.Expr) bool {
	if e == nil {
		return false
	}
	switch n := e.(type) {
	case *prql.ExcludedRef, *prql.Literal, *prql.Param, *prql.EnumRef:
		return false
	case *prql.ColumnRef, *prql.RowRef:
		return true
	case *prql.Unary:
		return exprRefsExistingColumn(n.Expr)
	case *prql.Binary:
		return exprRefsExistingColumn(n.Left) || exprRefsExistingColumn(n.Right)
	case *prql.IsNull:
		return exprRefsExistingColumn(n.Expr)
	case *prql.Call:
		for _, a := range n.Args {
			if exprRefsExistingColumn(a.Value) {
				return true
			}
		}
		return false
	case *prql.FString:
		for _, p := range n.Parts {
			if exprRefsExistingColumn(p.Expr) {
				return true
			}
		}
		return false
	case *prql.Array:
		return slices.ContainsFunc(n.Items, exprRefsExistingColumn)
	case *prql.Tuple:
		for _, f := range n.Fields {
			if exprRefsExistingColumn(f.Value) {
				return true
			}
		}
		return false
	case *prql.Range:
		return exprRefsExistingColumn(n.Start) || exprRefsExistingColumn(n.End)
	case *prql.Case:
		for _, br := range n.Branches {
			if exprRefsExistingColumn(br.Condition) || exprRefsExistingColumn(br.Value) {
				return true
			}
		}
		return false
	default:
		// Conservatively assume any unknown expression node reads the existing row.
		return true
	}
}

func indexReferencesColumn(idx table.IndexMeta, colName string) bool {
	for _, indexed := range idx.Columns {
		if strings.EqualFold(indexed, colName) {
			return true
		}
		if dot := strings.IndexByte(indexed, '.'); dot > 0 && strings.EqualFold(indexed[:dot], colName) {
			return true
		}
	}
	return false
}

func canSkipExistingRowRead(
	view table.View,
	metas []table.ColumnMeta,
	targets []conflictAssignTarget,
	where prql.Expr,
	checks []checkPredicate,
	hasChildFKs, hasReturning bool,
) bool {
	if where != nil || len(checks) > 0 || hasChildFKs || hasReturning || len(targets) == 0 {
		return false
	}
	indexes := view.Indexes()
	for _, t := range targets {
		if t.meta.IsPrimary || t.meta.IsAutoIncrement || len(t.meta.CompositeFields) > 0 {
			return false
		}
		for _, idx := range indexes {
			if (idx.IsUnique || idx.KeyUnique(metas)) && indexReferencesColumn(idx, t.meta.Name) {
				return false
			}
		}
		if exprRefsExistingColumn(t.value) {
			return false
		}
	}
	return true
}

func resolveConflictTargets(
	schema []string,
	metas []table.ColumnMeta,
	assignments []prql.Assignment,
) ([]conflictAssignTarget, error) {
	targets := make([]conflictAssignTarget, len(assignments))
	for ai, assign := range assignments {
		colIdx := -1
		for i, col := range schema {
			if strings.EqualFold(col, assign.Name) {
				colIdx = i
				break
			}
		}
		if colIdx < 0 {
			return nil, fmt.Errorf(
				"%w: column %q not found in table",
				exec.ErrColumnNotFound,
				assign.Name,
			)
		}
		var meta table.ColumnMeta
		if colIdx < len(metas) {
			meta = metas[colIdx]
		} else {
			meta = table.ColumnMeta{Name: assign.Name, IsNullable: true}
		}
		targets[ai] = conflictAssignTarget{
			colIdx: colIdx,
			meta:   meta,
			value:  assign.Value,
		}
	}
	return targets, nil
}

// applyConflictUpdate applies a `do update { … }` body to the row that
// collided. A collision with a prior row in the same batch updates that pending
// row in place; a collision with an existing row yields cell updates appended
// to cellUpdates. Assignments are evaluated over the existing row, with
// `excluded.<col>` referencing the proposed row. When where is non-nil it is
// the clause's guard: the update is applied only when it evaluates true (a
// false or NULL guard skips the row, matching SQL WHERE semantics). It returns
// the number of rows updated and the resulting row (nil when the guard skipped
// the update) so a `returning` clause can project it.
func (e *DMLExecutor) applyConflictUpdate(
	view table.View,
	schema []string,
	metas []table.ColumnMeta,
	pk *pkIndex,
	uniqueBatch map[string]map[string]int,
	pendingUpdated *map[page.RowID][]any,
	newRows [][]any,
	conflict *conflict,
	proposed []any,
	assignments []prql.Assignment,
	where prql.Expr,
	params []any,
	checks []checkPredicate,
	state *conflictUpdateState,
	cellUpdates *[]table.CellUpdate,
) (int64, []any, error) {
	if !state.resolved {
		targets, err := resolveConflictTargets(schema, metas, assignments)
		if err != nil {
			return 0, nil, err
		}
		state.targets = targets
		state.skipExistingRead = canSkipExistingRowRead(
			view, metas, targets, where, checks, state.hasChildFKs, state.hasReturning,
		)
		state.resolved = true
	}

	if conflict.batchIdx < 0 && state.skipExistingRead {
		state.excluded.Values = proposed
		state.evalCtx.Tuple = nil
		state.evalCtx.Excluded = &state.excluded
		state.evalCtx.Params = params
		evalCtx := &state.evalCtx
		for _, target := range state.targets {
			newVal, err := exec.Eval(target.value, evalCtx)
			if err != nil {
				return 0, nil, err
			}
			converted, err := ValidateAndConvertUpdateValue(target.meta, newVal)
			if err != nil {
				return 0, nil, err
			}
			*cellUpdates = append(*cellUpdates, table.CellUpdate{
				RowID:  conflict.existingRowID,
				ColIdx: target.colIdx,
				NewVal: converted,
			})
		}
		return 1, nil, nil
	}

	var existing []any
	if conflict.batchIdx >= 0 {
		existing = newRows[conflict.batchIdx]
	} else if *pendingUpdated != nil {
		if prev, ok := (*pendingUpdated)[conflict.existingRowID]; ok {
			existing = prev
		}
	}
	if existing == nil && conflict.batchIdx < 0 {
		row, err := view.RowAt(conflict.existingRowID)
		if err != nil {
			return 0, nil, err
		}
		existing = row
	}

	state.existing.RowID = conflict.existingRowID
	state.existing.Values = existing
	state.excluded.Values = proposed
	state.evalCtx.Tuple = &state.existing
	state.evalCtx.Excluded = &state.excluded
	state.evalCtx.Params = params
	evalCtx := &state.evalCtx

	// The guard gates the whole update: a false or NULL result leaves the
	// existing row untouched and does not count as an affected row.
	if where != nil {
		v, err := exec.Eval(where, evalCtx)
		if err != nil {
			return 0, nil, err
		}
		if v == nil {
			return 0, nil, nil
		}
		ok, isBool := v.(bool)
		if !isBool {
			return 0, nil, fmt.Errorf(
				"%w: on conflict where did not evaluate to a boolean",
				exec.ErrInvalidOperation,
			)
		}
		if !ok {
			return 0, nil, nil
		}
	}

	// resulting mirrors the row after the assignments, so CHECK predicates see
	// the post-update values rather than the pre-update ones.
	var oldBatchCopy []any
	if conflict.batchIdx >= 0 {
		oldBatchCopy = append([]any(nil), existing...)
	}
	resulting := append([]any(nil), existing...)
	for _, target := range state.targets {
		newVal, err := exec.Eval(target.value, evalCtx)
		if err != nil {
			return 0, nil, err
		}
		converted, err := ValidateAndConvertUpdateValue(target.meta, newVal)
		if err != nil {
			return 0, nil, err
		}
		resulting[target.colIdx] = converted
		if conflict.batchIdx < 0 {
			*cellUpdates = append(*cellUpdates, table.CellUpdate{
				RowID:  conflict.existingRowID,
				ColIdx: target.colIdx,
				NewVal: converted,
			})
		}
	}
	if err := evalChecks(checks, resulting, params); err != nil {
		return 0, nil, err
	}
	if conflict.batchIdx >= 0 {
		copy(existing, resulting)
		pk.updateBatch(conflict.batchIdx, oldBatchCopy, existing)
		if err := e.updateUniqueBatch(view, uniqueBatch, oldBatchCopy, existing, conflict.batchIdx); err != nil {
			return 0, nil, err
		}
	} else {
		if *pendingUpdated == nil {
			*pendingUpdated = make(map[page.RowID][]any)
		}
		(*pendingUpdated)[conflict.existingRowID] = resulting
	}
	return 1, resulting, nil
}
