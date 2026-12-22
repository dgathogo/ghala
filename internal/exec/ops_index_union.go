package exec

import (
	"context"
	"fmt"
	"slices"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// ---------------------------------------------------------------------------
// IndexUnion Operator (sequential WorkMem-deduped OR index union)
// ---------------------------------------------------------------------------

type compiledIndexUnion struct {
	table       *catalog.TableDef
	recSchema   *record.Schema
	branches    []compiledNode
	projInts    []int
	recProjInts []int
	rowKeyPos   int
	outSchema   []eval.ColumnType
	prqlCols    []ir.Column
	explainStr  string
}

func compileIndexUnionNode(n *plan.PhysicalIndexUnion) (*compiledIndexUnion, error) {
	if n.Table == nil || n.Table.RecordSchema() == nil {
		return nil, fmt.Errorf("%w: IndexUnion missing table or record schema", ErrInvalidArgument)
	}
	recSchema := n.Table.RecordSchema()
	projInts, recProjInts, rowKeyPos, err := splitProjectedCols(n.ProjectedCols, recSchema.NumColumns())
	if err != nil {
		return nil, err
	}
	branches := make([]compiledNode, len(n.Branches))
	for i, br := range n.Branches {
		cn, err := compilePhysicalNode(br)
		if err != nil {
			return nil, err
		}
		bs := cn.schema()
		if len(bs) != 1 || bs[0].Type != record.TypeInt {
			return nil, fmt.Errorf(
				"%w: IndexUnion branch %d must emit single RowKey integer column",
				ErrInvalidArgument,
				i,
			)
		}
		branches[i] = cn
	}
	return &compiledIndexUnion{
		table:       n.Table,
		recSchema:   recSchema,
		branches:    branches,
		projInts:    projInts,
		recProjInts: recProjInts,
		rowKeyPos:   rowKeyPos,
		outSchema:   tableScanColumnTypes(n.Table, n.Columns, n.ProjectedCols),
		prqlCols:    clonePRQLCols(n.Columns),
		explainStr:  n.Explain(),
	}, nil
}

func (c *compiledIndexUnion) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledIndexUnion) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledIndexUnion) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	branches := make([]Operator, len(c.branches))
	for i, b := range c.branches {
		op, err := b.instantiate(env, params)
		if err != nil {
			for j := range i {
				_ = branches[j].Close()
			}
			return nil, err
		}
		branches[i] = op
	}
	return &indexUnionOp{
		opBase:   newOpBase(env, c.outSchema, params),
		tmpl:     c,
		branches: branches,
		valBuf:   make([]record.Value, len(c.projInts)),
	}, nil
}

type indexUnionOp struct {
	opBase
	tmpl          *compiledIndexUnion
	branches      []Operator
	reader        countingPageReader
	table         btree.Table
	rowKeys       []int64
	cursor        int
	collected     bool
	reservedBytes int64
	outChunk      *eval.Chunk
	valBuf        []record.Value
	rowScratch    []byte
}

func (o *indexUnionOp) Open(ctx context.Context) error {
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
	o.collected = false

	if o.env.pageReader == nil {
		return fmt.Errorf("%w: IndexUnion requires PageReader", ErrInvalidArgument)
	}
	o.reader = countingPageReader{inner: o.env.pageReader}
	o.table = btree.Table{
		Root:          o.tmpl.table.RootPageID,
		MaxValueBytes: o.env.maxValueBytes,
	}

	ch, err := eval.NewChunk(o.outSchema, eval.DefaultBatchSize, o.mem)
	if err != nil {
		return err
	}
	o.outChunk = ch
	o.stats.AllocBytes += ch.EstimatedBytes()
	return nil
}

func (o *indexUnionOp) collectBranchRowKeys(
	ctx context.Context,
	b Operator,
	seen map[int64]struct{},
) (retErr error) {
	defer func() {
		o.stats.PagesRead += b.Stats().PagesRead
		if err := b.Close(); err != nil && retErr == nil {
			retErr = err
		}
	}()
	if err := b.Open(ctx); err != nil {
		return err
	}
	for {
		ch, err := b.Next(ctx)
		if err != nil {
			return err
		}
		if ch == nil {
			return nil
		}
		vec := ch.Cols[0]
		ints := vec.Ints()
		nRows := ch.LogicalLen()
		for r := range nRows {
			phys := ch.RowIndex(r)
			if vec.IsNull(phys) {
				continue
			}
			rk := ints[phys]
			if _, exists := seen[rk]; exists {
				continue
			}
			if o.mem != nil {
				if err := o.mem.Reserve(unionRowKeyBytes); err != nil {
					return err
				}
			}
			o.reservedBytes += unionRowKeyBytes
			o.stats.AllocBytes += unionRowKeyBytes
			seen[rk] = struct{}{}
			o.rowKeys = append(o.rowKeys, rk)
		}
	}
}

func (o *indexUnionOp) collectRowKeys(ctx context.Context) error {
	seen := make(map[int64]struct{})
	o.rowKeys = o.rowKeys[:0]

	// Execute branches strictly sequentially, closing branch i completely before
	// opening branch i+1 to uphold 16-frame Clock Pool deadlock freedom.
	for _, b := range o.branches {
		if err := o.collectBranchRowKeys(ctx, b, seen); err != nil {
			return err
		}
	}
	slices.Sort(o.rowKeys)
	o.collected = true
	return nil
}

func (o *indexUnionOp) Next(ctx context.Context) (*eval.Chunk, error) {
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

	if !o.collected {
		prevReads := o.reader.reads
		if err := o.collectRowKeys(ctx); err != nil {
			o.stats.PagesRead += o.reader.reads - prevReads
			return nil, err
		}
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
			return nil, fmt.Errorf("%w: IndexUnion rowKey %d missing in table", btree.ErrCorruptTree, rk)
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

func (o *indexUnionOp) Close() error {
	var firstErr error
	for _, b := range o.branches {
		if err := b.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if o.mem != nil && o.reservedBytes > 0 {
		o.mem.Release(o.reservedBytes)
		o.reservedBytes = 0
	}
	o.rowKeys = nil
	o.cursor = 0
	o.collected = false
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.rowScratch = nil
	o.closed = true
	return firstErr
}

func (o *indexUnionOp) Children() []Operator { return slices.Clone(o.branches) }
func (o *indexUnionOp) Explain() ExplainNode {
	return o.buildExplain("IndexUnion", o.tmpl.explainStr, o.branches)
}

func (o *indexUnionOp) Rebind(params eval.Params) error {
	firstErr := o.Close()
	o.params = slices.Clone(params)
	for _, b := range o.branches {
		if err := b.Rebind(params); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
