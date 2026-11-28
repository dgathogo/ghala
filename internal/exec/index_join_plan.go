package exec

import (
	"strings"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// indexJoinPlan is the chosen index nested-loop join: the inner scan, the index
// to probe, and the probe keys reordered to the index's leading columns.
type indexJoinPlan struct {
	inner     *TableScanOperator
	indexName string
	keys      []joinKey
}

// indexJoinCandidate reports whether an index nested-loop join applies: a
// conjunction of cross-side equalities whose inner columns are the leading
// columns of one index on the inner view, an inner or left side, and an inner
// plain scan. It reports structural feasibility only; the caller prices the probe
// against the hash build the equi-join would otherwise use (T4.1), so a large
// outer probing a small indexed inner hashes instead.
func indexJoinCandidate(
	inner Operator,
	keys []joinKey,
	side string,
) (indexJoinPlan, bool) {
	if len(keys) == 0 {
		return indexJoinPlan{}, false
	}
	switch strings.ToLower(side) {
	case "", "inner", "left":
	default:
		return indexJoinPlan{}, false
	}
	scan, isScan := inner.(*TableScanOperator)
	if !isScan || scan.table == nil {
		return indexJoinPlan{}, false
	}
	indexName, probe, ok := matchCompositeIndex(scan.table, keys)
	if !ok {
		return indexJoinPlan{}, false
	}
	// The index stores keys encoded by the inner column's declared type, so the
	// probe is faithful only when both sides share a known type. A cross-type
	// equality (int vs float, text vs timestamp) can compare equal under
	// CompareValues' coercion while encoding to different keys, which would
	// silently drop matches; those joins keep the hash join.
	for _, k := range probe {
		if !sameKeyType(k.outerType, k.innerType) {
			return indexJoinPlan{}, false
		}
	}
	// The key columns must survive the inner scan's projection so each candidate
	// can be re-verified; the planner marks them, since the condition reads them.
	if !projectionCoversKeys(scan.Project, probe) {
		return indexJoinPlan{}, false
	}
	return indexJoinPlan{inner: scan, indexName: indexName, keys: probe}, true
}

// rangeJoinCandidate reports whether a range index nested-loop join applies: a
// single cross-side range whose inner column is the leading column of one index
// on the inner view, an inner or left side, an inner plain scan, and an outer row
// estimate small enough that one index probe per outer row is worth it. The
// caller prices the probe against the nested loop (T4.1); the ratio guard below
// bounds the outer so a range probe never scans the inner per outer row.
//
// The guard is necessary but not sufficient: a range probe decodes every
// candidate, and a decode costs more than the nested loop's per-pair evaluation,
// so a *wide* range (one matching most of the inner) is a constant-factor loss
// even though it is not asymptotically worse. Without a selectivity estimate
// (Phase 5) the planner cannot tell a selective range from a wide one, so the
// ratio guard admits both; a selective range — the OLTP shape — wins by the
// index descent, and a wide one is bounded by the nested loop's own O(outer×inner)
// work. Phase 5's per-index distinct-key counts are what make the choice exact.
func rangeJoinCandidate(
	outer, inner Operator,
	key joinKey,
	side string,
) (indexJoinPlan, bool) {
	switch strings.ToLower(side) {
	case "", "inner", "left":
	default:
		return indexJoinPlan{}, false
	}
	scan, isScan := inner.(*TableScanOperator)
	if !isScan || scan.table == nil {
		return indexJoinPlan{}, false
	}
	outerRows, bounded := estimateRows(outer)
	if !bounded || outerRows*indexJoinRatio > scan.table.RowCount() {
		return indexJoinPlan{}, false
	}
	indexName, probe, ok := matchCompositeIndex(scan.table, []joinKey{key})
	if !ok {
		return indexJoinPlan{}, false
	}
	if !sameKeyType(key.outerType, key.innerType) {
		return indexJoinPlan{}, false
	}
	if !projectionCoversKeys(scan.Project, probe) {
		return indexJoinPlan{}, false
	}
	return indexJoinPlan{inner: scan, indexName: indexName, keys: probe}, true
}

// rangeJoinKey splits a join condition into a single cross-side range predicate
// and the remaining conjuncts. ok is false when the condition has no cross-side
// range or more than one, in which case the caller keeps the nested-loop join:
// the index serves one range, so a second would have to be re-verified per
// candidate and the choice of which to probe is not decidable without statistics.
func rangeJoinKey(
	on prql.Expr,
	outerWidth, innerWidth int,
) (key joinKey, op token.Type, residual prql.Expr, ok bool) {
	var rest []prql.Expr
	for _, c := range flattenAnd(on) {
		k, o, isRange := crossSideRange(c, outerWidth, innerWidth)
		if !isRange {
			rest = append(rest, c)
			continue
		}
		if ok {
			return joinKey{}, 0, nil, false
		}
		key, op, ok = k, o, true
	}
	if !ok {
		return joinKey{}, 0, nil, false
	}
	return key, op, andAll(rest), true
}

// crossSideRange reports whether e is a range comparison between one outer and
// one inner scalar column, returning the key and the operator such that
// `outer OP inner`.
func crossSideRange(e prql.Expr, outerWidth, innerWidth int) (key joinKey, op token.Type, ok bool) {
	bin, isBinary := e.(*prql.Binary)
	if !isBinary {
		return joinKey{}, 0, false
	}
	switch bin.Op {
	case token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
	default:
		return joinKey{}, 0, false
	}
	left, leftOK := columnRefKey(bin.Left)
	right, rightOK := columnRefKey(bin.Right)
	if !leftOK || !rightOK {
		return joinKey{}, 0, false
	}
	switch {
	case isOuterColumn(left.Index, outerWidth) && isInnerColumn(right.Index, outerWidth, innerWidth):
		return joinKey{
			outerIdx:  left.Index,
			innerIdx:  right.Index - outerWidth,
			outerType: left.Type,
			innerType: right.Type,
		}, bin.Op, true
	case isOuterColumn(right.Index, outerWidth) && isInnerColumn(left.Index, outerWidth, innerWidth):
		return joinKey{
			outerIdx:  right.Index,
			innerIdx:  left.Index - outerWidth,
			outerType: right.Type,
			innerType: left.Type,
		}, flipRangeOp(bin.Op), true
	default:
		return joinKey{}, 0, false
	}
}

// flipRangeOp mirrors a range operator so `a OP b` becomes `b OP' a`.
func flipRangeOp(op token.Type) token.Type {
	switch op {
	case token.TokenLt:
		return token.TokenGt
	case token.TokenLte:
		return token.TokenGte
	case token.TokenGt:
		return token.TokenLt
	case token.TokenGte:
		return token.TokenLte
	}
	return op
}

// trailingRangeKey extracts a single cross-side range on the index's next column
// from an equality join's residual, so the probe narrows to the range instead of
// returning every row for the equality prefix and filtering the range per
// candidate. keyCount is the number of equality keys, so the next column is
// idxColumns[keyCount]; col is that column's index in innerSchema. ok is false
// when there is no such range, or more than one, in which case the range stays in
// the residual and is re-verified per candidate.
func trailingRangeKey(
	residual prql.Expr,
	keyCount int,
	idxColumns, innerSchema []string,
	outerWidth, innerWidth int,
) (key joinKey, op token.Type, col int, ok bool) {
	if residual == nil || keyCount >= len(idxColumns) {
		return joinKey{}, 0, -1, false
	}
	col = indexOfColumn(innerSchema, idxColumns[keyCount])
	if col < 0 {
		return joinKey{}, 0, -1, false
	}
	for _, c := range flattenAnd(residual) {
		k, o, isRange := crossSideRange(c, outerWidth, innerWidth)
		if !isRange || k.innerIdx != col {
			continue
		}
		if ok {
			return joinKey{}, 0, -1, false // more than one range on the tail
		}
		key, op, ok = k, o, true
	}
	if !ok {
		return joinKey{}, 0, -1, false
	}
	return key, op, col, true
}

// matchCompositeIndex finds a value index whose leading columns, in order, are
// the join's inner key columns, and returns the keys reordered to that order. It
// prefers an index the keys cover exactly — a single composite-key lookup — over
// one they only prefix. ok is false when no single index's leading columns
// contain every key.
func matchCompositeIndex(view table.View, keys []joinKey) (name string, probe []joinKey, ok bool) {
	if view == nil {
		return "", nil, false
	}
	schema := view.Schema()
	var (
		bestName  string
		bestProbe []joinKey
		found     bool
	)
	for _, idx := range view.Indexes() {
		if idx.IsText || len(idx.Columns) < len(keys) {
			continue
		}
		ordered, orderedOK := orderKeysForIndex(keys, schema, idx.Columns)
		if !orderedOK {
			continue
		}
		if len(keys) == len(idx.Columns) {
			return idx.Name, ordered, true
		}
		if !found {
			bestName, bestProbe, found = idx.Name, ordered, true
		}
	}
	return bestName, bestProbe, found
}

// orderKeysForIndex reorders keys so that keys[i]'s inner column is cols[i], for
// the first len(keys) index columns. ok is false when a key has no match among
// those leading columns or two keys would claim the same one.
func orderKeysForIndex(keys []joinKey, schema, cols []string) ([]joinKey, bool) {
	probe := make([]joinKey, len(keys))
	used := make([]bool, len(keys))
	for i := range keys {
		found := -1
		for j := range keys {
			if used[j] {
				continue
			}
			inner := keys[j].innerIdx
			if inner < 0 || inner >= len(schema) {
				continue
			}
			if strings.EqualFold(schema[inner], cols[i]) {
				found = j
				break
			}
		}
		if found < 0 {
			return nil, false
		}
		used[found] = true
		probe[i] = keys[found]
	}
	return probe, true
}

// projectionCoversKeys reports whether the inner scan's projection keeps every
// key column. A nil projection decodes every column, so it covers everything.
func projectionCoversKeys(project []bool, keys []joinKey) bool {
	if project == nil {
		return true
	}
	for _, k := range keys {
		if k.innerIdx < 0 || k.innerIdx >= len(project) || !project[k.innerIdx] {
			return false
		}
	}
	return true
}

// projectionKeyCovered reports whether the inner scan's projection selects only
// key columns, so a candidate's inner values are the outer key values and no base
// row need be decoded. A nil projection decodes every column, so it is not
// key-covered.
func projectionKeyCovered(project []bool, keys []joinKey) bool {
	if project == nil {
		return false
	}
	for i, selected := range project {
		if !selected {
			continue
		}
		isKey := false
		for _, k := range keys {
			if k.innerIdx == i {
				isKey = true
				break
			}
		}
		if !isKey {
			return false
		}
	}
	return true
}

// projectionIndexCovered reports whether the inner scan's projection selects
// only columns of the probed index, so a candidate's inner values can be built
// from the outer key values and the index key bytes without a base-row decode.
// A nil projection decodes every column, so it is not index-covered.
func projectionIndexCovered(project []bool, indexCols, schema []string) bool {
	if project == nil {
		return false
	}
	for i, selected := range project {
		if !selected {
			continue
		}
		if i >= len(schema) || indexOfColumn(indexCols, schema[i]) < 0 {
			return false
		}
	}
	return true
}

// indexOfColumn returns the index of name in schema, case-insensitively, or -1.
func indexOfColumn(schema []string, name string) int {
	for i, col := range schema {
		if strings.EqualFold(col, name) {
			return i
		}
	}
	return -1
}

// keyCoveredValueSafe reports whether every column in metas has a key encoding
// that preserves the stored value, so a key-covered probe that reads a value from
// the outer tuple or the leaf key returns the base row's value. The double key
// normalizes -0.0 to +0.0 and the timestamptz key drops the UTC offset (the
// offset is not part of key identity), so neither is value-safe.
func keyCoveredValueSafe(metas []index.KeyMeta) bool {
	for _, m := range metas {
		if !keyCoveredValueSafeType(m.TypeID) {
			return false
		}
	}
	return true
}

// keyCoveredValueSafeType reports whether a column of type id has a key encoding
// that preserves the stored value.
func keyCoveredValueSafeType(id encoding.TypeID) bool {
	return id != encoding.TypeDouble && id != encoding.TypeTimestampTZ
}

// findIndex returns the metadata of the value index named name, or ok=false.
func findIndex(view table.View, name string) (table.IndexMeta, bool) {
	for _, idx := range view.Indexes() {
		if idx.Name == name {
			return idx, true
		}
	}
	return table.IndexMeta{}, false
}

// sameKeyType reports whether an index probe can encode the outer key value with
// the inner column's key type without changing its equality class. The index
// stores keys encoded by the inner column's declared type, so the probe is
// faithful only when both sides share a known type. A cross-type equality (int vs
// float, text vs timestamp) can compare equal under CompareValues' coercion while
// encoding to different keys, so it must not use the index join.
func sameKeyType(outer, inner prql.Type) bool {
	return outer != prql.TypeUnknown && outer == inner
}
