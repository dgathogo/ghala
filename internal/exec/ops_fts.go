package exec

import (
	"context"
	"fmt"
	"slices"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/fts"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

const (
	ftsHitMemBytes        int64 = 24
	trigramRowKeyMemBytes int64 = 16
)

type ftsProjSlotKind uint8

const (
	ftsSlotTableCol ftsProjSlotKind = iota
	ftsSlotRowKey
	ftsSlotScore
)

type ftsProjSlot struct {
	kind   ftsProjSlotKind
	recPos int
}

func splitFTSProjectedCols(
	cols []uint16,
	totalCols int,
) (slots []ftsProjSlot, recInts []int, err error) {
	slots = make([]ftsProjSlot, len(cols))
	recInts = make([]int, 0, len(cols))
	for i, c := range cols {
		switch {
		case c == plan.RowKeyColumn:
			slots[i] = ftsProjSlot{kind: ftsSlotRowKey, recPos: -1}
		case c == plan.FTSScoreColumn:
			slots[i] = ftsProjSlot{kind: ftsSlotScore, recPos: -1}
		case int(c) < totalCols:
			slots[i] = ftsProjSlot{kind: ftsSlotTableCol, recPos: len(recInts)}
			recInts = append(recInts, int(c))
		default:
			return nil, nil, fmt.Errorf(
				"%w: projected column %d out of range [0..%d)",
				ErrInvalidArgument,
				c,
				totalCols,
			)
		}
	}
	return slots, recInts, nil
}

func ftsColumnTypes(tbl *catalog.TableDef, prqlCols []ir.Column, proj []uint16) []eval.ColumnType {
	out := eval.ColumnTypesFromPRQL(prqlCols, nil)
	if len(out) != len(proj) {
		return out
	}
	for i, ord := range proj {
		switch {
		case ord == plan.RowKeyColumn:
			out[i].Type = record.TypeInt
			out[i].Nullable = false
		case ord == plan.FTSScoreColumn:
			out[i].Type = record.TypeFloat
			out[i].Nullable = false
		case tbl != nil && int(ord) < len(tbl.Columns):
			out[i].Nullable = tbl.Columns[ord].Nullable
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// FTSSearch Operator
// ---------------------------------------------------------------------------

type compiledFTSSearch struct {
	table         *catalog.TableDef
	textIndex     *catalog.TextIndexDef
	recSchema     *record.Schema
	queryEval     *eval.ExprEvaluator
	allowedFields []bool
	weights       []float64
	mode          fts.QueryMode
	topK          int
	slots         []ftsProjSlot
	recProjInts   []int
	outSchema     []eval.ColumnType
	prqlCols      []ir.Column
	explainStr    string
}

func compileFTSSearchNode(n *plan.PhysicalFTSSearch) (*compiledFTSSearch, error) {
	if n.Table == nil || n.Table.RecordSchema() == nil || n.TextIndex == nil {
		return nil, fmt.Errorf("%w: FTSSearch missing table, schema, or text index", ErrInvalidArgument)
	}
	if n.Query == nil {
		return nil, fmt.Errorf("%w: FTSSearch missing query expression", ErrInvalidArgument)
	}
	qEval, err := eval.NewExprEvaluator(n.Query, nil, nil)
	if err != nil {
		return nil, err
	}
	recSchema := n.Table.RecordSchema()
	slots, recProjInts, err := splitFTSProjectedCols(n.ProjectedCols, recSchema.NumColumns())
	if err != nil {
		return nil, err
	}
	mode := fts.QueryMode(n.Mode)
	if mode == "" {
		mode = fts.ModeForgiving
	}
	return &compiledFTSSearch{
		table:         n.Table,
		textIndex:     n.TextIndex,
		recSchema:     recSchema,
		queryEval:     qEval,
		allowedFields: slices.Clone(n.AllowedFields),
		weights:       slices.Clone(n.Weights),
		mode:          mode,
		topK:          n.TopK,
		slots:         slots,
		recProjInts:   recProjInts,
		outSchema:     ftsColumnTypes(n.Table, n.Columns, n.ProjectedCols),
		prqlCols:      clonePRQLCols(n.Columns),
		explainStr:    n.Explain(),
	}, nil
}

func (c *compiledFTSSearch) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledFTSSearch) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledFTSSearch) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &ftsSearchOp{
		opBase:    newOpBase(env, c.outSchema, params),
		tmpl:      c,
		recValBuf: make([]record.Value, len(c.recProjInts)),
		outRowBuf: make([]record.Value, len(c.slots)),
	}, nil
}

type ftsSearchOp struct {
	opBase
	tmpl          *compiledFTSSearch
	reader        countingPageReader
	table         btree.Table
	hits          []ftsindex.SearchHit
	cursor        int
	reservedBytes int64
	outChunk      *eval.Chunk
	recValBuf     []record.Value
	outRowBuf     []record.Value
	rowScratch    []byte
}

func (o *ftsSearchOp) Open(ctx context.Context) error {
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
	o.startRun()
	o.cursor = 0
	o.hits = nil

	if o.env.pageReader == nil {
		return fmt.Errorf("%w: FTSSearch requires PageReader", ErrInvalidArgument)
	}
	o.reader = countingPageReader{inner: o.env.pageReader}
	o.table = btree.Table{
		Root:          o.tmpl.table.RootPageID,
		MaxValueBytes: o.env.maxValueBytes,
	}

	qVal, err := o.tmpl.queryEval.EvalRow(o.evalContext(nil))
	if err != nil {
		return err
	}
	if qVal.IsNull() {
		return nil
	}
	if qVal.Type() != record.TypeText {
		return fmt.Errorf("%w: search query must be text, got %s", record.ErrTypeMismatch, qVal.Type())
	}

	prevReads := o.reader.reads
	var reserveFn func(int) error
	if o.mem != nil {
		reserveFn = func(count int) error {
			delta := int64(count) * ftsHitMemBytes
			if err := o.mem.Reserve(delta); err != nil {
				return err
			}
			o.reservedBytes += delta
			o.stats.AllocBytes += delta
			return nil
		}
	}
	hits, err := ftsindex.Search(ctx, &o.reader, o.tmpl.textIndex.RootPageID, qVal.Text(), ftsindex.SearchOptions{
		Mode:          o.tmpl.mode,
		ColumnNames:   o.tmpl.textIndex.Columns,
		AllowedFields: o.tmpl.allowedFields,
		Weights:       o.tmpl.weights,
		TopK:          o.tmpl.topK,
		Cache:         o.env.ftsCache,
		Reserve:       reserveFn,
	})
	o.stats.PagesRead += o.reader.reads - prevReads
	if err != nil {
		o.releaseReserved()
		return err
	}
	if len(hits) == 0 {
		o.releaseReserved()
		return nil
	}

	needMem := int64(len(hits)) * ftsHitMemBytes
	if needMem > o.reservedBytes && o.mem != nil {
		delta := needMem - o.reservedBytes
		if err := o.mem.Reserve(delta); err != nil {
			o.releaseReserved()
			return err
		}
		o.reservedBytes = needMem
		o.stats.AllocBytes += delta
	}

	ch, err := eval.NewChunk(o.outSchema, eval.DefaultBatchSize, o.mem)
	if err != nil {
		o.releaseReserved()
		return err
	}
	o.outChunk = ch
	o.stats.AllocBytes += ch.EstimatedBytes()
	o.hits = hits
	return nil
}

func (o *ftsSearchOp) releaseReserved() {
	if o.mem != nil && o.reservedBytes > 0 {
		o.mem.Release(o.reservedBytes)
		o.reservedBytes = 0
	}
}

func (o *trigramScanOp) releaseReserved() {
	if o.mem != nil && o.reservedBytes > 0 {
		o.mem.Release(o.reservedBytes)
		o.reservedBytes = 0
	}
}

func (o *ftsSearchOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.outChunk == nil || o.cursor >= len(o.hits) {
		return nil, nil
	}

	o.outChunk.Reset()
	prevReads := o.reader.reads
	prevBytes := o.outChunk.EstimatedBytes()
	end := min(o.cursor+eval.DefaultBatchSize, len(o.hits))
	for _, hit := range o.hits[o.cursor:end] {
		var recVals []record.Value
		if len(o.tmpl.recProjInts) > 0 {
			rowBytes, found, err := o.table.GetInto(ctx, &o.reader, hit.RowKey, o.rowScratch[:0])
			o.rowScratch = retainRowScratch(o.rowScratch, rowBytes)
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, err
			}
			if !found {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, fmt.Errorf("%w: FTSSearch rowKey %d missing in table", btree.ErrCorruptTree, hit.RowKey)
			}
			recVals, err = record.ProjectColumns(rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts, o.recValBuf[:0])
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, err
			}
			o.recValBuf = recVals
			var reservedToast int64
			releaseToast := func() {
				if o.mem != nil && reservedToast > 0 {
					o.mem.Release(reservedToast)
					reservedToast = 0
				}
			}
			for i, colIdx := range o.tmpl.recProjInts {
				if !recVals[i].IsToast() {
					continue
				}
				resolved, res, err := detoastValueBudgeted(
					ctx, &o.reader, o.mem, o.tmpl.recSchema.Column(colIdx), recVals[i], o.env.maxValueBytes,
				)
				if err != nil {
					releaseToast()
					addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
					o.stats.PagesRead += o.reader.reads - prevReads
					return nil, err
				}
				reservedToast += res
				recVals[i] = resolved
			}

			for i, sl := range o.tmpl.slots {
				switch sl.kind {
				case ftsSlotScore:
					o.outRowBuf[i] = record.FloatValue(hit.Score)
				case ftsSlotRowKey:
					o.outRowBuf[i] = record.IntValue(hit.RowKey)
				default:
					o.outRowBuf[i] = recVals[sl.recPos]
				}
			}
			err = o.outChunk.AppendRow(o.outRowBuf)
			releaseToast()
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, err
			}
			continue
		}

		for i, sl := range o.tmpl.slots {
			if sl.kind == ftsSlotScore {
				o.outRowBuf[i] = record.FloatValue(hit.Score)
			} else {
				o.outRowBuf[i] = record.IntValue(hit.RowKey)
			}
		}
		err := o.outChunk.AppendRow(o.outRowBuf)
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			o.stats.PagesRead += o.reader.reads - prevReads
			return nil, err
		}
	}
	addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)

	o.cursor = end
	o.stats.PagesRead += o.reader.reads - prevReads
	if o.outChunk.LogicalLen() == 0 {
		return nil, nil
	}
	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *ftsSearchOp) Close() error {
	if o.mem != nil && o.reservedBytes > 0 {
		o.mem.Release(o.reservedBytes)
		o.reservedBytes = 0
	}
	o.hits = nil
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.rowScratch = nil
	o.closed = true
	return nil
}

func (o *ftsSearchOp) Children() []Operator { return nil }
func (o *ftsSearchOp) Explain() ExplainNode {
	return o.buildExplain("FTSSearch", o.tmpl.explainStr, nil)
}

func (o *ftsSearchOp) Rebind(params eval.Params) error {
	_ = o.Close()
	o.params = slices.Clone(params)
	return nil
}

// ---------------------------------------------------------------------------
// TrigramScan Operator (Lossless Candidate Pre-Filter)
// ---------------------------------------------------------------------------

type compiledTrigramScan struct {
	table       *catalog.TableDef
	textIndex   *catalog.TextIndexDef
	recSchema   *record.Schema
	trigrams    []string
	patternEval *eval.ExprEvaluator
	isRegex     bool
	projInts    []int
	recProjInts []int
	rowKeyPos   int
	outSchema   []eval.ColumnType
	prqlCols    []ir.Column
	explainStr  string
}

func compileTrigramScanNode(n *plan.PhysicalTrigramScan) (*compiledTrigramScan, error) {
	if n.Table == nil || n.Table.RecordSchema() == nil || n.TextIndex == nil {
		return nil, fmt.Errorf("%w: TrigramScan missing table, schema, or text index", ErrInvalidArgument)
	}
	recSchema := n.Table.RecordSchema()
	projInts, recProjInts, rowKeyPos, err := splitFTSProjectedColsToTableInts(n.ProjectedCols, recSchema.NumColumns())
	if err != nil {
		return nil, err
	}
	var patEval *eval.ExprEvaluator
	if n.PatternExpr != nil {
		patEval, err = eval.NewExprEvaluator(n.PatternExpr, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	return &compiledTrigramScan{
		table:       n.Table,
		textIndex:   n.TextIndex,
		recSchema:   recSchema,
		trigrams:    slices.Clone(n.Trigrams),
		patternEval: patEval,
		isRegex:     n.IsRegex,
		projInts:    projInts,
		recProjInts: recProjInts,
		rowKeyPos:   rowKeyPos,
		outSchema:   tableScanColumnTypes(n.Table, n.Columns, n.ProjectedCols),
		prqlCols:    clonePRQLCols(n.Columns),
		explainStr:  n.Explain(),
	}, nil
}

func splitFTSProjectedColsToTableInts(
	cols []uint16,
	totalCols int,
) (allInts, recInts []int, rowKeyPos int, err error) {
	return splitProjectedCols(cols, totalCols)
}

func (c *compiledTrigramScan) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledTrigramScan) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledTrigramScan) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &trigramScanOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
		valBuf: make([]record.Value, len(c.projInts)),
	}, nil
}

type trigramScanOp struct {
	opBase
	tmpl          *compiledTrigramScan
	reader        countingPageReader
	table         btree.Table
	rowKeys       []int64
	cursor        int
	fallback      bool
	fallbackCur   *btree.TableCursor
	fallbackEOF   bool
	reservedBytes int64
	outChunk      *eval.Chunk
	valBuf        []record.Value
	rowScratch    []byte
}

func (o *trigramScanOp) Open(ctx context.Context) error {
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
	o.startRun()
	o.cursor = 0
	o.rowKeys = nil
	o.fallback = false
	o.fallbackEOF = false

	if o.env.pageReader == nil {
		return fmt.Errorf("%w: TrigramScan requires PageReader", ErrInvalidArgument)
	}
	o.reader = countingPageReader{inner: o.env.pageReader}
	o.table = btree.Table{
		Root:          o.tmpl.table.RootPageID,
		MaxValueBytes: o.env.maxValueBytes,
	}

	tris := o.tmpl.trigrams
	if len(tris) == 0 && o.tmpl.patternEval != nil {
		patVal, err := o.tmpl.patternEval.EvalRow(o.evalContext(nil))
		if err == nil && !patVal.IsNull() && patVal.Type() == record.TypeText {
			extracted, accelerable, terr := fts.ExtractMandatoryTrigrams(patVal.Text(), o.tmpl.isRegex)
			if terr == nil && accelerable && len(extracted) > 0 {
				tris = extracted
			}
		}
	}

	if len(tris) == 0 {
		o.fallback = true
		prevReads := o.reader.reads
		cur, err := o.table.OpenCursor(ctx, &o.reader)
		if err != nil {
			o.stats.PagesRead += o.reader.reads - prevReads
			return err
		}
		ok, err := cur.First(ctx)
		if err != nil {
			_ = cur.Close()
			o.stats.PagesRead += o.reader.reads - prevReads
			return err
		}
		o.stats.PagesRead += o.reader.reads - prevReads
		if !ok {
			_ = cur.Close()
			o.fallbackEOF = true
			return nil
		}
		ch, err := eval.NewChunk(o.outSchema, eval.DefaultBatchSize, o.mem)
		if err != nil {
			_ = cur.Close()
			return err
		}
		o.outChunk = ch
		o.stats.AllocBytes += ch.EstimatedBytes()
		o.fallbackCur = cur
		return nil
	}

	prevReads := o.reader.reads
	var reserveFn func(int) error
	if o.mem != nil {
		reserveFn = func(count int) error {
			delta := int64(count) * trigramRowKeyMemBytes
			if err := o.mem.Reserve(delta); err != nil {
				return err
			}
			o.reservedBytes += delta
			o.stats.AllocBytes += delta
			return nil
		}
	}
	rowKeys, err := ftsindex.IntersectTrigrams(
		ctx,
		&o.reader,
		o.tmpl.textIndex.RootPageID,
		tris,
		ftsindex.TrigramOptions{Cache: o.env.ftsCache, Reserve: reserveFn},
	)
	o.stats.PagesRead += o.reader.reads - prevReads
	if err != nil {
		o.releaseReserved()
		return err
	}
	if len(rowKeys) == 0 {
		o.releaseReserved()
		return nil
	}

	ch, err := eval.NewChunk(o.outSchema, eval.DefaultBatchSize, o.mem)
	if err != nil {
		o.releaseReserved()
		return err
	}
	o.outChunk = ch
	o.stats.AllocBytes += ch.EstimatedBytes()
	o.rowKeys = rowKeys
	return nil
}

func (o *trigramScanOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.outChunk == nil {
		return nil, nil
	}
	if o.fallback {
		return o.nextFallback(ctx)
	}
	if o.cursor >= len(o.rowKeys) {
		return nil, nil
	}

	o.outChunk.Reset()
	prevReads := o.reader.reads
	prevBytes := o.outChunk.EstimatedBytes()
	end := min(o.cursor+eval.DefaultBatchSize, len(o.rowKeys))
	for _, rk := range o.rowKeys[o.cursor:end] {
		if len(o.tmpl.recProjInts) == 0 {
			var vals []record.Value
			if o.tmpl.rowKeyPos >= 0 {
				vals = o.valBuf[:1]
				vals[0] = record.IntValue(rk)
			}
			err := o.outChunk.AppendRow(vals)
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, err
			}
			continue
		}
		rowBytes, found, err := o.table.GetInto(ctx, &o.reader, rk, o.rowScratch[:0])
		o.rowScratch = retainRowScratch(o.rowScratch, rowBytes)
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			o.stats.PagesRead += o.reader.reads - prevReads
			return nil, err
		}
		if !found {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			o.stats.PagesRead += o.reader.reads - prevReads
			return nil, fmt.Errorf("%w: TrigramScan rowKey %d missing in table", btree.ErrCorruptTree, rk)
		}
		vb, err := decodeProjectedRowIntoChunk(
			ctx, &o.reader, rk, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
			o.tmpl.rowKeyPos, o.env.maxValueBytes, o.mem, o.valBuf, o.outChunk,
		)
		o.valBuf = vb
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			o.stats.PagesRead += o.reader.reads - prevReads
			return nil, err
		}
	}
	addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)

	o.cursor = end
	o.stats.PagesRead += o.reader.reads - prevReads
	if o.outChunk.LogicalLen() == 0 {
		return nil, nil
	}
	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *trigramScanOp) nextFallback(ctx context.Context) (*eval.Chunk, error) {
	if o.fallbackEOF || o.fallbackCur == nil || !o.fallbackCur.Valid() {
		return nil, nil
	}
	o.outChunk.Reset()
	prevReads := o.reader.reads
	prevBytes := o.outChunk.EstimatedBytes()
	for o.outChunk.Len < eval.DefaultBatchSize && o.fallbackCur != nil && o.fallbackCur.Valid() {
		k := o.fallbackCur.Key()
		if len(o.tmpl.recProjInts) == 0 {
			var vals []record.Value
			if o.tmpl.rowKeyPos >= 0 {
				vals = o.valBuf[:1]
				vals[0] = record.IntValue(k)
			}
			err := o.outChunk.AppendRow(vals)
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.closeFallbackCur()
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, err
			}
		} else {
			rowBytes, err := o.fallbackCur.Value(ctx)
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.closeFallbackCur()
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, err
			}
			vb, err := decodeProjectedRowIntoChunk(
				ctx, &o.reader, k, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
				o.tmpl.rowKeyPos, o.env.maxValueBytes, o.mem, o.valBuf, o.outChunk,
			)
			o.valBuf = vb
			if err != nil {
				addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
				o.closeFallbackCur()
				o.stats.PagesRead += o.reader.reads - prevReads
				return nil, err
			}
		}
		ok, err := o.fallbackCur.Next(ctx)
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			o.closeFallbackCur()
			o.stats.PagesRead += o.reader.reads - prevReads
			return nil, err
		}
		if !ok {
			o.fallbackEOF = true
			o.closeFallbackCur()
			break
		}
	}
	addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
	o.stats.PagesRead += o.reader.reads - prevReads
	if o.outChunk.LogicalLen() == 0 {
		return nil, nil
	}
	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *trigramScanOp) closeFallbackCur() {
	if o.fallbackCur != nil {
		_ = o.fallbackCur.Close()
		o.fallbackCur = nil
	}
}

func (o *trigramScanOp) Close() error {
	o.closeFallbackCur()
	if o.mem != nil && o.reservedBytes > 0 {
		o.mem.Release(o.reservedBytes)
		o.reservedBytes = 0
	}
	o.rowKeys = nil
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.rowScratch = nil
	o.closed = true
	return nil
}

func (o *trigramScanOp) Children() []Operator { return nil }
func (o *trigramScanOp) Explain() ExplainNode {
	return o.buildExplain("TrigramScan", o.tmpl.explainStr, nil)
}

func (o *trigramScanOp) Rebind(params eval.Params) error {
	_ = o.Close()
	o.params = slices.Clone(params)
	return nil
}
