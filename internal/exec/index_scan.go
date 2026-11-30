package exec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/prql/token"
	"github.com/dgathogo/zenithdb/internal/table"
)

// IndexScanOperator retrieves tuples by index lookup on an indexed column. It
// serves three probe shapes: an exact-key or one-sided range probe on a
// single-column index (Op/TargetVal), a leading-component prefix probe on a
// multi-column index (compositePrefix), and a text prefix scan on a
// single-column text index (TextPrefix).
type IndexScanOperator struct {
	TableName  string
	IndexName  string
	Ref        *prql.ColumnRef
	Op         token.Type
	TargetVal  any
	TargetExpr prql.Expr
	UpperOp    token.Type
	UpperVal   any
	UpperExpr  prql.Expr
	// PrefixRefs holds equality predicates on a contiguous leading prefix of a
	// composite index, optionally followed by a range predicate in Ref/Op/UpperOp.
	PrefixRefs  []*prql.ColumnRef
	PrefixExprs []prql.Expr
	PrefixVals  []any
	// Ordered scan options set when a downstream Sort (or Sort+Take) matches the
	// index order immediately following PrefixRefs.
	OrderDesc         bool
	OrderedLimit      int64
	OrderedWithTies   bool
	OrderedPrefixCols int
	OrderedTotalCols  int
	OrderFields       []prql.SortField
	HasParamLimit     bool
	Params            []any
	// TextPrefix, when set, switches the operator to a text prefix scan: it
	// matches rows whose indexed text starts with *TextPrefix. Op and TargetVal
	// are then unused.
	TextPrefix *string
	// Project, when non-nil, selects the columns the scan decodes; unselected
	// columns are nil. It is the same projection the table scan pushes, so a
	// select over an indexed filter decodes only the columns it reads.
	Project []bool
	// Sessions, when set, is the query's read-session set; the scan resolves rows
	// through its table's shared read session rather than locking per read.
	Sessions        *table.SessionSet
	table           table.View
	bound           table.View
	colMeta         table.ColumnMeta
	prefixMetas     []table.ColumnMeta
	compositePrefix bool
	fallbackSortOp  Operator

	// keyCovered is true when the projection selects only columns of the probed
	// index whose key encoding preserves the stored value, so a candidate's
	// projected values are read from the index key and no base row is decoded. It
	// requires a value predicate the tree serves, a full-width projection, and no
	// workspace overlay (whose staged rows can move a key).
	keyCovered bool
	// indexMetas types the probed index's columns in index order; schemaWidth is
	// the table's column count, the width of a decoded row.
	indexMetas  []index.KeyMeta
	schemaWidth int
	// coveredCols is the schema position of each projected index column, and
	// coveredComp its position among the index's columns.
	coveredCols []int
	coveredComp []int
	// entries is the key-carrying candidate set a key-covered probe resolves in
	// Init; each key aliases the tree's page buffers and is valid until the tree is
	// next modified.
	entries []index.KeyEntry
	// coveredVals backs a key-covered candidate's row values; compScratch and
	// keyScratch back the composite key decode, all reused across candidates.
	coveredVals []any
	compScratch []any
	keyScratch  []byte

	// probes and candidatesDecoded are the explain-analyze counters.
	probes            int64
	candidatesDecoded int64

	// rowIDs is the candidate set the index tree proposed. It is resolved in
	// Init and decoded lazily in Next, so a limit above the operator stops the
	// scan after the rows it consumes.
	rowIDs []page.RowID
	// iter is the fallback full-scan iterator, used when the tree cannot serve
	// the predicate. It is opened in Init and drained lazily in Next.
	iter   table.RowIterator
	cursor int
	tuple  Tuple
	// decodeBuf is the reusable buffer a candidate row decodes into, so a scan
	// over many candidates allocates one slice, not one per row. The rows it
	// backs are borrowed: valid only until the next Next call.
	decodeBuf   []any
	overflowBuf []byte
}

// NewIndexScanOperator creates an IndexScanOperator for a resolved column
// reference.
func NewIndexScanOperator(
	tableName, indexName string,
	ref *prql.ColumnRef,
	op token.Type,
	targetVal any,
	tbl table.View,
) *IndexScanOperator {
	return &IndexScanOperator{
		TableName: tableName,
		IndexName: indexName,
		Ref:       ref,
		Op:        op,
		TargetVal: targetVal,
		table:     tbl,
	}
}

func (op *IndexScanOperator) Init(ctx context.Context) error {
	if err := CheckContext(ctx); err != nil {
		return err
	}
	op.reset()
	if op.table == nil {
		return nil
	}
	op.bound = op.session()
	op.resolveMeta()
	op.schemaWidth = len(op.table.Schema())

	// Fast path: equality and range predicates are resolved through the live
	// index tree. Anything the tree cannot serve (other operators, missing
	// tree, unencodable target) falls through to the full scan below.
	handled, err := op.tryTreeLookup()
	if err != nil {
		return err
	}
	if handled {
		return nil
	}

	// ScanProjected falls back to a full scan when the projection cannot be
	// applied (nil, length mismatch, or composite columns).
	iter, err := op.bound.ScanProjected(op.Project)
	if err != nil {
		return err
	}
	op.iter = iter
	if len(op.OrderFields) > 0 {
		so := NewSortOperator(&indexScanIterAdapter{op: op}, op.OrderFields)
		so.Params = op.Params
		if op.OrderedLimit > 0 {
			so.HasTopN = true
			so.TopN = op.OrderedLimit
		}
		op.fallbackSortOp = so
		return op.fallbackSortOp.Init(ctx)
	}
	return nil
}

type indexScanIterAdapter struct {
	op *IndexScanOperator
}

func (a *indexScanIterAdapter) Init(context.Context) error { return nil }
func (a *indexScanIterAdapter) Next(ctx context.Context) (*Tuple, error) {
	return a.op.nextFromScan(ctx)
}
func (a *indexScanIterAdapter) Close() error     { return nil }
func (a *indexScanIterAdapter) Schema() []string { return a.op.Schema() }

// session returns the view the operator reads rows through: the session-bound
// view when the query carries a read-session set, else the view itself.
func (op *IndexScanOperator) session() table.View {
	if op.Sessions != nil {
		return op.Sessions.Bind(op.table)
	}
	return op.table
}

// reset releases the fallback iterator and clears the candidate set, so Init
// can be called again on the same operator.
func (op *IndexScanOperator) reset() {
	if op.fallbackSortOp != nil {
		_ = op.fallbackSortOp.Close()
		op.fallbackSortOp = nil
	}
	if op.iter != nil {
		_ = op.iter.Close()
		op.iter = nil
	}
	op.rowIDs = op.rowIDs[:0]
	clear(op.entries)
	op.entries = op.entries[:0]
	op.cursor = 0
	op.probes = 0
	op.candidatesDecoded = 0
	op.keyCovered = false
	op.coveredCols = op.coveredCols[:0]
	op.coveredComp = op.coveredComp[:0]
	op.indexMetas = op.indexMetas[:0]
	op.prefixMetas = op.prefixMetas[:0]
}

// matchesRow verifies that t satisfies every prefix equality predicate and any
// trailing column predicate on op.
func (op *IndexScanOperator) matchesRow(t *Tuple) (bool, error) {
	for i, pref := range op.PrefixRefs {
		val, verr := resolveColumnRef(pref, t)
		if ok := verr == nil; !ok {
			return false, nil
		}
		matched, err := evalBinary(token.TokenEq, val, op.PrefixVals[i])
		if err != nil {
			return false, err
		}
		b, ok := matched.(bool)
		if !ok || !b {
			return false, nil
		}
	}
	if op.Ref == nil || (len(op.PrefixRefs) > 0 && op.Op == 0 && op.TextPrefix == nil) {
		return true, nil
	}
	val, verr := resolveColumnRef(op.Ref, t)
	if ok := verr == nil; !ok {
		return false, nil
	}
	return op.matches(val)
}

// matches reports whether a candidate value satisfies the operator's
// predicate. It is the single re-verification the tree and scan paths share, so
// both return identical results even when key encoding collapses distinct
// values.
func (op *IndexScanOperator) matches(val any) (bool, error) {
	if op.TextPrefix != nil {
		s, ok := val.(string)
		return ok && strings.HasPrefix(s, *op.TextPrefix), nil
	}
	matched, err := evalBinary(op.Op, val, op.TargetVal)
	if err != nil {
		return false, err
	}
	b, ok := matched.(bool)
	if !ok || !b {
		return false, nil
	}
	if op.UpperOp != 0 {
		uMatched, uErr := evalBinary(op.UpperOp, val, op.UpperVal)
		if uErr != nil {
			return false, uErr
		}
		ub, uok := uMatched.(bool)
		return uok && ub, nil
	}
	return true, nil
}

// resolveMeta computes the column metadata that types key encoding, walking the
// resolved path into composite fields for dotted references.
func (op *IndexScanOperator) resolveMeta() {
	op.colMeta = op.resolveColMeta(op.Ref)
	if len(op.PrefixRefs) > 0 {
		op.prefixMetas = make([]table.ColumnMeta, len(op.PrefixRefs))
		for i, pref := range op.PrefixRefs {
			op.prefixMetas[i] = op.resolveColMeta(pref)
		}
	}
}

func (op *IndexScanOperator) resolveColMeta(ref *prql.ColumnRef) table.ColumnMeta {
	if ref == nil {
		return table.ColumnMeta{IsNullable: true}
	}
	out := table.ColumnMeta{Name: ref.Name, IsNullable: true}
	if ref.Index < 0 || ref.Index >= len(op.table.ColumnMeta()) {
		return out
	}
	meta := op.table.ColumnMeta()[ref.Index]
	for _, fid := range ref.Path {
		found := false
		for _, f := range meta.CompositeFields {
			if int(f.ID) == fid {
				meta = table.ColumnMeta{Name: ref.Name, TypeID: f.TypeID, IsNullable: !f.NotNull}
				found = true
				break
			}
		}
		if !found {
			return out
		}
	}
	return meta
}

// tryTreeLookup resolves a predicate through the live index tree: equality
// via exact-key lookup, and >, >=, <, <= via range scans over the encoded key
// with the matching bound inclusivity (a nil bound is open). Returns
// handled=false when the tree cannot serve the predicate; the caller then
// falls back to the full scan. Candidates proposed by the tree are
// re-verified with the same predicate evaluation the scan applies, so results
// are identical even when key encoding collapses distinct values (decimals
// differing only in scale, timestamps differing only in offset).
func (op *IndexScanOperator) tryTreeLookup() (bool, error) {
	if len(op.PrefixRefs) > 0 {
		return op.tryCompositeTreeLookup()
	}
	if op.TextPrefix == nil {
		switch op.Op {
		case token.TokenEq, token.TokenGt, token.TokenGte, token.TokenLt, token.TokenLte:
		default:
			return false, nil
		}
	}
	tree := op.table.IndexTree(op.IndexName)
	if tree == nil {
		return false, nil
	}
	idxMeta, servable, compositePrefix := op.indexProbe()
	if !servable {
		return false, nil
	}
	// A text prefix scan is only meaningful on a single-column text index; a
	// composite key would need the escaped prefix encoding instead.
	if op.TextPrefix != nil && compositePrefix {
		return false, nil
	}
	op.compositePrefix = compositePrefix
	var low, high []byte
	var lowIncl, highIncl bool
	if op.TextPrefix != nil {
		low, high, lowIncl, highIncl = prefixRange([]byte(*op.TextPrefix))
	} else {
		key, usable := indexKeyForTarget(op.colMeta, op.TargetVal)
		if !usable {
			return false, nil
		}
		if op.UpperOp != 0 {
			hiKey, hiUsable := indexKeyForTarget(op.colMeta, op.UpperVal)
			if !hiUsable {
				return false, nil
			}
			low, high, lowIncl, highIncl = op.boundedProbeBounds(key, hiKey)
		} else {
			low, high, lowIncl, highIncl = op.probeBounds(key)
		}
	}

	return op.executeTreeRange(tree, idxMeta, low, high, lowIncl, highIncl)
}

func (op *IndexScanOperator) tryCompositeTreeLookup() (bool, error) {
	if op.TextPrefix != nil {
		return false, nil
	}
	if op.Op != 0 {
		switch op.Op {
		case token.TokenEq, token.TokenGt, token.TokenGte, token.TokenLt, token.TokenLte:
		default:
			return false, nil
		}
	}
	tree := op.table.IndexTree(op.IndexName)
	if tree == nil {
		return false, nil
	}
	idxMeta, servable := op.indexProbeComposite()
	if !servable {
		return false, nil
	}
	op.compositePrefix = len(idxMeta.Columns) > 1
	low, high, lowIncl, highIncl, usable := op.compositeRangeBounds(idxMeta, op.prefixMetas, op.colMeta)
	if !usable {
		return false, nil
	}
	return op.executeTreeRange(tree, idxMeta, low, high, lowIncl, highIncl)
}

func (op *IndexScanOperator) executeTreeRange(
	tree *index.Tree,
	idxMeta table.IndexMeta,
	low, high []byte,
	lowIncl, highIncl bool,
) (bool, error) {
	op.probes++
	op.resolveKeyCovered(idxMeta)
	if low != nil && high != nil {
		c := bytes.Compare(low, high)
		if c > 0 || (c == 0 && (!lowIncl || !highIncl)) {
			return true, nil
		}
	}
	_, isOverlay := op.table.(table.IndexOverlay)
	_, isBoundOverlay := op.bound.(table.IndexOverlay)
	hasOverlay := isOverlay || isBoundOverlay

	if op.keyCovered {
		entries, err := tree.LookupRangeEntriesInto(op.entries[:0], low, high, lowIncl, highIncl)
		if err != nil {
			return true, err
		}
		if op.OrderDesc && !hasOverlay {
			slices.Reverse(entries)
		}
		op.entries = entries
		return true, nil
	}
	var (
		rowIDs []page.RowID
		err    error
	)
	if !hasOverlay && op.OrderedWithTies && op.OrderedLimit > 0 && !op.OrderDesc {
		rowIDs, err = tree.LookupRangeWithTiesInto(
			op.rowIDs[:0], low, high, lowIncl, highIncl,
			int(op.OrderedLimit), op.OrderedPrefixCols, op.OrderedTotalCols, true,
		)
	} else {
		rowIDs, err = tree.LookupRangeInto(op.rowIDs[:0], low, high, lowIncl, highIncl)
	}
	if err != nil {
		return true, err
	}
	if hasOverlay {
		rowIDs, err = mergeStagedCandidates(
			op.bound, op.IndexName, low, high, lowIncl, highIncl, rowIDs, false,
		)
		if err != nil {
			return true, err
		}
	} else if op.OrderDesc {
		slices.Reverse(rowIDs)
	}
	// Store the candidates; Next decodes and verifies one row at a time.
	op.rowIDs = rowIDs
	return true, nil
}

func (op *IndexScanOperator) indexProbeComposite() (table.IndexMeta, bool) {
	k := len(op.PrefixRefs)
	if k == 0 || k != len(op.PrefixVals) {
		return table.IndexMeta{}, false
	}
	hasRange := op.Ref != nil && op.Op != 0
	for _, idx := range op.table.Indexes() {
		if idx.Name != op.IndexName || idx.IsText {
			continue
		}
		if len(idx.Columns) < k {
			return table.IndexMeta{}, false
		}
		for i := range k {
			if !strings.EqualFold(idx.Columns[i], op.PrefixRefs[i].Name) {
				return table.IndexMeta{}, false
			}
		}
		if hasRange {
			if len(idx.Columns) <= k || !strings.EqualFold(idx.Columns[k], op.Ref.Name) {
				return table.IndexMeta{}, false
			}
		}
		return idx, true
	}
	return table.IndexMeta{}, false
}

func (op *IndexScanOperator) compositeRangeBounds(
	idxMeta table.IndexMeta,
	prefixMetas []table.ColumnMeta,
	rangeMeta table.ColumnMeta,
) (low, high []byte, lowIncl, highIncl, usable bool) {
	k := len(op.PrefixRefs)
	if k == 0 || k != len(op.PrefixVals) || len(prefixMetas) != k {
		return nil, nil, false, false, false
	}
	var (
		stackMetas [8]index.KeyMeta
		stackVals  [8]any
	)
	keyMetas := stackMetas[:0]
	vals := stackVals[:0]
	for i := range k {
		keyMetas = append(keyMetas, prefixMetas[i].KeyMeta())
		vals = append(vals, op.PrefixVals[i])
	}
	hasRange := op.Ref != nil && op.Op != 0
	if !hasRange {
		if k == len(idxMeta.Columns) {
			key, ok, err := index.EncodeCompositeIndexKey(keyMetas, vals)
			if err != nil || !ok {
				return nil, nil, false, false, false
			}
			return key, key, true, true, true
		}
		lo, hi, ok, err := index.CompositePrefixBoundsValues(keyMetas, vals)
		if err != nil || !ok {
			return nil, nil, false, false, false
		}
		return lo, hi, true, false, true
	}

	prefixLo, prefixHi, ok, err := index.CompositePrefixBoundsValues(keyMetas, vals)
	if err != nil || !ok {
		return nil, nil, false, false, false
	}
	fullMetas := append(keyMetas, rangeMeta.KeyMeta())
	fullVals := append(vals, op.TargetVal)
	loLo, loHi, ok1, err := index.CompositePrefixBoundsValues(fullMetas, fullVals)
	if err != nil || !ok1 {
		return nil, nil, false, false, false
	}
	if op.UpperOp != 0 {
		fullVals[k] = op.UpperVal
		hiLo, hiHi, ok2, err := index.CompositePrefixBoundsValues(fullMetas, fullVals)
		if err != nil || !ok2 {
			return nil, nil, false, false, false
		}
		switch op.Op {
		case token.TokenGt:
			low, lowIncl = loHi, true
		case token.TokenGte:
			low, lowIncl = loLo, true
		default:
			return nil, nil, false, false, false
		}
		switch op.UpperOp {
		case token.TokenLt:
			high, highIncl = hiLo, false
		case token.TokenLte:
			high, highIncl = hiHi, false
		default:
			return nil, nil, false, false, false
		}
		return low, high, lowIncl, highIncl, true
	}
	switch op.Op {
	case token.TokenEq:
		return loLo, loHi, true, false, true
	case token.TokenGt:
		return loHi, prefixHi, true, false, true
	case token.TokenGte:
		return loLo, prefixHi, true, false, true
	case token.TokenLt:
		// Non-NULL components start with 0x01, excluding c_k IS NULL (0x00).
		nonNullLow := make([]byte, len(prefixLo)+1)
		copy(nonNullLow, prefixLo)
		nonNullLow[len(prefixLo)] = 0x01
		return nonNullLow, loLo, true, false, true
	case token.TokenLte:
		nonNullLow := make([]byte, len(prefixLo)+1)
		copy(nonNullLow, prefixLo)
		nonNullLow[len(prefixLo)] = 0x01
		return nonNullLow, loHi, true, false, true
	}
	return nil, nil, false, false, false
}

func (op *IndexScanOperator) compositeEstimateBounds(
	idxMeta table.IndexMeta,
) (low, high []byte, lowIncl, highIncl, usable bool) {
	if op.table == nil {
		return nil, nil, false, false, false
	}
	pMetas := make([]table.ColumnMeta, len(op.PrefixRefs))
	for i, pref := range op.PrefixRefs {
		pMetas[i] = op.resolveColMeta(pref)
	}
	rMeta := op.resolveColMeta(op.Ref)
	return op.compositeRangeBounds(idxMeta, pMetas, rMeta)
}

// probeBounds returns the encoded-key range the predicate selects through the
// index. A single-column index probes the exact key (equality) or a one-sided
// range; a multi-column index probed on its leading column uses the
// leading-component prefix. A nil bound is open; the incl flags set
// inclusivity.
func (op *IndexScanOperator) probeBounds(key []byte) (low, high []byte, lowIncl, highIncl bool) {
	if op.TextPrefix != nil {
		return prefixRange(key)
	}
	if op.compositePrefix {
		lo, hi := index.CompositePrefixBounds(key)
		switch op.Op {
		case token.TokenEq:
			return lo, hi, true, false
		case token.TokenGt:
			return hi, nil, true, false
		case token.TokenGte:
			return lo, nil, true, false
		case token.TokenLt:
			return nil, lo, false, false
		case token.TokenLte:
			return nil, hi, false, false
		}
		return nil, nil, false, false
	}
	switch op.Op {
	case token.TokenEq:
		return key, key, true, true
	case token.TokenGt:
		return key, nil, false, false
	case token.TokenGte:
		return key, nil, true, false
	case token.TokenLt:
		return nil, key, false, false
	case token.TokenLte:
		return nil, key, false, true
	}
	return nil, nil, false, false
}

// boundedProbeBounds returns [loKey, hiKey] bounds with inclusivity flags from
// Op/UpperOp for single-column or composite-prefix range probes.
func (op *IndexScanOperator) boundedProbeBounds(loKey, hiKey []byte) (low, high []byte, lowIncl, highIncl bool) {
	if op.compositePrefix {
		lo1, hi1 := index.CompositePrefixBounds(loKey)
		lo2, hi2 := index.CompositePrefixBounds(hiKey)
		switch op.Op {
		case token.TokenGt:
			low, lowIncl = hi1, true
		case token.TokenGte:
			low, lowIncl = lo1, true
		}
		switch op.UpperOp {
		case token.TokenLt:
			high, highIncl = lo2, false
		case token.TokenLte:
			high, highIncl = hi2, false
		}
		return low, high, lowIncl, highIncl
	}
	return loKey, hiKey, op.Op == token.TokenGte, op.UpperOp == token.TokenLte
}

// prefixRange returns the half-open key range [lo, hi) covering every key that
// starts with prefix. hi is nil when prefix is empty or all 0xFF, which leaves
// the range open above.
func prefixRange(prefix []byte) (lo, hi []byte, lowIncl, highIncl bool) {
	return prefix, prefixUpperBound(prefix), true, false
}

// prefixUpperBound returns the smallest byte string greater than every string
// that starts with prefix: prefix with its last non-0xFF byte incremented and
// the trailing 0xFF run dropped. It returns nil when prefix is empty or all
// 0xFF (no finite upper bound).
func prefixUpperBound(prefix []byte) []byte {
	return prefixUpperBoundInto(nil, prefix)
}

func prefixUpperBoundInto(dst, prefix []byte) []byte {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] != 0xFF {
			up := append(dst[:0], prefix[:i+1]...)
			up[i]++
			return up
		}
	}
	return nil
}

// indexProbe reports whether the operator's index can serve the predicate and,
// if so, whether the probe is a leading-component prefix scan. A single-column
// index serves a probe on its column; a multi-column index serves a probe on
// its leading column only.
func (op *IndexScanOperator) indexProbe() (meta table.IndexMeta, servable, prefix bool) {
	for _, idx := range op.table.Indexes() {
		if idx.Name != op.IndexName {
			continue
		}
		if len(idx.Columns) == 0 || !strings.EqualFold(idx.Columns[0], op.Ref.Name) {
			return table.IndexMeta{}, false, false
		}
		return idx, true, len(idx.Columns) > 1
	}
	return table.IndexMeta{}, false, false
}

// keyCoveredPlan holds the precomputed projection mapping for an index scan
// that can decode projected columns directly from B+Tree leaf keys without
// touching base heap pages.
type keyCoveredPlan struct {
	active      bool
	composite   bool
	schemaWidth int
	indexMetas  []index.KeyMeta
	coveredCols []int
	coveredComp []int
	vals        []any
	compScratch []any
	keyScratch  []byte
}

func (p *keyCoveredPlan) reset() {
	p.active = false
	p.composite = false
	p.coveredCols = p.coveredCols[:0]
	p.coveredComp = p.coveredComp[:0]
	p.indexMetas = p.indexMetas[:0]
}

func (p *keyCoveredPlan) release() {
	p.reset()
	p.vals = nil
	p.compScratch = nil
	p.keyScratch = nil
	p.coveredCols = nil
	p.coveredComp = nil
	p.indexMetas = nil
}

// resolve configures p when every projected column in project belongs to
// idxMeta and preserves its exact value in its index key encoding.
func (p *keyCoveredPlan) resolve(tbl table.View, idxMeta table.IndexMeta, project []bool) {
	p.reset()
	if _, isOverlay := tbl.(table.IndexOverlay); isOverlay {
		return
	}
	schema := tbl.Schema()
	meta := tbl.ColumnMeta()
	p.schemaWidth = len(schema)
	if project == nil || len(project) != len(schema) {
		return
	}
	for i, selected := range project {
		if selected && indexOfColumn(idxMeta.Columns, schema[i]) < 0 {
			return
		}
	}
	for comp, name := range idxMeta.Columns {
		pos := indexOfColumn(schema, name)
		if pos < 0 || pos >= len(meta) {
			return
		}
		p.indexMetas = append(p.indexMetas, meta[pos].KeyMeta())
		if project[pos] {
			p.coveredCols = append(p.coveredCols, pos)
			p.coveredComp = append(p.coveredComp, comp)
		}
	}
	if len(p.coveredCols) == 0 {
		return
	}
	for _, col := range p.coveredCols {
		if !keyCoveredValueSafeType(meta[col].TypeID) {
			return
		}
	}
	p.composite = len(idxMeta.Columns) > 1
	p.active = true
}

func (p *keyCoveredPlan) decode(key []byte) ([]any, error) {
	if cap(p.vals) < p.schemaWidth {
		p.vals = make([]any, p.schemaWidth)
	}
	vals := p.vals[:p.schemaWidth]
	clear(vals)
	if p.composite {
		comps, scratch, err := index.DecodeCompositeComponentsInto(
			p.compScratch, p.indexMetas, key, p.keyScratch,
		)
		if err != nil {
			return nil, err
		}
		p.compScratch = comps
		p.keyScratch = scratch
		for j, col := range p.coveredCols {
			vals[col] = comps[p.coveredComp[j]]
		}
		return vals, nil
	}
	v, err := index.DecodeIndexKey(p.indexMetas[0], key)
	if err != nil {
		return nil, err
	}
	for _, col := range p.coveredCols {
		vals[col] = v
	}
	return vals, nil
}

// resolveKeyCovered sets keyCovered and fills the covered-column maps when the
// scan can read a candidate's projected values from the index key instead of a
// base row.
func (op *IndexScanOperator) resolveKeyCovered(idxMeta table.IndexMeta) {
	op.keyCovered = false
	op.coveredCols = op.coveredCols[:0]
	op.coveredComp = op.coveredComp[:0]
	op.indexMetas = op.indexMetas[:0]

	if op.TextPrefix != nil {
		return
	}
	schema := op.table.Schema()
	if len(op.PrefixRefs) > 0 {
		for _, pref := range op.PrefixRefs {
			if pref == nil || len(pref.Path) > 0 || pref.Index < 0 || pref.Index >= len(op.Project) ||
				!op.Project[pref.Index] {
				return
			}
		}
		if op.Ref != nil && op.Op != 0 {
			if len(op.Ref.Path) > 0 || op.Ref.Index < 0 || op.Ref.Index >= len(op.Project) ||
				!op.Project[op.Ref.Index] {
				return
			}
		}
	} else {
		if op.Ref == nil || len(op.Ref.Path) > 0 {
			return
		}
		if op.Ref.Index < 0 || op.Ref.Index >= len(op.Project) || !op.Project[op.Ref.Index] {
			return
		}
		if indexOfColumn(schema, idxMeta.Columns[0]) != op.Ref.Index {
			return
		}
	}
	var plan keyCoveredPlan
	plan.resolve(op.table, idxMeta, op.Project)
	if !plan.active {
		return
	}
	op.keyCovered = true
	op.indexMetas = append(op.indexMetas[:0], plan.indexMetas...)
	op.coveredCols = append(op.coveredCols[:0], plan.coveredCols...)
	op.coveredComp = append(op.coveredComp[:0], plan.coveredComp...)
}

// mergeStagedCandidates appends a workspace overlay's staged candidates to
// the tree's row IDs, deduplicating by RowID: a patched row whose key did not
// change is proposed by both the tree (committed key) and the overlay
// (current key). Every candidate — tree or staged — is re-verified against
// the predicate by the caller, so the merge only widens the candidate set. When
// unique is set the caller's probe yields at most one tree row and one staged
// row, so a linear scan replaces the dedup map.
func mergeStagedCandidates(
	v table.View,
	indexName string,
	low, high []byte,
	lowIncl, highIncl bool,
	rowIDs []page.RowID,
	unique bool,
) ([]page.RowID, error) {
	ov, ok := v.(table.IndexOverlay)
	if !ok {
		return rowIDs, nil
	}
	staged, err := ov.StagedIndexCandidates(indexName, low, high, lowIncl, highIncl)
	if err != nil {
		return nil, err
	}
	if len(staged) == 0 {
		return rowIDs, nil
	}
	if unique {
		for _, id := range staged {
			if !slices.Contains(rowIDs, id) {
				rowIDs = append(rowIDs, id)
			}
		}
		return rowIDs, nil
	}
	seen := make(map[page.RowID]struct{}, len(rowIDs)+len(staged))
	for _, id := range rowIDs {
		seen[id] = struct{}{}
	}
	for _, id := range staged {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		rowIDs = append(rowIDs, id)
	}
	return rowIDs, nil
}

// indexKeyForTarget encodes a query target value for tree lookup. A false
// second return means the tree cannot serve this target (NULL, or a value
// whose type has no encoding for this column) and the caller must fall back
// to the full scan.
func indexKeyForTarget(meta table.ColumnMeta, val any) ([]byte, bool) {
	key, ok, err := index.EncodeIndexKey(meta.KeyMeta(), val)
	if err != nil || !ok {
		return nil, false
	}
	return key, true
}

func (op *IndexScanOperator) Next(ctx context.Context) (*Tuple, error) {
	if err := CheckContext(ctx); err != nil {
		return nil, err
	}
	if op.fallbackSortOp != nil {
		return op.fallbackSortOp.Next(ctx)
	}
	if op.iter != nil {
		return op.nextFromScan(ctx)
	}
	if op.keyCovered {
		return op.nextFromEntries(ctx)
	}
	return op.nextFromRowIDs(ctx)
}

// nextFromEntries returns candidates a key-covered probe collected, building each
// row's projected values from the leaf key rather than decoding its base row. A
// candidate the predicate rejects is skipped, so results are identical to the
// base-decode path even when the key encoding collapses distinct values.
func (op *IndexScanOperator) nextFromEntries(ctx context.Context) (*Tuple, error) {
	for op.cursor < len(op.entries) {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		e := op.entries[op.cursor]
		op.cursor++
		vals, derr := op.coveredValues(e.Key)
		if derr != nil {
			return nil, derr
		}
		op.tuple.RowID = e.RowID
		op.tuple.Values = vals
		ok, merr := op.matchesRow(&op.tuple)
		if merr != nil {
			return nil, merr
		}
		if ok {
			return &op.tuple, nil
		}
	}
	return nil, io.EOF
}

// coveredValues builds one key-covered candidate's row values: the projected
// index columns are decoded from the leaf key, and every other column is nil (the
// projection selects only index columns). A single-column index stores the raw
// key; a composite index stores the escaped, terminated components. The returned
// slice is reused across candidates, so a caller that retains it must copy it.
func (op *IndexScanOperator) coveredValues(key []byte) ([]any, error) {
	if cap(op.coveredVals) < op.schemaWidth {
		op.coveredVals = make([]any, op.schemaWidth)
	}
	vals := op.coveredVals[:op.schemaWidth]
	clear(vals)
	if op.compositePrefix {
		comps, scratch, err := index.DecodeCompositeComponentsInto(
			op.compScratch, op.indexMetas, key, op.keyScratch,
		)
		if err != nil {
			return nil, err
		}
		op.compScratch = comps
		op.keyScratch = scratch
		for j, col := range op.coveredCols {
			vals[col] = comps[op.coveredComp[j]]
		}
		return vals, nil
	}
	v, err := index.DecodeIndexKey(op.indexMetas[0], key)
	if err != nil {
		return nil, err
	}
	for _, col := range op.coveredCols {
		vals[col] = v
	}
	return vals, nil
}

// nextFromRowIDs decodes candidates from the index tree one at a time. A stale
// entry (a row the tree still points at but the heap no longer serves) and a
// candidate the predicate rejects are skipped without being returned.
func (op *IndexScanOperator) nextFromRowIDs(ctx context.Context) (*Tuple, error) {
	for op.cursor < len(op.rowIDs) {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		rowID := op.rowIDs[op.cursor]
		op.cursor++
		row, overBuf, rerr := table.RowAtProjectedIntoBuf(op.bound, op.decodeBuf, op.overflowBuf, rowID, op.Project)
		op.overflowBuf = overBuf
		if rerr != nil {
			if errors.Is(rerr, page.ErrSlotDeleted) || errors.Is(rerr, page.ErrInvalidSlotIndex) {
				continue // stale entry; DML maintenance keeps these in sync
			}
			return nil, rerr
		}
		op.decodeBuf = row
		op.candidatesDecoded++
		op.tuple.RowID = rowID
		op.tuple.Values = row
		ok, merr := op.matchesRow(&op.tuple)
		if merr != nil {
			return nil, merr
		}
		if ok {
			return &op.tuple, nil
		}
	}
	return nil, io.EOF
}

// nextFromScan drains the fallback full scan one row at a time.
func (op *IndexScanOperator) nextFromScan(ctx context.Context) (*Tuple, error) {
	for {
		if err := CheckContext(ctx); err != nil {
			return nil, err
		}
		row, rerr := op.iter.Next()
		if errors.Is(rerr, io.EOF) {
			_ = op.iter.Close()
			op.iter = nil
			return nil, io.EOF
		}
		if rerr != nil {
			return nil, rerr
		}
		op.tuple.RowID = row.RowID
		op.tuple.Values = row.Values
		ok, merr := op.matchesRow(&op.tuple)
		if merr != nil {
			return nil, merr
		}
		if ok {
			return &op.tuple, nil
		}
	}
}

const maxRetainedOverflowBuf = 512 * 1024

func retainByteBuf(b []byte) []byte {
	if cap(b) > maxRetainedOverflowBuf {
		return nil
	}
	return b[:0]
}

func (op *IndexScanOperator) Close() error {
	op.reset()
	op.rowIDs = op.rowIDs[:0]
	op.decodeBuf = nil
	op.overflowBuf = retainByteBuf(op.overflowBuf)
	op.coveredVals = nil
	op.compScratch = nil
	op.keyScratch = nil
	op.coveredCols = nil
	op.coveredComp = nil
	op.indexMetas = nil
	op.bound = nil
	// entries and rowIDs are truncated, not released, so cached plans reuse
	// their backing arrays across executions.
	return nil
}

func (op *IndexScanOperator) Schema() []string {
	if op.table == nil {
		return nil
	}
	return op.table.Schema()
}

// FindMatchingIndex returns the metadata of a value index whose leading column
// is the named column. A single-column index serves an exact-key probe; a
// multi-column index serves a leading-column prefix probe. A full-text
// (trigram) index is skipped: its keys are trigrams, not values, so it cannot
// serve a value predicate (that is FindTextIndex's job).
func FindMatchingIndex(view table.View, column string) (table.IndexMeta, bool) {
	if view == nil {
		return table.IndexMeta{}, false
	}
	for _, idx := range view.Indexes() {
		if idx.IsText {
			continue
		}
		if len(idx.Columns) > 0 && strings.EqualFold(idx.Columns[0], column) {
			return idx, true
		}
	}
	return table.IndexMeta{}, false
}
