package exec

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

type indexScanOp struct {
	opBase
	tmpl         *compiledIndexScan
	reader       countingPageReader
	index        btree.Index
	table        btree.Table
	keyRange     resolvedIndexRange
	rangeScratch indexRangeScratch
	hasResume    bool
	resumeKey    []byte
	resumeRK     int64
	rkBatch      []int64
	outChunk     *eval.Chunk
	valBuf       []record.Value
	keyScratch   []byte
	rowScratch   []byte
	truncRowBuf  []record.Value
	keyBuf       []record.Value
	incBuf       []record.Value
	remaining    int64
	curBatchCap  int
	uniqueDone   bool
	indexEOF     bool
}

func (o *indexScanOp) initRunState(params eval.Params) error {
	if o.env.pageReader == nil {
		return fmt.Errorf("%w: IndexScan requires PageReader", ErrInvalidArgument)
	}
	o.startRun()
	o.copyParamsInPlace(params)
	o.reader = countingPageReader{inner: o.env.pageReader}
	o.index = btree.Index{
		Root:          o.tmpl.index.RootPageID,
		Unique:        o.tmpl.index.Unique,
		MaxValueBytes: o.env.maxValueBytes,
	}
	if !o.tmpl.indexOnly {
		o.table = btree.Table{
			Root:          o.tmpl.table.RootPageID,
			MaxValueBytes: o.env.maxValueBytes,
		}
	}
	return nil
}

func (o *indexScanOp) prepareProbe() error {
	o.hasResume = false
	o.resumeKey = o.resumeKey[:0]
	o.resumeRK = 0
	o.rkBatch = o.rkBatch[:0]
	o.uniqueDone = false
	o.indexEOF = false
	o.remaining = o.tmpl.limitHint
	maxBatch := indexFetchBatchSize
	if o.tmpl.indexOnly {
		maxBatch = eval.DefaultBatchSize
	}
	o.curBatchCap = maxBatch
	if o.tmpl.batchSizeHint > 0 && o.tmpl.batchSizeHint < maxBatch {
		o.curBatchCap = o.tmpl.batchSizeHint
	}

	var ectx eval.EvalContext
	kr, err := resolveIndexKeyRange(o.tmpl, o.initEvalContext(&ectx, nil), &o.rangeScratch)
	if err != nil {
		return err
	}
	o.keyRange = kr
	if kr.empty {
		o.indexEOF = true
		return nil
	}

	if o.outChunk == nil {
		initCap := indexFetchBatchSize
		switch {
		case kr.isUniqueExact:
			initCap = 1
		case o.tmpl.limitHint > 0:
			initCap = max(int(min(o.tmpl.limitHint, int64(maxBatch))), 1)
		case o.tmpl.batchSizeHint > 0:
			initCap = max(min(o.tmpl.batchSizeHint, maxBatch), 1)
		}
		ch, err := eval.NewChunk(o.outSchema, initCap, o.mem)
		if err != nil {
			return err
		}
		o.outChunk = ch
		o.stats.AllocBytes += ch.EstimatedBytes()
	}
	return nil
}

func (o *indexScanOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.Close(); err != nil {
		return err
	}
	if err := o.initRunState(o.params); err != nil {
		return err
	}
	return o.prepareProbe()
}

func (o *indexScanOp) resetProbe(ctx context.Context, params eval.Params) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if !o.opened || o.closed {
		if err := o.initRunState(params); err != nil {
			return err
		}
	} else {
		o.copyParamsInPlace(params)
	}
	return o.prepareProbe()
}

func (o *indexScanOp) releaseProbePins() error {
	return nil
}

func (o *indexScanOp) positionIndexCursor(ctx context.Context, cur *btree.IndexCursor) (bool, error) {
	if o.hasResume {
		ok, err := cur.SeekLower(ctx, o.resumeKey, o.resumeRK)
		if err != nil || !ok {
			return false, err
		}
		if !o.tmpl.reverse {
			return cur.Next(ctx)
		}
		return cur.Prev(ctx)
	}
	if !o.tmpl.reverse {
		if o.keyRange.loKey != nil {
			return cur.Seek(ctx, o.keyRange.loKey)
		}
		return cur.First(ctx)
	}
	if o.keyRange.hiKey != nil {
		ok, err := cur.Seek(ctx, o.keyRange.hiKey)
		if err != nil {
			return false, err
		}
		if !ok {
			return cur.Last(ctx)
		}
		return cur.Prev(ctx)
	}
	return cur.Last(ctx)
}

func (o *indexScanOp) indexKeyInRange(k []byte) bool {
	if !o.tmpl.reverse {
		return o.keyRange.hiKey == nil || bytes.Compare(k, o.keyRange.hiKey) < 0
	}
	return o.keyRange.loKey == nil || bytes.Compare(k, o.keyRange.loKey) >= 0
}

// fetchRowKeyBatch collects <= indexFetchBatchSize RowKeys and closes the IndexCursor
// before returning so no secondary-index and primary-table leaf pins are ever held simultaneously.
func (o *indexScanOp) fetchRowKeyBatch(ctx context.Context, maxKeys int) error {
	o.rkBatch = o.rkBatch[:0]
	cur, err := o.index.OpenCursor(ctx, &o.reader)
	if err != nil {
		return err
	}
	defer func() { _ = cur.Close() }()

	ok, err := o.positionIndexCursor(ctx, cur)
	if err != nil {
		return err
	}
	if !ok {
		o.indexEOF = true
		return nil
	}

	for cur.Valid() {
		k := cur.KeyInto(o.keyScratch)
		o.keyScratch = retainRowScratch(o.keyScratch, k)
		if !o.indexKeyInRange(k) {
			o.indexEOF = true
			return nil
		}
		rk := cur.RowKey()
		o.rkBatch = append(o.rkBatch, rk)
		if len(o.rkBatch) >= maxKeys {
			// Save resumeKey only once per batch while leaf remains pinned.
			o.hasResume = true
			o.resumeKey = append(o.resumeKey[:0], k...)
			o.resumeRK = rk
			return nil
		}

		var stepOK bool
		if !o.tmpl.reverse {
			stepOK, err = cur.Next(ctx)
		} else {
			stepOK, err = cur.Prev(ctx)
		}
		if err != nil {
			return err
		}
		if !stepOK {
			o.indexEOF = true
			return nil
		}
	}
	return nil
}

func compareTruncCheckValue(tc *truncatedBoundCheck, val record.Value) (bool, error) {
	if val.IsNull() {
		return false, nil
	}
	expType := record.TypeNull
	if tc.hasLo {
		expType = tc.loVal.Type()
	} else if tc.hasHi {
		expType = tc.hiVal.Type()
	}
	if expType != record.TypeNull && val.Type() != expType {
		return false, nil
	}
	opts := valcmp.CompareOptions{LeftEnumID: tc.enumID, RightEnumID: tc.enumID}
	if tc.hasLo {
		tri, c, err := valcmp.Compare3VL(val, tc.loVal, opts)
		if err != nil {
			return false, err
		}
		if tri == valcmp.TriUnknown || c < 0 || (c == 0 && !tc.loIncl) {
			return false, nil
		}
	}
	if tc.hasHi {
		tri, c, err := valcmp.Compare3VL(val, tc.hiVal, opts)
		if err != nil {
			return false, err
		}
		if tri == valcmp.TriUnknown || c > 0 || (c == 0 && !tc.hiIncl) {
			return false, nil
		}
	}
	return true, nil
}

func collectExecReferencedCols(expr ir.Expr, needed []bool, needAll *bool) {
	if expr == nil || *needAll {
		return
	}
	switch ex := expr.(type) {
	case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.Param:
		return
	case *ir.ColumnRef:
		if ex.Index >= 0 && ex.Index < len(needed) {
			needed[ex.Index] = true
		} else {
			*needAll = true
		}
	case *ir.ExcludedRef, *ir.RowRef:
		*needAll = true
	case *ir.Unary:
		collectExecReferencedCols(ex.Expr, needed, needAll)
	case *ir.IsNull:
		collectExecReferencedCols(ex.Expr, needed, needAll)
	case *ir.Binary:
		collectExecReferencedCols(ex.Left, needed, needAll)
		collectExecReferencedCols(ex.Right, needed, needAll)
	case *ir.Call:
		for _, a := range ex.Args {
			collectExecReferencedCols(a.Value, needed, needAll)
		}
	case *ir.FString:
		for _, p := range ex.Parts {
			collectExecReferencedCols(p.Expr, needed, needAll)
		}
	case *ir.Array:
		for _, it := range ex.Items {
			collectExecReferencedCols(it, needed, needAll)
		}
	case *ir.Tuple:
		for _, f := range ex.Fields {
			collectExecReferencedCols(f.Value, needed, needAll)
		}
	case *ir.Range:
		collectExecReferencedCols(ex.Start, needed, needAll)
		collectExecReferencedCols(ex.End, needed, needAll)
	case *ir.Case:
		for _, br := range ex.Branches {
			collectExecReferencedCols(br.Condition, needed, needAll)
			collectExecReferencedCols(br.Value, needed, needAll)
		}
	default:
		*needAll = true
	}
}

func (o *indexScanOp) matchesTruncCheck(ctx context.Context, rowBytes []byte) (bool, error) {
	tc := o.keyRange.truncCheck
	if tc == nil {
		return true, nil
	}
	var reservedToast int64
	defer func() {
		if o.mem != nil && reservedToast > 0 {
			o.mem.Release(reservedToast)
		}
	}()
	if tc.keyEval != nil {
		rowVals, err := record.DecodeRow(rowBytes, o.tmpl.recSchema, o.truncRowBuf[:0])
		if err != nil {
			return false, err
		}
		for i := range rowVals {
			if !rowVals[i].IsToast() {
				continue
			}
			if !tc.needAll && (i >= len(tc.needCols) || !tc.needCols[i]) {
				continue
			}
			resolved, res, err := detoastValueBudgeted(
				ctx,
				&o.reader,
				o.mem,
				o.tmpl.recSchema.Column(i),
				rowVals[i],
				o.env.maxValueBytes,
			)
			if err != nil {
				return false, err
			}
			reservedToast += res
			rowVals[i] = resolved
		}
		o.truncRowBuf = rowVals
		ectx := o.evalContext(nil)
		ectx.Row = eval.SliceRowView(rowVals)
		ectx.DisallowVolatile = true
		val, err := tc.keyEval.EvalRow(ectx)
		if err != nil {
			return false, err
		}
		return compareTruncCheckValue(tc, val)
	}
	targetCol := tc.colIdx
	if len(tc.keyPath) > 0 {
		targetCol = tc.subCol
	}
	cell, err := record.ProjectColumn(rowBytes, o.tmpl.recSchema, targetCol)
	if err != nil {
		return false, err
	}
	colSpec := o.tmpl.recSchema.Column(targetCol)
	val, err := record.DecodeCell(cell, colSpec)
	if err != nil {
		return false, err
	}
	if val.IsToast() {
		var res int64
		val, res, err = detoastValueBudgeted(ctx, &o.reader, o.mem, colSpec, val, o.env.maxValueBytes)
		if err != nil {
			return false, err
		}
		reservedToast += res
	}
	for _, idx := range tc.keyPath {
		if val.IsNull() {
			break
		}
		fields := val.StructFields()
		if idx < 0 || idx >= len(fields) {
			return false, fmt.Errorf("%w: composite key field %d out of range", ErrInvalidArgument, idx)
		}
		val = fields[idx]
	}
	return compareTruncCheckValue(tc, val)
}

func (o *indexScanOp) matchesTruncCheckFromKey(keyVals []record.Value) (bool, error) {
	tc := o.keyRange.truncCheck
	if tc == nil {
		return true, nil
	}
	if tc.keyPos < 0 || tc.keyPos >= len(keyVals) {
		return false, fmt.Errorf("%w: truncated check key %d missing from index key", ErrInvalidArgument, tc.keyPos)
	}
	return compareTruncCheckValue(tc, keyVals[tc.keyPos])
}

func (o *indexScanOp) appendIndexOnlyRow(rk int64, keyBytes, incBytes []byte) (bool, error) {
	var err error
	if o.tmpl.needKey || o.keyRange.truncCheck != nil {
		specs := o.keyRange.usedSpecs
		if len(specs) == 0 {
			specs = o.tmpl.keySpecs
		}
		o.keyBuf, err = record.DecodeKey(keyBytes, specs, o.keyBuf[:0])
		if err != nil {
			return false, err
		}
	}
	if o.keyRange.truncCheck != nil {
		match, err := o.matchesTruncCheckFromKey(o.keyBuf)
		if err != nil {
			return false, err
		}
		if !match {
			return false, nil
		}
	}
	if o.tmpl.needInclude {
		if o.tmpl.incSchema == nil {
			return false, fmt.Errorf("%w: IndexOnlyScan missing include schema", ErrInvalidArgument)
		}
		o.incBuf, err = record.DecodeRow(incBytes, o.tmpl.incSchema, o.incBuf[:0])
		if err != nil {
			return false, err
		}
	}
	vals := o.valBuf[:len(o.tmpl.indexOnlyMap)]
	for i, m := range o.tmpl.indexOnlyMap {
		switch m.source {
		case idxColRowKey:
			vals[i] = record.IntValue(rk)
		case idxColKey:
			vals[i] = o.keyBuf[m.pos]
		case idxColInclude:
			vals[i] = o.incBuf[m.pos]
		}
	}
	if err := o.outChunk.AppendRow(vals); err != nil {
		return false, err
	}
	return true, nil
}

func (o *indexScanOp) nextIndexOnlyBatch(ctx context.Context) (*eval.Chunk, error) {
	for !o.indexEOF {
		if o.tmpl.limitHint > 0 && o.remaining <= 0 {
			o.indexEOF = true
			return nil, nil
		}
		batchCap := o.curBatchCap
		if o.tmpl.limitHint > 0 && o.remaining < int64(batchCap) {
			batchCap = int(o.remaining)
		}

		cur, err := o.index.OpenCursor(ctx, &o.reader)
		if err != nil {
			return nil, err
		}
		ok, err := o.positionIndexCursor(ctx, cur)
		if err != nil {
			_ = cur.Close()
			return nil, err
		}
		if !ok {
			_ = cur.Close()
			o.indexEOF = true
			return nil, nil
		}

		zeroColFast := len(o.tmpl.indexOnlyMap) == 0 && o.keyRange.truncCheck == nil && !o.outChunk.HasSel
		prevBytes := o.outChunk.EstimatedBytes()
		for o.outChunk.Len < batchCap && cur.Valid() {
			k := cur.KeyInto(o.keyScratch)
			o.keyScratch = retainRowScratch(o.keyScratch, k)
			if !o.indexKeyInRange(k) {
				o.indexEOF = true
				break
			}
			var rk int64
			added := true
			if zeroColFast {
				o.outChunk.Len++
			} else {
				rk = cur.RowKey()
				var incBytes []byte
				if o.tmpl.needInclude {
					incBytes, err = cur.Include(ctx)
					if err != nil {
						addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
						_ = cur.Close()
						return nil, err
					}
				}
				added, err = o.appendIndexOnlyRow(rk, k, incBytes)
				if err != nil {
					addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
					_ = cur.Close()
					return nil, err
				}
			}
			if added && o.tmpl.limitHint > 0 {
				o.remaining--
				if o.remaining <= 0 {
					o.indexEOF = true
					break
				}
			}
			if o.outChunk.Len >= batchCap {
				// Save resumeKey only once per batch while leaf remains pinned.
				if zeroColFast {
					rk = cur.RowKey()
				}
				o.hasResume = true
				o.resumeKey = append(o.resumeKey[:0], k...)
				o.resumeRK = rk
				break
			}

			var stepOK bool
			if !o.tmpl.reverse {
				stepOK, err = cur.Next(ctx)
			} else {
				stepOK, err = cur.Prev(ctx)
			}
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				_ = cur.Close()
				return nil, err
			}
			if !stepOK {
				o.indexEOF = true
				break
			}
		}
		if !zeroColFast {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
		}
		if err := cur.Close(); err != nil {
			return nil, err
		}
		if o.outChunk.LogicalLen() > 0 {
			if o.tmpl.batchSizeHint > 0 && o.curBatchCap < eval.DefaultBatchSize {
				o.curBatchCap = min(o.curBatchCap*2, eval.DefaultBatchSize)
			}
			o.stats.RowsOut += int64(o.outChunk.LogicalLen())
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}
	return nil, nil
}

func (o *indexScanOp) Next(ctx context.Context) (*eval.Chunk, error) {
	var start time.Time
	collectStats := o.env != nil && o.env.collectStats
	if collectStats {
		start = time.Now()
	}
	defer func() {
		o.stats.PagesRead = o.reader.reads
		if collectStats {
			o.stats.Duration += time.Since(start)
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.keyRange.empty || o.outChunk == nil {
		return nil, nil
	}
	o.outChunk.Reset()

	if o.keyRange.isUniqueExact {
		if o.uniqueDone {
			return nil, nil
		}
		o.uniqueDone = true
		rk, incBytes, found, err := o.index.LookupUnique(ctx, &o.reader, o.keyRange.exactKey)
		if err != nil || !found {
			return nil, err
		}
		if o.tmpl.indexOnly {
			prevBytes := o.outChunk.EstimatedBytes()
			added, err := o.appendIndexOnlyRow(rk, o.keyRange.exactKey, incBytes)
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			if err != nil || !added {
				return nil, err
			}
			o.stats.RowsOut++
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
		rowBytes, tblFound, err := o.table.GetInto(ctx, &o.reader, rk, o.rowScratch[:0])
		o.rowScratch = retainRowScratch(o.rowScratch, rowBytes)
		if err != nil {
			return nil, err
		}
		if !tblFound {
			return nil, fmt.Errorf("%w: index rowKey %d missing in table", btree.ErrCorruptTree, rk)
		}
		prevBytes := o.outChunk.EstimatedBytes()
		vb, err := decodeProjectedRowIntoChunk(
			ctx, &o.reader, rk, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
			o.tmpl.rowKeyPos, o.env.maxValueBytes, o.mem, o.valBuf, o.outChunk,
		)
		o.valBuf = vb
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		if err != nil {
			return nil, err
		}
		o.stats.RowsOut++
		o.stats.ChunksOut++
		return o.outChunk, nil
	}

	if o.tmpl.indexOnly {
		return o.nextIndexOnlyBatch(ctx)
	}

	for !o.indexEOF {
		if o.tmpl.limitHint > 0 && o.remaining <= 0 {
			o.indexEOF = true
			return nil, nil
		}
		maxKeys := o.curBatchCap
		if o.tmpl.limitHint > 0 {
			remKeys := int(min(o.remaining, int64(indexFetchBatchSize)))
			if o.keyRange.truncCheck != nil {
				remKeys = max(remKeys, 8)
			}
			maxKeys = min(maxKeys, remKeys)
		}
		if maxKeys < 1 {
			maxKeys = 1
		}
		if err := o.fetchRowKeyBatch(ctx, maxKeys); err != nil {
			return nil, err
		}
		if len(o.rkBatch) == 0 {
			return nil, nil
		}
		if o.tmpl.unordered && len(o.rkBatch) > 1 {
			slices.Sort(o.rkBatch)
		}

		prevBytes := o.outChunk.EstimatedBytes()
		for _, rk := range o.rkBatch {
			rowBytes, found, err := o.table.GetInto(ctx, &o.reader, rk, o.rowScratch[:0])
			o.rowScratch = retainRowScratch(o.rowScratch, rowBytes)
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				return nil, err
			}
			if !found {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				return nil, fmt.Errorf("%w: index rowKey %d missing in table", btree.ErrCorruptTree, rk)
			}
			if o.keyRange.truncCheck != nil {
				match, err := o.matchesTruncCheck(ctx, rowBytes)
				if err != nil {
					addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
					return nil, err
				}
				if !match {
					continue
				}
			}
			vb, err := decodeProjectedRowIntoChunk(
				ctx, &o.reader, rk, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
				o.tmpl.rowKeyPos, o.env.maxValueBytes, o.mem, o.valBuf, o.outChunk,
			)
			o.valBuf = vb
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				return nil, err
			}
			if o.tmpl.limitHint > 0 {
				o.remaining--
				if o.remaining <= 0 {
					o.indexEOF = true
					break
				}
			}
		}
		addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
		if o.outChunk.LogicalLen() > 0 {
			if o.tmpl.batchSizeHint > 0 && o.curBatchCap < indexFetchBatchSize {
				o.curBatchCap = min(o.curBatchCap*2, indexFetchBatchSize)
			}
			o.stats.RowsOut += int64(o.outChunk.LogicalLen())
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}
	return nil, nil
}

func (o *indexScanOp) Close() error {
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.rkBatch = o.rkBatch[:0]
	o.rowScratch = nil
	o.keyScratch = nil
	o.truncRowBuf = o.truncRowBuf[:0]
	o.keyBuf = o.keyBuf[:0]
	o.incBuf = o.incBuf[:0]
	o.hasResume = false
	o.closed = true
	return nil
}

func (o *indexScanOp) Children() []Operator { return nil }
func (o *indexScanOp) Explain() ExplainNode {
	name := "IndexScan"
	if o.tmpl.indexOnly {
		name = "IndexOnlyScan"
	}
	return o.buildExplain(name, o.tmpl.explainStr, nil)
}

func (o *indexScanOp) Rebind(params eval.Params) error {
	err := o.Close()
	o.params = slices.Clone(params)
	return err
}
