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
	"github.com/dgathogo/zenithdb/internal/prql/token"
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
	// rangeKey, when non-nil, makes the operator a range probe: a single
	// cross-side comparison (rangeOp) between rangeKey's outer and inner columns,
	// with the inner column the index's leading column. keys is empty then, and
	// exactKey is false.
	rangeKey *joinKey
	rangeOp  token.Type
	// indexColumnCount is the probed index's column count, so a range probe on a
	// composite index's leading column uses the escaped prefix bounds rather than
	// the raw single-column key.
	indexColumnCount int
	// uniqueKey is true when the equality keys cover a unique index, so the probe
	// yields at most one row: the join skips the dedup map and, over a committed
	// view, the per-candidate re-verification. It is the FK -> PK shape.
	uniqueKey bool
	// keyCovered is true when the probe is an exact composite key and the inner
	// scan's projection selects only key columns, so a candidate's inner values are
	// the outer key values and no base row need be decoded.
	keyCovered bool
	// keyCoveredPrefix is true when the probe is a leading prefix of a composite
	// index and the inner scan's projection selects only index columns, so a
	// candidate's inner values come from the outer key values and the index key
	// bytes: the prefix columns from the outer, the trailing index columns from the
	// leaf key. No base row need be decoded.
	keyCoveredPrefix bool
	// keyCoveredRange is true when a range probe's projection selects only
	// columns covered by the probed index, so candidates decode from leaf keys.
	keyCoveredRange bool
	rangeCovered    keyCoveredPlan
	// trailingCols is the inner column index of each projected index column beyond
	// the probe prefix, and trailingPos its position among the key's trailing
	// components. Both are empty when the projection selects only the prefix.
	trailingCols []int
	trailingPos  []int
	// trailingMetas types the key's trailing components, one per index column
	// beyond the prefix, so a candidate's trailing columns decode from the key.
	trailingMetas []index.KeyMeta
	// hasOverlay is set at Init when the inner view is a workspace overlay, whose
	// staged rows can move a key, so a unique probe still re-verifies and a
	// key-covered probe still decodes.
	hasOverlay bool
	residual   prql.Expr
	params     []any
	// project is the inner view's column projection, wired from the inner scan;
	// nil means decode every column.
	project []bool

	// tailKey, when non-nil, narrows a leading-prefix probe by a range on the
	// index's next column: the equality keys fix the escaped prefix and the tail
	// comparison bounds the next component, so a selective range decodes only its
	// matches instead of every row for the equality prefix. tailOp is the
	// comparison such that `outer OP inner`, as crossSideRange returns it.
	tailKey *joinKey
	tailOp  token.Type
	// tailMetas and tailVals are the equality key metas/values with the tail
	// column appended, so the probe encodes the exact (prefix, tail) key that
	// bounds the range. tailVals is reused across probes.
	tailMetas []index.KeyMeta
	tailVals  []any
	// prefixLen is the byte length of the equality prefix's escaped encoding, so a
	// key-covered prefix probe slices the trailing components from the leaf key even
	// when the probe's lower bound is the tail key.
	prefixLen int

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
	// keyBuf, prefixBuf, and hiBuf back the encoded probe bounds, reused across
	// probes so a probe allocates no key bytes.
	keyBuf    []byte
	prefixBuf []byte
	hiBuf     []byte
	// tailBuf and tailHiBuf back a trailing-range probe's encoded tail bounds,
	// reused across probes.
	tailBuf   []byte
	tailHiBuf []byte
	// decodeBuf is the reusable buffer a candidate row decodes into, so a probe
	// that returns many candidates allocates one slice, not one per candidate.
	decodeBuf   []any
	overflowBuf []byte
	// keyCoveredBuf backs a key-covered candidate's inner values, built from the
	// outer key values without a base decode; it is reused across candidates.
	keyCoveredBuf []any
	// trailingBuf backs a key-covered-prefix candidate's trailing index column
	// values, decoded from the leaf key; it is reused across candidates.
	trailingBuf []any
	// trailingScratch is the reusable destination for one candidate's decoded
	// trailing components, and trailingKeyScratch the reusable unescape buffer the
	// decoder grows across candidates.
	trailingScratch    []any
	trailingKeyScratch []byte
	// entries is the reusable key-carrying probe result for a key-covered prefix
	// probe.
	entries  []index.KeyEntry
	evalBuf  []any
	combined Tuple
	evalCtx  EvalContext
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
	return newIndexJoinOperator(outer, inner, innerTable, indexName, keys, 0, residual, side, params)
}

// NewRangeIndexJoinOperator creates an IndexJoinOperator over a single cross-side
// range predicate: key pairs the outer column with the inner column, and op is
// the comparison such that `outer OP inner`. indexName must be an index on the
// inner view whose leading column is key's inner column. The probe brackets the
// key range the comparison selects and re-verifies every candidate.
func NewRangeIndexJoinOperator(
	outer Operator,
	inner *TableScanOperator,
	innerTable string,
	indexName string,
	key joinKey,
	op token.Type,
	residual prql.Expr,
	side string,
	params []any,
) (*IndexJoinOperator, error) {
	switch op {
	case token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
	default:
		return nil, fmt.Errorf("range index join requires a range operator, got %v", op)
	}
	return newIndexJoinOperator(outer, inner, innerTable, indexName, []joinKey{key}, op, residual, side, params)
}

// newIndexJoinOperator is the shared constructor for the equality and range index
// joins. rangeOp is 0 for an equality probe; a non-zero rangeOp makes keys[0] a
// range key.
func newIndexJoinOperator(
	outer Operator,
	inner *TableScanOperator,
	innerTable string,
	indexName string,
	keys []joinKey,
	rangeOp token.Type,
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
	// probe is an exact composite key; otherwise it is a leading-prefix range. A
	// range probe is never an exact key.
	exactKey := rangeOp == 0 && len(keys) == len(idxMeta.Columns)
	// A unique index's full key is distinct across rows, so an exact probe on it
	// yields at most one row.
	uniqueKey := exactKey && idxMeta.KeyUnique(meta)
	// An exact key whose projection selects only key columns needs no base decode:
	// the inner key columns are the outer key values the probe already holds.
	keyCovered := exactKey && projectionKeyCovered(inner.Project, keys)
	// A leading-prefix probe whose projection selects only index columns needs no
	// base decode either: the prefix columns are the outer key values, and the
	// trailing index columns are read from the leaf key.
	keyCoveredPrefix := !exactKey && rangeOp == 0 &&
		projectionIndexCovered(inner.Project, idxMeta.Columns, innerSchema)
	var (
		trailingCols  []int
		trailingPos   []int
		trailingMetas []index.KeyMeta
	)
	if keyCoveredPrefix {
		for j := len(keys); j < len(idxMeta.Columns); j++ {
			col := indexOfColumn(innerSchema, idxMeta.Columns[j])
			if col < 0 || col >= len(meta) {
				keyCoveredPrefix = false
				break
			}
			trailingMetas = append(trailingMetas, meta[col].KeyMeta())
			if col < len(inner.Project) && inner.Project[col] {
				trailingCols = append(trailingCols, col)
				trailingPos = append(trailingPos, j-len(keys))
			}
		}
	}
	// A key encoding can normalize a value (a double's -0.0 to +0.0, a
	// timestamptz's dropped UTC offset), so a key-covered probe that reads a value
	// from the outer tuple or the leaf key could differ from the base row's stored
	// value; keep the base decode when any such column is involved.
	if keyCovered && !keyCoveredValueSafe(keyMetas) {
		keyCovered = false
	}
	if keyCoveredPrefix && (!keyCoveredValueSafe(keyMetas) || !keyCoveredValueSafe(trailingMetas)) {
		keyCoveredPrefix = false
	}
	var (
		rangeKey        *joinKey
		keyCoveredRange bool
		rangeCovered    keyCoveredPlan
	)
	if rangeOp != 0 {
		k := keys[0]
		rangeKey = &k
		rangeCovered.resolve(inner.table, idxMeta, inner.Project)
		keyCoveredRange = rangeCovered.active
	}
	// A leading-prefix equality probe narrows by a range on the index's next
	// column when the residual carries one, so a selective range decodes only its
	// matches. The tail column is the index column at len(keys), after the equality
	// prefix; a non-null outer tail value bounds the next component.
	var (
		tailKey   *joinKey
		tailOp    token.Type
		tailMetas []index.KeyMeta
		tailVals  []any
	)
	if !exactKey && rangeOp == 0 {
		if k, o, col, found := trailingRangeKey(
			residual, len(keys), idxMeta.Columns, innerSchema, len(outerSchema), len(innerSchema),
		); found && sameKeyType(k.outerType, k.innerType) {
			tailKey = &k
			tailOp = o
			tailMetas = append(append([]index.KeyMeta(nil), keyMetas...), meta[col].KeyMeta())
			tailVals = make([]any, len(keys)+1)
		}
	}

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
		Outer:            outer,
		Inner:            inner,
		InnerTable:       innerTable,
		Side:             normalizedSide,
		schema:           combined,
		view:             inner.table,
		probeView:        inner.table,
		indexName:        indexName,
		keys:             keys,
		keyMetas:         keyMetas,
		exactKey:         exactKey,
		uniqueKey:        uniqueKey,
		keyCovered:       keyCovered,
		keyCoveredPrefix: keyCoveredPrefix,
		keyCoveredRange:  keyCoveredRange,
		rangeCovered:     rangeCovered,
		trailingCols:     trailingCols,
		trailingPos:      trailingPos,
		trailingMetas:    trailingMetas,
		tailKey:          tailKey,
		tailOp:           tailOp,
		tailMetas:        tailMetas,
		tailVals:         tailVals,
		rangeKey:         rangeKey,
		rangeOp:          rangeOp,
		indexColumnCount: len(idxMeta.Columns),
		residual:         residual,
		params:           params,
		project:          inner.Project,
		outerWidth:       len(outerSchema),
		innerWidth:       len(innerSchema),
		probeVals:        make([]any, len(keys)),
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
	_, op.hasOverlay = op.view.(table.IndexOverlay)
	// Close nils the reusable probe buffer; restore it so a re-Init after Close
	// (the plan cache re-Inits a cached plan on every execution) can probe again.
	if len(op.probeVals) != len(op.keys) {
		op.probeVals = make([]any, len(op.keys))
	}
	op.currentOuter = nil
	op.candidates = op.candidates[:0]
	clear(op.entries)
	op.entries = op.entries[:0]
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

		coveredRange := op.keyCoveredRange && !op.hasOverlay
		candLen := len(op.candidates)
		if coveredRange {
			candLen = len(op.entries)
		}
		for op.cursor < candLen {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
			var (
				rowID  page.RowID
				values []any
			)
			switch {
			case coveredRange:
				e := op.entries[op.cursor]
				op.cursor++
				rowID = e.RowID
				var derr error
				values, derr = op.rangeCovered.decode(e.Key)
				if derr != nil {
					return nil, derr
				}
			case op.keyCovered && !op.hasOverlay:
				// Every projected inner column is a key column, so the inner values
				// are the outer key values; no base row need be fetched.
				rowID = op.candidates[op.cursor]
				op.cursor++
				values = op.keyCoveredValues(op.currentOuter)
			case op.keyCoveredPrefix && !op.hasOverlay:
				// The prefix columns are the outer key values and the trailing index
				// columns were read from the leaf key; no base row need be fetched.
				idx := op.cursor
				rowID = op.candidates[idx]
				op.cursor++
				values = op.keyCoveredPrefixValues(op.currentOuter, idx)
			default:
				rowID = op.candidates[op.cursor]
				op.cursor++
				var derr error
				values, op.overflowBuf, derr = table.RowAtProjectedIntoBuf(
					op.probeView, op.decodeBuf, op.overflowBuf, rowID, op.project,
				)
				if derr != nil {
					if errors.Is(derr, page.ErrSlotDeleted) || errors.Is(derr, page.ErrInvalidSlotIndex) {
						continue // stale entry; the tree and heap are kept in sync by DML
					}
					return nil, derr
				}
				op.decodeBuf = values
				op.candidatesDecoded++
			}
			// The index can over-return: a composite leading-prefix probe widens
			// the range, a range probe brackets a wider key range, and a staged
			// overlay row's key may have moved. Re-verify the candidate, unless a
			// unique exact-key probe over a committed view is authoritative — the
			// tree holds at most one row for the key and is in sync with the heap.
			if op.needsReverify() {
				if op.rangeKey != nil {
					iv := values[op.rangeKey.innerIdx]
					if isNullValue(iv) || !compareMatches(op.rangeOp, CompareValues(
						op.currentOuter.Values[op.rangeKey.outerIdx], iv,
					)) {
						continue
					}
				} else {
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
				}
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
	op.entries = op.entries[:0]
	if op.rangeKey != nil {
		return op.probeRange(ctx)
	}
	for i, k := range op.keys {
		val := op.currentOuter.Values[k.outerIdx]
		if isNullValue(val) {
			return nil
		}
		op.probeVals[i] = val
	}
	low, high, lowIncl, highIncl, ok, err := op.probeBounds()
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
	if op.keyCoveredPrefix && !op.hasOverlay {
		return op.probeKeyCoveredPrefix(ctx, tree, low, high, lowIncl, highIncl)
	}
	rowIDs, err := tree.LookupRangeInto(op.candidates[:0], low, high, lowIncl, highIncl)
	if err != nil {
		return err
	}
	rowIDs, err = mergeStagedCandidates(op.probeView, op.indexName, low, high, lowIncl, highIncl, rowIDs, op.uniqueKey)
	if err != nil {
		return err
	}
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.candidates = rowIDs
	return nil
}

// probeKeyCoveredPrefix resolves the candidates for a leading-prefix probe whose
// projection selects only index columns, reading each candidate's trailing index
// columns from the leaf key so no base row is decoded. The prefix columns are the
// outer key values the probe already holds. The probe is over a committed view
// (a workspace overlay disables the key-covered path), so the tree's candidates
// need no staged merge.
func (op *IndexJoinOperator) probeKeyCoveredPrefix(
	ctx context.Context,
	tree *index.Tree,
	low, high []byte,
	lowIncl, highIncl bool,
) error {
	if len(op.trailingCols) == 0 {
		// The projection selects only the prefix columns, so the inner values are
		// entirely the outer key values; no key bytes are needed.
		rowIDs, err := tree.LookupRangeInto(op.candidates[:0], low, high, lowIncl, highIncl)
		if err != nil {
			return err
		}
		if err := CheckContext(ctx); err != nil {
			return err
		}
		op.candidates = rowIDs
		return nil
	}
	entries, err := tree.LookupRangeEntriesInto(op.entries[:0], low, high, lowIncl, highIncl)
	if err != nil {
		return err
	}
	op.entries = entries
	if err := CheckContext(ctx); err != nil {
		return err
	}
	// The equality prefix is exactly the probe's leading components, so the
	// trailing components start at its encoded length; the lower bound may be the
	// tail key when the range excludes the equality value, so prefixLen is stored
	// rather than taken from low.
	prefixLen := op.prefixLen
	need := len(entries) * len(op.trailingCols)
	if cap(op.trailingBuf) < need {
		op.trailingBuf = make([]any, need)
	}
	op.trailingBuf = op.trailingBuf[:need]
	op.candidates = op.candidates[:0]
	for i, e := range entries {
		if len(e.Key) < prefixLen {
			return fmt.Errorf("index join: key %d is shorter than the probe prefix", i)
		}
		vals, scratch, derr := index.DecodeCompositeComponentsInto(
			op.trailingScratch, op.trailingMetas, e.Key[prefixLen:], op.trailingKeyScratch,
		)
		if derr != nil {
			return derr
		}
		op.trailingScratch = vals
		op.trailingKeyScratch = scratch
		base := i * len(op.trailingCols)
		for j, pos := range op.trailingPos {
			op.trailingBuf[base+j] = vals[pos]
		}
		op.candidates = append(op.candidates, e.RowID)
	}
	return nil
}

// probeRange resolves the candidate RowIDs for the current outer row's range
// predicate through the inner index. A NULL outer value or an unencodable value
// yields no candidates.
func (op *IndexJoinOperator) probeRange(ctx context.Context) error {
	val := op.currentOuter.Values[op.rangeKey.outerIdx]
	if isNullValue(val) {
		return nil
	}
	key, ok, err := index.EncodeIndexKeyInto(op.keyBuf[:0], op.keyMetas[0], val)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	op.keyBuf = key
	low, high, lowIncl, highIncl := op.rangeProbeBounds(key)
	tree := op.probeView.IndexTree(op.indexName)
	if tree == nil {
		return nil
	}
	if op.keyCoveredRange && !op.hasOverlay {
		entries, err := tree.LookupRangeEntriesInto(op.entries[:0], low, high, lowIncl, highIncl)
		if err != nil {
			return err
		}
		if err := CheckContext(ctx); err != nil {
			return err
		}
		op.entries = entries
		return nil
	}
	rowIDs, err := tree.LookupRangeInto(op.candidates[:0], low, high, lowIncl, highIncl)
	if err != nil {
		return err
	}
	rowIDs, err = mergeStagedCandidates(op.probeView, op.indexName, low, high, lowIncl, highIncl, rowIDs, false)
	if err != nil {
		return err
	}
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.candidates = rowIDs
	return nil
}

// rangeProbeBounds returns the encoded-key range a range probe on the inner key
// column selects. A single-column index probes the raw key; a composite index
// probes the escaped leading-component prefix, so the bounds bracket every key
// whose leading component satisfies the comparison.
func (op *IndexJoinOperator) rangeProbeBounds(key []byte) (low, high []byte, lowIncl, highIncl bool) {
	if op.indexColumnCount > 1 {
		lo, hi := index.CompositePrefixBoundsInto(op.prefixBuf[:0], op.hiBuf[:0], key)
		op.prefixBuf, op.hiBuf = lo, hi
		switch op.rangeOp {
		case token.TokenLt:
			return hi, nil, true, false
		case token.TokenLte:
			return lo, nil, true, false
		case token.TokenGt:
			return nil, lo, false, false
		case token.TokenGte:
			return nil, hi, false, false
		}
		return nil, nil, false, false
	}
	switch op.rangeOp {
	case token.TokenLt:
		return key, nil, false, false
	case token.TokenLte:
		return key, nil, true, false
	case token.TokenGt:
		return nil, key, false, false
	case token.TokenGte:
		return nil, key, false, true
	}
	return nil, nil, false, false
}

// needsReverify reports whether a decoded candidate must be re-checked against
// the probe. A unique exact-key probe or single-column value-safe range probe
// over a committed view is authoritative, so it needs none; every other probe
// can over-return.
func (op *IndexJoinOperator) needsReverify() bool {
	if op.rangeKey != nil {
		return op.hasOverlay || op.indexColumnCount != 1 || !keyCoveredValueSafe(op.keyMetas)
	}
	return !op.uniqueKey || op.hasOverlay
}

// canCountProbeDirectly reports whether this IndexJoinOperator's match count can
// be computed directly from B+Tree range counts without fetching RowIDs or rows.
func (op *IndexJoinOperator) canCountProbeDirectly() bool {
	if op.residual != nil || op.tailKey != nil {
		return false
	}
	if op.Side != "inner" && op.Side != "left" {
		return false
	}
	if !keyCoveredValueSafe(op.keyMetas) {
		return false
	}
	return op.rangeKey == nil || op.indexColumnCount == 1
}

// countProbeBounds encodes the current outer row's probe bounds without querying
// the index tree. ok is false when a NULL or unencodable key yields no matches.
func (op *IndexJoinOperator) countProbeBounds() (low, high []byte, lowIncl, highIncl, ok bool, err error) {
	if op.rangeKey != nil {
		val := op.currentOuter.Values[op.rangeKey.outerIdx]
		if isNullValue(val) {
			return nil, nil, false, false, false, nil
		}
		key, encOK, encErr := index.EncodeIndexKeyInto(op.keyBuf[:0], op.keyMetas[0], val)
		if encErr != nil {
			return nil, nil, false, false, false, encErr
		}
		if !encOK {
			return nil, nil, false, false, false, nil
		}
		op.keyBuf = key
		lo, hi, inclLo, inclHi := op.rangeProbeBounds(key)
		return lo, hi, inclLo, inclHi, true, nil
	}
	for i, k := range op.keys {
		val := op.currentOuter.Values[k.outerIdx]
		if isNullValue(val) {
			return nil, nil, false, false, false, nil
		}
		op.probeVals[i] = val
	}
	return op.probeBounds()
}

// probeBounds returns the encoded-key range an equality probe on the inner key
// columns selects. An exact key is its own inclusive bound; a leading prefix on a
// multi-column index is a half-open range, narrowed by a trailing range when one
// applies. ok is false when a key value is NULL (excluded from the index by
// contract); an error is returned when a value has no encoding for its column,
// which the same-type eligibility rule makes a bug.
func (op *IndexJoinOperator) probeBounds() (low, high []byte, lowIncl, highIncl, ok bool, err error) {
	if op.tailKey != nil {
		return op.tailProbeBounds()
	}
	if op.exactKey {
		key, encOK, encErr := index.EncodeCompositeIndexKeyInto(op.keyBuf[:0], op.keyMetas, op.probeVals)
		if encErr != nil {
			return nil, nil, false, false, false, encErr
		}
		if !encOK {
			return nil, nil, false, false, false, nil
		}
		op.keyBuf = key
		return key, key, true, true, true, nil
	}
	lo, hi, encOK, encErr := index.CompositePrefixBoundsValuesInto(
		op.keyBuf[:0], op.hiBuf[:0], op.keyMetas, op.probeVals,
	)
	if encErr != nil {
		return nil, nil, false, false, false, encErr
	}
	if !encOK {
		return nil, nil, false, false, false, nil
	}
	op.keyBuf = lo
	op.hiBuf = hi
	op.prefixLen = len(lo)
	return lo, hi, true, false, true, nil
}

// tailProbeBounds returns the encoded-key range an equality-plus-tail-range probe
// selects: the equality keys fix the escaped prefix, and the tail range bounds the
// next component. tailOp is `outer OP inner`, so the inner tail is on the mirror
// side: `outer < inner` opens the range above the exact (prefix, tail) key, and
// `outer > inner` closes it below. ok is false when the outer tail value is NULL
// (`x OP b` is unknown) or has no encoding.
func (op *IndexJoinOperator) tailProbeBounds() (low, high []byte, lowIncl, highIncl, ok bool, err error) {
	tailVal := op.currentOuter.Values[op.tailKey.outerIdx]
	if isNullValue(tailVal) {
		return nil, nil, false, false, false, nil
	}
	copy(op.tailVals, op.probeVals)
	op.tailVals[len(op.keys)] = tailVal
	// Use prefix bounds for (prefix..., tailVal) so keys with additional
	// trailing components on a 3+-column composite index (prefix..., tailVal, c)
	// fall inside [tailLo, tailHi) rather than sorting past an exact key.
	tailLo, tailHi, encOK, encErr := index.CompositePrefixBoundsValuesInto(
		op.tailBuf[:0], op.tailHiBuf[:0], op.tailMetas, op.tailVals,
	)
	if encErr != nil {
		return nil, nil, false, false, false, encErr
	}
	if !encOK {
		return nil, nil, false, false, false, nil
	}
	op.tailBuf = tailLo
	op.tailHiBuf = tailHi
	lo, hi, encOK, encErr := index.CompositePrefixBoundsValuesInto(
		op.keyBuf[:0], op.hiBuf[:0], op.keyMetas, op.probeVals,
	)
	if encErr != nil {
		return nil, nil, false, false, false, encErr
	}
	if !encOK {
		return nil, nil, false, false, false, nil
	}
	op.keyBuf = lo
	op.hiBuf = hi
	op.prefixLen = len(lo)
	switch op.tailOp {
	case token.TokenLt:
		// outer < inner: the inner tail is strictly greater than outer, so start
		// at tailHi (past every key with this (prefix, tailVal) prefix).
		return tailHi, hi, true, false, true, nil
	case token.TokenLte:
		return tailLo, hi, true, false, true, nil
	case token.TokenGt:
		// outer > inner: the inner tail is strictly less than outer.
		return lo, tailLo, true, false, true, nil
	case token.TokenGte:
		// outer >= inner: include every key with this (prefix, tailVal) prefix,
		// including 3+-column keys carrying trailing components after tailVal.
		return lo, tailHi, true, false, true, nil
	}
	return nil, nil, false, false, false, nil
}

// combine builds one output row into the reusable buffer: the outer values
// followed by the inner values, with NULLs for a missing inner side. The
// returned tuple is borrowed: it is valid only until the next call, and a
// consumer that retains it must Clone it.
func (op *IndexJoinOperator) combine(outer, inner *Tuple) *Tuple {
	return combineJoinRows(&op.evalBuf, &op.combined, outer, inner, op.outerWidth, op.innerWidth)
}

// keyCoveredValues builds a key-covered candidate's inner values from the outer
// key values: each key column takes the outer value the probe already holds, and
// every other column is nil (the projection selects only key columns). The
// returned slice is reused across candidates, so a caller that retains it must
// copy it.
func (op *IndexJoinOperator) keyCoveredValues(outer *Tuple) []any {
	if cap(op.keyCoveredBuf) < op.innerWidth {
		op.keyCoveredBuf = make([]any, op.innerWidth)
	}
	vals := op.keyCoveredBuf[:op.innerWidth]
	clear(vals)
	for _, k := range op.keys {
		vals[k.innerIdx] = outer.Values[k.outerIdx]
	}
	return vals
}

// keyCoveredPrefixValues builds a key-covered-prefix candidate's inner values:
// the prefix columns take the outer key values the probe already holds, and the
// projected trailing index columns take the values decoded from the leaf key.
// The returned slice is reused across candidates, so a caller that retains it
// must copy it.
func (op *IndexJoinOperator) keyCoveredPrefixValues(outer *Tuple, cand int) []any {
	if cap(op.keyCoveredBuf) < op.innerWidth {
		op.keyCoveredBuf = make([]any, op.innerWidth)
	}
	vals := op.keyCoveredBuf[:op.innerWidth]
	clear(vals)
	for _, k := range op.keys {
		vals[k.innerIdx] = outer.Values[k.outerIdx]
	}
	base := cand * len(op.trailingCols)
	for j, col := range op.trailingCols {
		vals[col] = op.trailingBuf[base+j]
	}
	return vals
}

func (op *IndexJoinOperator) Close() error {
	op.currentOuter = nil
	op.candidates = op.candidates[:0]
	op.probeView = nil
	clear(op.probeVals)
	op.keyBuf = op.keyBuf[:0]
	op.prefixBuf = op.prefixBuf[:0]
	op.hiBuf = op.hiBuf[:0]
	op.tailBuf = op.tailBuf[:0]
	op.tailHiBuf = op.tailHiBuf[:0]
	clear(op.decodeBuf)
	op.decodeBuf = op.decodeBuf[:0]
	op.overflowBuf = op.overflowBuf[:0]
	clear(op.keyCoveredBuf)
	op.keyCoveredBuf = op.keyCoveredBuf[:0]
	clear(op.trailingBuf)
	op.trailingBuf = op.trailingBuf[:0]
	clear(op.trailingScratch)
	op.trailingScratch = op.trailingScratch[:0]
	op.trailingKeyScratch = op.trailingKeyScratch[:0]
	clear(op.entries)
	op.entries = op.entries[:0]
	op.rangeCovered.release()
	clear(op.evalBuf)
	op.evalBuf = op.evalBuf[:0]
	op.combined = Tuple{}
	return op.Outer.Close()
}

func (op *IndexJoinOperator) Schema() []string {
	return op.schema
}
