package table

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/page"
)

// PrimaryKeyKey encodes a row's primary-key values (at the given column
// indices) as a map key. The values are normalized by the statement executor,
// so a type-tagged encoding is unambiguous. A single-column key is encoded
// directly, without a strings.Builder: it is the hot path for an autoincrement
// primary key, where the key is built once per row per lookup.
func PrimaryKeyKey(row []any, cols []int) string {
	if len(cols) == 1 {
		if s, ok := singleKey(valueAt(row, cols[0])); ok {
			return s
		}
	}
	var sb strings.Builder
	for _, i := range cols {
		appendKeyValue(&sb, valueAt(row, i))
	}
	return sb.String()
}

// singleKey encodes a single-column key without a strings.Builder, returning
// ok=false for types that need the general encoder. The tags match
// appendKeyValue's, so a value is distinct from every other type's value. The
// fixed-width scalar encodings are injective, which is all a map key needs.
func singleKey(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case int64:
		var buf [9]byte
		buf[0] = 'i'
		binary.BigEndian.PutUint64(buf[1:], uint64(x))
		return string(buf[:]), true
	case float64:
		var buf [9]byte
		buf[0] = 'f'
		binary.BigEndian.PutUint64(buf[1:], math.Float64bits(x))
		return string(buf[:]), true
	case bool:
		if x {
			return "b1\x00", true
		}
		return "b0\x00", true
	}
	return "", false
}

// valueAt returns row[i], or nil when the row is shorter than the column index.
func valueAt(row []any, i int) any {
	if i < len(row) {
		return row[i]
	}
	return nil
}

// appendKeyValue writes a type-tagged, length-delimited encoding of v, so a
// composite key cannot be confused by a value that contains the delimiter.
func appendKeyValue(sb *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		sb.WriteByte('n')
	case int64:
		sb.WriteByte('i')
		sb.WriteString(strconv.FormatInt(x, 10))
	case float64:
		sb.WriteByte('f')
		sb.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
	case bool:
		sb.WriteByte('b')
		if x {
			sb.WriteByte('1')
		} else {
			sb.WriteByte('0')
		}
	case string:
		sb.WriteByte('s')
		sb.WriteString(strconv.Itoa(len(x)))
		sb.WriteByte(':')
		sb.WriteString(x)
	case []byte:
		sb.WriteByte('x')
		sb.WriteString(strconv.Itoa(len(x)))
		sb.WriteByte(':')
		sb.Write(x)
	default:
		// Rare key types (temporal, UUID, composite) keep the original
		// type-and-value encoding; the type tag keeps it unambiguous.
		sb.WriteByte('?')
		fmt.Fprintf(sb, "%T\x00%v", v, v)
	}
	sb.WriteByte(0)
}

// primaryKeyCols returns the indices of the primary-key columns.
func primaryKeyCols(metas []ColumnMeta) []int {
	var cols []int
	for i := range metas {
		if metas[i].IsPrimary {
			cols = append(cols, i)
		}
	}
	return cols
}

// LookupPrimaryKey returns the RowID of the merged row whose primary-key
// columns equal row's values, and whether such a row exists. The first call
// indexes the committed rows once; later calls are O(1), so a transaction of N
// insert statements does not rescan the accumulated staged rows.
func (w *workspaceView) LookupPrimaryKey(row []any) (page.RowID, bool, error) {
	return w.tw.lookupPrimaryKey(row)
}

func (tw *tableWorkspace) hasPKCommitted() bool {
	return tw.pkCommitted != nil || tw.pkIntCommitted != nil
}

func (tw *tableWorkspace) hasPKKeys() bool {
	return tw.pkKeys != nil || tw.pkIntKeys != nil
}

func (tw *tableWorkspace) singleIntKey(row []any) (int64, bool) {
	col := tw.pkSingleIntCol
	if col < 0 || col >= len(row) {
		return 0, false
	}
	v, ok := row[col].(int64)
	return v, ok
}

func (tw *tableWorkspace) recordStagedPK(row []any, id page.RowID) {
	if tw.pkIntKeys != nil {
		if k, ok := tw.singleIntKey(row); ok {
			tw.pkIntKeys[k] = id
			return
		}
	}
	if tw.pkKeys != nil {
		tw.pkKeys[PrimaryKeyKey(row, tw.ensurePKCols())] = id
	}
}

func (tw *tableWorkspace) dropStagedPK(row []any, self page.RowID) {
	if tw.pkIntKeys != nil {
		if k, ok := tw.singleIntKey(row); ok {
			if id, exists := tw.pkIntKeys[k]; exists && id == self {
				delete(tw.pkIntKeys, k)
			}
			return
		}
	}
	if tw.pkKeys != nil {
		key := PrimaryKeyKey(row, tw.ensurePKCols())
		if id, ok := tw.pkKeys[key]; ok && id == self {
			delete(tw.pkKeys, key)
		}
	}
}

func (tw *tableWorkspace) lookupStagedPK(row []any) (page.RowID, bool) {
	if tw.pkIntKeys != nil {
		if k, ok := tw.singleIntKey(row); ok {
			id, found := tw.pkIntKeys[k]
			return id, found
		}
	}
	if tw.pkKeys != nil {
		id, found := tw.pkKeys[PrimaryKeyKey(row, tw.ensurePKCols())]
		return id, found
	}
	return 0, false
}

func (tw *tableWorkspace) lookupPrimaryKey(row []any) (page.RowID, bool, error) {
	pkCols := tw.ensurePKCols()
	if len(pkCols) == 0 {
		return 0, false, nil
	}
	// Fast path: when pkCommitted has not been built yet (e.g. autocommit
	// single-row inserts), probe the base table's live primary-key B+tree in
	// O(log N) instead of scanning the entire table into pkCommitted.
	if !tw.hasPKCommitted() {
		if id, found, handled, err := tw.lookupPrimaryKeyViaTree(row); err != nil || handled {
			return id, found, err
		}
	}
	if err := tw.ensurePKIndex(); err != nil {
		return 0, false, err
	}
	if id, ok := tw.lookupStagedPK(row); ok {
		return id, true, nil
	}
	// A committed row the transaction patched carries its new key in pkKeys, so
	// its stale committed key is skipped here; a hidden row is deleted.
	if tw.pkIntCommitted != nil {
		if k, ok := tw.singleIntKey(row); ok {
			if id, found := tw.pkIntCommitted[k]; found && !tw.hidden(id) {
				if _, patched := tw.patches[id]; !patched {
					return id, true, nil
				}
			}
			return 0, false, nil
		}
	}
	if tw.pkCommitted != nil {
		key := PrimaryKeyKey(row, pkCols)
		if id, ok := tw.pkCommitted[key]; ok && !tw.hidden(id) {
			if _, patched := tw.patches[id]; !patched {
				return id, true, nil
			}
		}
	}
	return 0, false, nil
}

func (tw *tableWorkspace) resolvePKIndex() (IndexMeta, bool) {
	if tw.pkIdxResolved {
		return tw.pkIdx, tw.pkIdxFound
	}
	tw.pkIdxResolved = true
	pkCols := tw.ensurePKCols()
	meta := tw.base.ColumnMeta()
	for _, idx := range tw.base.Indexes() {
		if idx.IsText || len(idx.Columns) != len(pkCols) || !idx.KeyUnique(meta) {
			continue
		}
		allPK := true
		for _, c := range idx.Columns {
			matched := false
			for _, p := range pkCols {
				if strings.EqualFold(meta[p].Name, c) {
					matched = true
					break
				}
			}
			if !matched {
				allPK = false
				break
			}
		}
		if allPK {
			tw.pkIdx = idx
			tw.pkIdxFound = true
			return idx, true
		}
	}
	return IndexMeta{}, false
}

// lookupPrimaryKeyViaTree checks staged/patched rows and probes the base
// table's live primary-key B+tree in O(log N). Returns handled=false when no
// live PK index exists or the key is not tree-encodable, so the caller falls
// back to ensurePKIndex.
func (tw *tableWorkspace) lookupPrimaryKeyViaTree(row []any) (page.RowID, bool, bool, error) {
	pkIdx, foundIdx := tw.resolvePKIndex()
	if !foundIdx {
		return 0, false, false, nil
	}
	tree := tw.base.IndexTree(pkIdx.Name)
	if tree == nil {
		return 0, false, false, nil
	}
	// Check staged/patched rows in O(1) via pkKeys without scanning tw.base,
	// then probe the committed PK B+tree in O(log N).
	if len(tw.staged) > 0 || len(tw.patches) > 0 {
		if !tw.hasPKKeys() {
			if err := tw.rebuildPKKeys(); err != nil {
				return 0, false, true, err
			}
		}
		if id, ok := tw.lookupStagedPK(row); ok {
			return id, true, true, nil
		}
	}
	if tw.deleteAll {
		return 0, false, true, nil
	}
	treeKey, encOK, err := IndexKeyForRowInto(tw.pkKeyBuf[:0], tw.base, tw.cat, pkIdx, row)
	if err != nil {
		return 0, false, false, err
	}
	tw.pkKeyBuf = treeKey
	if !encOK {
		return 0, false, false, nil
	}
	ids, err := tree.LookupRangeInto(tw.pkIDBuf[:0], treeKey, treeKey, true, true)
	if err != nil {
		return 0, false, false, err
	}
	tw.pkIDBuf = ids
	for _, id := range ids {
		if !tw.hidden(id) {
			if _, patched := tw.patches[id]; !patched {
				return id, true, true, nil
			}
		}
	}
	return 0, false, true, nil
}

// ensurePKIndex builds the committed primary-key index once and the staged
// index from the current staged state.
func (tw *tableWorkspace) ensurePKIndex() error {
	if tw.hasPKCommitted() {
		return nil
	}
	pkCols := tw.ensurePKCols()
	useInt := tw.pkSingleIntCol >= 0
	if useInt {
		tw.pkIntCommitted = make(map[int64]page.RowID)
		tw.pkCommitted = nil
	} else {
		tw.pkCommitted = make(map[string]page.RowID)
		tw.pkIntCommitted = nil
	}
	iter, err := tw.base.Scan()
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()
	for {
		r, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
		if useInt {
			if k, ok := tw.singleIntKey(r.Values); ok {
				tw.pkIntCommitted[k] = r.RowID
				continue
			}
			// Fallback to generic string map if a row value is not int64.
			tw.pkCommitted = make(map[string]page.RowID, len(tw.pkIntCommitted)+1)
			for ik, id := range tw.pkIntCommitted {
				tw.pkCommitted[PrimaryKeyKey([]any{ik}, []int{0})] = id
			}
			tw.pkIntCommitted = nil
			tw.pkSingleIntCol = -1
			useInt = false
		}
		tw.pkCommitted[PrimaryKeyKey(r.Values, pkCols)] = r.RowID
	}
	return tw.rebuildPKKeys()
}

// rebuildPKKeys re-indexes the staged inserts and patched committed rows by
// their current primary-key values, rejecting duplicate primary keys.
func (tw *tableWorkspace) rebuildPKKeys() error {
	pkCols := tw.ensurePKCols()
	if tw.pkSingleIntCol >= 0 {
		if err := tw.rebuildPKKeysInt(); err == nil {
			tw.pkKeys = nil
			return nil
		} else if errors.Is(err, ErrConstraintViolation) {
			return err
		}
		tw.pkIntKeys = nil
	}
	tw.pkIntKeys = nil
	tw.pkKeys = make(map[string]page.RowID)
	for _, s := range tw.staged {
		if s.dead {
			continue
		}
		k := PrimaryKeyKey(s.vals, pkCols)
		if existing, dup := tw.pkKeys[k]; dup && existing != s.rowID {
			return fmt.Errorf("%w: duplicate primary key", ErrConstraintViolation)
		}
		tw.pkKeys[k] = s.rowID
	}
	for id := range tw.patches {
		if tw.hidden(id) {
			continue
		}
		cur, err := tw.currentRow(id)
		if err != nil {
			return err
		}
		k := PrimaryKeyKey(cur, pkCols)
		if existing, dup := tw.pkKeys[k]; dup && existing != id {
			return fmt.Errorf("%w: duplicate primary key", ErrConstraintViolation)
		}
		tw.pkKeys[k] = id
	}
	return nil
}

var errNonIntPKKey = errors.New("non-int64 pk key")

func (tw *tableWorkspace) rebuildPKKeysInt() error {
	tw.pkIntKeys = make(map[int64]page.RowID, len(tw.staged)+len(tw.patches))
	for _, s := range tw.staged {
		if s.dead {
			continue
		}
		k, ok := tw.singleIntKey(s.vals)
		if !ok {
			return errNonIntPKKey
		}
		if existing, dup := tw.pkIntKeys[k]; dup && existing != s.rowID {
			return fmt.Errorf("%w: duplicate primary key", ErrConstraintViolation)
		}
		tw.pkIntKeys[k] = s.rowID
	}
	for id := range tw.patches {
		if tw.hidden(id) {
			continue
		}
		cur, err := tw.currentRow(id)
		if err != nil {
			return err
		}
		k, ok := tw.singleIntKey(cur)
		if !ok {
			return errNonIntPKKey
		}
		if existing, dup := tw.pkIntKeys[k]; dup && existing != id {
			return fmt.Errorf("%w: duplicate primary key", ErrConstraintViolation)
		}
		tw.pkIntKeys[k] = id
	}
	return nil
}

// validatePrimaryKeyUniqueness checks that no live staged or patched row shares
// a primary key with another live row (staged, patched, or unpatched committed).
func (tw *tableWorkspace) validatePrimaryKeyUniqueness() error {
	if len(tw.ensurePKCols()) == 0 {
		return nil
	}
	alreadyIndexed := tw.hasPKCommitted()
	if err := tw.ensurePKIndex(); err != nil {
		return err
	}
	if alreadyIndexed {
		if err := tw.rebuildPKKeys(); err != nil {
			return err
		}
	}
	for k, id := range tw.pkIntKeys {
		if committedID, ok := tw.pkIntCommitted[k]; ok && committedID != id && !tw.hidden(committedID) {
			if _, patched := tw.patches[committedID]; !patched {
				return fmt.Errorf("%w: duplicate primary key", ErrConstraintViolation)
			}
		}
	}
	for k, id := range tw.pkKeys {
		if committedID, ok := tw.pkCommitted[k]; ok && committedID != id && !tw.hidden(committedID) {
			if _, patched := tw.patches[committedID]; !patched {
				return fmt.Errorf("%w: duplicate primary key", ErrConstraintViolation)
			}
		}
	}
	return nil
}
