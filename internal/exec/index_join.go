package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

// indexJoinRatio is the crossover for choosing an index nested-loop join over a
// hash join: the inner table must be at least this many times larger than the
// estimated outer row count. An index probe costs a few random page reads while a
// hash build costs a clone and an insert per inner row, so probing is worth it
// only when it is done far fewer times than the build.
const indexJoinRatio = 10

// IndexJoinOperator evaluates an equi-join by probing the inner table's index
// once per outer row, so it never materializes the inner relation: an inner table
// of N rows that a hash join would scan and clone is instead touched only at the
// rows the outer side matches. It supports INNER and LEFT joins; a RIGHT or FULL
// join needs the whole inner set and stays on the hash path.
//
// The join's inner key columns must be the leading columns of an index on the
// inner view, in order. A single key probes an exact single-column key; several
// keys probe the leading prefix of a multi-column index, or its exact composite
// key when the keys cover every index column. The operator re-verifies every
// candidate against the full key, because a leading-prefix probe and the
// workspace overlay can both over-return.
//
// The inner view's projection comes from the Inner scan's Project, so a candidate
// decodes only the columns the join condition and its consumers read; every key
// column is among them, since the condition reads it.
type IndexJoinOperator struct {
	Outer      Operator
	Inner      *TableScanOperator
	InnerTable string
	Side       string
	schema     []string

	// Sessions, when set, is the query's read-session set: the probe reads the
	// inner view through its shared read session, so the scan that streams the
	// outer side and the probe of a self-join hold one read lock between them and
	// the probe never re-enters the table's read lock.
	Sessions *table.SessionSet

	view table.View
	// probeView is view read through the read session (Sessions.Bind(view)) when
	// a session set is present, else view itself.
	probeView table.View
	indexName string
	// keys are the probe keys in the index's leading-column order: keys[i]'s
	// inner column is the index's i-th column.
	keys []joinKey
	// keyMetas[i] types the encoding of keys[i]'s inner column.
	keyMetas []index.KeyMeta
	// exactKey is true when keys cover every index column, so the probe is an
	// exact composite key rather than a leading-prefix range.
	exactKey bool
	residual prql.Expr
	params   []any
	// project is the inner view's column projection, wired from the inner scan;
	// nil means decode every column.
	project []bool

	outerWidth int
	innerWidth int

	currentOuter *Tuple
	candidates   []page.RowID
	cursor       int
	matched      bool

	// probes and candidatesDecoded are the explain-analyze counters: one probe
	// per outer row, one decode per candidate row.
	probes            int64
	candidatesDecoded int64

	probeVals []any
	// keyBuf and hiBuf back the encoded probe bounds, reused across probes so a
	// probe allocates no key bytes.
	keyBuf []byte
	hiBuf  []byte
	// decodeBuf is the reusable buffer a candidate row decodes into, so a probe
	// that returns many candidates allocates one slice, not one per candidate.
	decodeBuf []any
	evalBuf   []any
	combined  Tuple
	evalCtx   EvalContext
}

// NewIndexJoinOperator creates an IndexJoinOperator over the given probe keys,
// which must already be ordered so that keys[i]'s inner column is the index's
// i-th column. indexName must be an index on the inner view whose leading columns
// are those inner key columns.
func NewIndexJoinOperator(
	outer Operator,
	inner *TableScanOperator,
	innerTable string,
	indexName string,
	keys []joinKey,
	residual prql.Expr,
	side string,
	params []any,
) (*IndexJoinOperator, error) {
	if outer == nil || inner == nil || inner.table == nil {
		return nil, errors.New("index join requires both operators over a table")
	}
	if len(keys) == 0 {
		return nil, errors.New("index join requires at least one key")
	}
	normalizedSide := strings.ToLower(side)
	if normalizedSide == "" {
		normalizedSide = "inner"
	}
	switch normalizedSide {
	case "inner", "left":
	default:
		return nil, fmt.Errorf("index join supports inner and left sides, got %q", side)
	}

	outerSchema := outer.Schema()
	innerSchema := inner.table.Schema()
	meta := inner.table.ColumnMeta()
	keyMetas := make([]index.KeyMeta, len(keys))
	for i, k := range keys {
		if k.outerIdx < 0 || k.outerIdx >= len(outerSchema) {
			return nil, fmt.Errorf("index join outer key index %d is out of range", k.outerIdx)
		}
		if k.innerIdx < 0 || k.innerIdx >= len(innerSchema) {
			return nil, fmt.Errorf("index join inner key index %d is out of range", k.innerIdx)
		}
		if k.innerIdx >= len(meta) {
			return nil, fmt.Errorf("index join inner key index %d has no column metadata", k.innerIdx)
		}
		keyMetas[i] = meta[k.innerIdx].KeyMeta()
	}
	idxMeta, found := findIndex(inner.table, indexName)
	if !found {
		return nil, fmt.Errorf("index join has no index %q on the inner view", indexName)
	}
	if len(idxMeta.Columns) < len(keys) {
		return nil, fmt.Errorf("index join index %q has fewer columns than the key", indexName)
	}
	for i, k := range keys {
		if !strings.EqualFold(innerSchema[k.innerIdx], idxMeta.Columns[i]) {
			return nil, fmt.Errorf(
				"index join index %q column %d (%q) is not inner key column %q",
				indexName, i, idxMeta.Columns[i], innerSchema[k.innerIdx],
			)
		}
		if !sameKeyType(k.outerType, k.innerType) {
			return nil, fmt.Errorf(
				"index join key %d has mismatched types (%s vs %s)",
				i, k.outerType, k.innerType,
			)
		}
	}
	// The keys cover every index column exactly when their count matches, so the
	// probe is an exact composite key; otherwise it is a leading-prefix range.
	exactKey := len(keys) == len(idxMeta.Columns)

	combined := make([]string, 0, len(outerSchema)+len(innerSchema))
	combined = append(combined, outerSchema...)
	for _, col := range innerSchema {
		if strings.Contains(col, ".") {
			combined = append(combined, col)
		} else {
			combined = append(combined, innerTable+"."+col)
		}
	}

	return &IndexJoinOperator{
		Outer:      outer,
		Inner:      inner,
		InnerTable: innerTable,
		Side:       normalizedSide,
		schema:     combined,
		view:       inner.table,
		probeView:  inner.table,
		indexName:  indexName,
		keys:       keys,
		keyMetas:   keyMetas,
		exactKey:   exactKey,
		residual:   residual,
		params:     params,
		project:    inner.Project,
		outerWidth: len(outerSchema),
		innerWidth: len(innerSchema),
		probeVals:  make([]any, len(keys)),
	}, nil
}

func (op *IndexJoinOperator) Init(ctx context.Context) error {
	if err := op.Outer.Init(ctx); err != nil {
		return err
	}
	op.evalCtx = EvalContext{Params: op.params}
	op.probeView = op.view
	if op.Sessions != nil {
		op.probeView = op.Sessions.Bind(op.view)
	}
	// Close nils the reusable probe buffer; restore it so a re-Init after Close
	// (the plan cache re-Inits a cached plan on every execution) can probe again.
	if len(op.probeVals) != len(op.keys) {
		op.probeVals = make([]any, len(op.keys))
	}
	op.currentOuter = nil
	op.candidates = op.candidates[:0]
	op.cursor = 0
	op.matched = false
	op.probes = 0
	op.candidatesDecoded = 0
	return nil
}

func (op *IndexJoinOperator) Next(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}

		if op.currentOuter == nil {
			outerTup, err := op.Outer.Next(ctx)
			if errors.Is(err, io.EOF) {
				return nil, io.EOF
			}
			if err != nil {
				return nil, err
			}
			// The outer iterator is not advanced while this row drives the probe, so
			// its borrowed tuple stays valid and need not be copied.
			op.currentOuter = outerTup
			op.matched = false
			op.cursor = 0
			if err := op.probe(ctx); err != nil {
				return nil, err
			}
		}

		for op.cursor < len(op.candidates) {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			rowID := op.candidates[op.cursor]
			op.cursor++

			values, err := op.probeView.RowAtProjectedInto(op.decodeBuf, rowID, op.project)
			if err != nil {
				continue // stale entry; the tree and heap are kept in sync by DML
			}
			op.decodeBuf = values
			op.candidatesDecoded++
			// The index can over-return: a composite leading-prefix probe widens
			// the range, and a staged overlay row's key may have moved. Re-verify
			// every key column, not just the leading one.
			keyMatches := true
			for _, k := range op.keys {
				if !valuesEqual(values[k.innerIdx], op.currentOuter.Values[k.outerIdx]) {
					keyMatches = false
					break
				}
			}
			if !keyMatches {
				continue
			}

			combined := op.combine(op.currentOuter, &Tuple{RowID: rowID, Values: values})
			if op.residual != nil {
				op.evalCtx.Tuple = combined
				res, err := Eval(op.residual, &op.evalCtx)
				if err != nil {
					return nil, err
				}
				if b, isBool := res.(bool); !isBool || !b {
					continue
				}
			}
			op.matched = true
			return combined, nil
		}

		// No (further) inner match for this outer tuple.
		if op.Side == "left" && !op.matched {
			combined := op.combine(op.currentOuter, nil)
			op.currentOuter = nil
			return combined, nil
		}
		op.currentOuter = nil
	}
}

// probe resolves the candidate RowIDs for the current outer row's key through the
// inner index. A NULL in any key column or an unencodable value yields no
// candidates.
func (op *IndexJoinOperator) probe(ctx context.Context) error {
	op.probes++
	op.candidates = op.candidates[:0]
	for i, k := range op.keys {
		val := op.currentOuter.Values[k.outerIdx]
		if isNullValue(val) {
			return nil
		}
		op.probeVals[i] = val
	}
	low, high, highIncl, ok, err := op.probeBounds()
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	tree := op.probeView.IndexTree(op.indexName)
	if tree == nil {
		return nil
	}
	rowIDs, err := tree.LookupRangeInto(op.candidates[:0], low, high, true, highIncl)
	if err != nil {
		return err
	}
	rowIDs, err = mergeStagedCandidates(op.view, op.indexName, low, high, true, highIncl, rowIDs)
	if err != nil {
		return err
	}
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.candidates = rowIDs
	return nil
}

// probeBounds returns the encoded-key range an equality probe on the inner key
// columns selects. An exact key is its own inclusive bound; a leading prefix on a
// multi-column index is a half-open range. ok is false when a key value is NULL
// (excluded from the index by contract); an error is returned when a value has no
// encoding for its column, which the same-type eligibility rule makes a bug.
func (op *IndexJoinOperator) probeBounds() (low, high []byte, highIncl, ok bool, err error) {
	if op.exactKey {
		key, encOK, encErr := index.EncodeCompositeIndexKeyInto(op.keyBuf[:0], op.keyMetas, op.probeVals)
		if encErr != nil {
			return nil, nil, false, false, encErr
		}
		if !encOK {
			return nil, nil, false, false, nil
		}
		op.keyBuf = key
		return key, key, true, true, nil
	}
	lo, hi, encOK, encErr := index.CompositePrefixBoundsValuesInto(
		op.keyBuf[:0], op.hiBuf[:0], op.keyMetas, op.probeVals,
	)
	if encErr != nil {
		return nil, nil, false, false, encErr
	}
	if !encOK {
		return nil, nil, false, false, nil
	}
	op.keyBuf = lo
	op.hiBuf = hi
	return lo, hi, false, true, nil
}

// combine builds one output row into the reusable buffer: the outer values
// followed by the inner values, with NULLs for a missing inner side. The
// returned tuple is borrowed: it is valid only until the next call, and a
// consumer that retains it must Clone it.
func (op *IndexJoinOperator) combine(outer, inner *Tuple) *Tuple {
	return combineJoinRows(&op.evalBuf, &op.combined, outer, inner, op.outerWidth, op.innerWidth)
}

func (op *IndexJoinOperator) Close() error {
	op.currentOuter = nil
	op.candidates = nil
	op.probeView = nil
	op.probeVals = nil
	op.keyBuf = nil
	op.hiBuf = nil
	op.decodeBuf = nil
	op.evalBuf = nil
	op.combined = Tuple{}
	return op.Outer.Close()
}

func (op *IndexJoinOperator) Schema() []string {
	return op.schema
}

// indexJoinPlan is the chosen index nested-loop join: the inner scan, the index
// to probe, and the probe keys reordered to the index's leading columns.
type indexJoinPlan struct {
	inner     *TableScanOperator
	indexName string
	keys      []joinKey
}

// indexJoinCandidate reports whether an index nested-loop join applies and is
// expected to beat a hash join: a conjunction of cross-side equalities whose
// inner columns are the leading columns of one index on the inner view, an inner
// or left side, an inner plain scan, and an outer row estimate small enough that
// one index probe per outer row costs less than building a hash table over the
// inner relation.
func indexJoinCandidate(
	outer, inner Operator,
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
	outerRows, bounded := estimateRows(outer)
	if !bounded || outerRows*indexJoinRatio > scan.table.RowCount() {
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
