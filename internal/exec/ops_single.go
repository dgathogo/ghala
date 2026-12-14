package exec

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

const (
	indexFetchBatchSize = 64
	sortRowRefSizeBytes = 16
	topNEntryBaseBytes  = 64
	topNValueSlotBytes  = int64(unsafe.Sizeof(record.Value{}))
	unionRowKeyBytes    = 32
)

// ---------------------------------------------------------------------------
// Compilation from plan.PhysicalNode -> immutable compiledNode templates
// ---------------------------------------------------------------------------

func compilePhysicalNode(node plan.PhysicalNode) (compiledNode, error) {
	switch n := node.(type) {
	case *plan.PhysicalEmpty:
		return compileEmptyNode(n), nil
	case *plan.PhysicalValues:
		return compileValuesNode(n)
	case *plan.PhysicalVirtualScan:
		return compileVirtualScanNode(n)
	case *plan.PhysicalTableScan:
		return compileTableScanNode(n)
	case *plan.PhysicalIndexScan:
		return compileIndexScanNode(n)
	case *plan.PhysicalIndexUnion:
		return compileIndexUnionNode(n)
	case *plan.PhysicalFTSSearch:
		return compileFTSSearchNode(n)
	case *plan.PhysicalTrigramScan:
		return compileTrigramScanNode(n)
	case *plan.PhysicalFilter:
		return compileFilterNode(n)
	case *plan.PhysicalProject:
		return compileProjectNode(n)
	case *plan.PhysicalLimit:
		return compileLimitNode(n)
	case *plan.PhysicalSort:
		return compileSortNode(n)
	case *plan.PhysicalTopN:
		return compileTopNNode(n)
	case *plan.PhysicalHashJoin:
		return compileHashJoinNode(n)
	case *plan.PhysicalIndexNestedLoopJoin:
		return compileIndexNestedLoopJoinNode(n)
	case *plan.PhysicalNestedLoopJoin:
		return compileNestedLoopJoinNode(n)
	case *plan.PhysicalSimpleAggregate:
		return compileSimpleAggregateNode(n)
	case *plan.PhysicalHashAggregate:
		return compileHashAggregateNode(n)
	case *plan.PhysicalWindow:
		return compileWindowNode(n)
	case *plan.PhysicalSetOp:
		return compileSetOpNode(n)
	default:
		return nil, fmt.Errorf("%w: unsupported physical operator %T", ErrUnimplemented, node)
	}
}

type compiledBound struct {
	ep   plan.BoundEndpoint
	eval *eval.ExprEvaluator
}

func compileBoundEndpoint(ep plan.BoundEndpoint) (compiledBound, error) {
	cb := compiledBound{ep: ep}
	if ep.IsSet && ep.Expr != nil {
		ev, err := eval.NewExprEvaluator(ep.Expr, nil, nil)
		if err != nil {
			return compiledBound{}, err
		}
		cb.eval = ev
	}
	return cb, nil
}

type compiledColRange struct {
	colRange plan.ColumnRange
	lower    compiledBound
	upper    compiledBound
}

func compileColumnRange(cr plan.ColumnRange) (compiledColRange, error) {
	lo, err := compileBoundEndpoint(cr.Lower)
	if err != nil {
		return compiledColRange{}, err
	}
	hi, err := compileBoundEndpoint(cr.Upper)
	if err != nil {
		return compiledColRange{}, err
	}
	return compiledColRange{
		colRange: cr,
		lower:    lo,
		upper:    hi,
	}, nil
}

// ---------------------------------------------------------------------------
// Shared operator base, counting reader, and TOAST-skipping row decoder
// ---------------------------------------------------------------------------

type opBase struct {
	env       *execEnv
	mem       *eval.MemoryAccount
	outSchema []eval.ColumnType
	params    eval.Params
	stats     OperatorStats
	opened    bool
	closed    bool
}

func newOpBase(env *execEnv, outSchema []eval.ColumnType, params eval.Params) opBase {
	return opBase{
		env:       env,
		mem:       eval.NewUnlimitedMemoryAccount(env.rootMem),
		outSchema: cloneColumnTypes(outSchema),
		params:    slices.Clone(params),
	}
}

func (b *opBase) startRun() {
	b.stats = OperatorStats{}
	b.opened = true
	b.closed = false
}

func (b *opBase) copyParamsInPlace(params eval.Params) {
	if cap(b.params) < len(params) {
		b.params = slices.Clone(params)
		return
	}
	b.params = b.params[:len(params)]
	copy(b.params, params)
}

type probeResetter interface {
	resetProbe(ctx context.Context, params eval.Params) error
	releaseProbePins() error
}

func asProbeResetter(op Operator) probeResetter {
	switch o := op.(type) {
	case *tableScanOp:
		return o
	case *indexScanOp:
		return o
	case *filterOp:
		if asProbeResetter(o.child) != nil {
			return o
		}
	}
	return nil
}

func (b *opBase) snapshotStats() OperatorStats {
	st := b.stats
	if b.mem != nil {
		st.PeakMemBytes = max(st.PeakMemBytes, b.mem.Peak())
	}
	return st
}

func (b *opBase) buildExplain(name, detail string, children []Operator) ExplainNode {
	childExplains := make([]ExplainNode, len(children))
	for i, ch := range children {
		childExplains[i] = ch.Explain()
	}
	var stPtr *OperatorStats
	if b.opened {
		st := b.snapshotStats()
		stPtr = &st
	}
	return ExplainNode{
		Name:     name,
		Detail:   detail,
		Children: childExplains,
		Stats:    stPtr,
	}
}

func (b *opBase) evalContext(schema []ir.Column) *eval.EvalContext {
	return b.initEvalContext(&eval.EvalContext{}, schema)
}

func (b *opBase) initEvalContext(dst *eval.EvalContext, schema []ir.Column) *eval.EvalContext {
	*dst = eval.EvalContext{
		Params: b.params,
		Now:    b.env.now,
		HasNow: true,
		Schema: schema,
		Mem:    b.mem,
	}
	return dst
}

type countingPageReader struct {
	inner pager.PageReader
	reads int64
}

func (c *countingPageReader) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	v, err := c.inner.ReadPage(ctx, id)
	if err == nil {
		c.reads++
	}
	return v, err
}

func (c *countingPageReader) UsableSize() int {
	return c.inner.UsableSize()
}

func (c *countingPageReader) TotalPages() uint32 {
	return c.inner.TotalPages()
}

func (c *countingPageReader) Superblock() page.SuperblockMeta {
	return c.inner.Superblock()
}

func splitProjectedCols(cols []uint16, totalCols int) (allInts, recInts []int, rowKeyPos int, err error) {
	allInts = make([]int, len(cols))
	recInts = make([]int, 0, len(cols))
	rowKeyPos = -1
	for i, c := range cols {
		if c == plan.RowKeyColumn {
			allInts[i] = -1
			rowKeyPos = i
			continue
		}
		if int(c) >= totalCols {
			return nil, nil, -1, fmt.Errorf(
				"%w: projected column %d out of range [0..%d)",
				ErrInvalidArgument,
				c,
				totalCols,
			)
		}
		allInts[i] = int(c)
		recInts = append(recInts, int(c))
	}
	return allInts, recInts, rowKeyPos, nil
}

func tableScanColumnTypes(tbl *catalog.TableDef, prqlCols []ir.Column, proj []uint16) []eval.ColumnType {
	out := columnTypesFromPRQL(prqlCols)
	if tbl == nil || len(out) != len(proj) {
		return out
	}
	for i, ord := range proj {
		if ord == plan.RowKeyColumn {
			out[i].Nullable = false
			continue
		}
		if int(ord) < len(tbl.Columns) {
			out[i].Nullable = tbl.Columns[ord].Nullable
		}
	}
	return out
}

const maxExecRowScratchCap = 64 << 10

func retainRowScratch(cur, next []byte) []byte {
	if cap(next) <= maxExecRowScratchCap {
		return next
	}
	return cur
}

func decodeProjectedRowIntoChunk(
	ctx context.Context,
	r pager.PageReader,
	rowKey int64,
	rowBytes []byte,
	recSchema *record.Schema,
	recColIdxs []int,
	rowKeyPos int,
	maxValBytes uint32,
	valBuf []record.Value,
	dst *eval.Chunk,
) ([]record.Value, error) {
	var vals []record.Value
	if len(recColIdxs) > 0 {
		var err error
		vals, err = record.ProjectColumns(rowBytes, recSchema, recColIdxs, valBuf[:0])
		if err != nil {
			return valBuf, err
		}
		for i, colIdx := range recColIdxs {
			if !vals[i].IsToast() {
				continue
			}
			resolved, err := record.DetoastValue(ctx, r, recSchema.Column(colIdx), vals[i], maxValBytes)
			if err != nil {
				return vals, err
			}
			vals[i] = resolved
		}
	} else {
		vals = valBuf[:0]
	}
	if rowKeyPos >= 0 {
		vals = slices.Insert(vals, rowKeyPos, record.IntValue(rowKey))
	}
	if err := dst.AppendRow(vals); err != nil {
		return vals, err
	}
	return vals, nil
}

// ---------------------------------------------------------------------------
// Empty Operator
// ---------------------------------------------------------------------------

type compiledEmpty struct {
	outSchema  []eval.ColumnType
	prqlCols   []ir.Column
	explainStr string
}

func compileEmptyNode(n *plan.PhysicalEmpty) *compiledEmpty {
	return &compiledEmpty{
		outSchema:  columnTypesFromPRQL(n.Columns),
		prqlCols:   clonePRQLCols(n.Columns),
		explainStr: n.Explain(),
	}
}

func (c *compiledEmpty) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledEmpty) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledEmpty) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &emptyOp{
		opBase:     newOpBase(env, c.outSchema, params),
		explainStr: c.explainStr,
	}, nil
}

type emptyOp struct {
	opBase
	explainStr string
}

func (o *emptyOp) Open(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	o.startRun()
	return nil
}

func (o *emptyOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (o *emptyOp) Close() error {
	o.closed = true
	return nil
}

func (o *emptyOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *emptyOp) Children() []Operator      { return nil }
func (o *emptyOp) Explain() ExplainNode      { return o.buildExplain("Empty", o.explainStr, nil) }
func (o *emptyOp) Stats() OperatorStats      { return o.snapshotStats() }
func (o *emptyOp) Rebind(params eval.Params) error {
	o.params = slices.Clone(params)
	return nil
}

// ---------------------------------------------------------------------------
// Values Operator
// ---------------------------------------------------------------------------

type compiledValues struct {
	outSchema  []eval.ColumnType
	prqlCols   []ir.Column
	rows       [][]*eval.ExprEvaluator
	explainStr string
}

func compileValuesNode(n *plan.PhysicalValues) (*compiledValues, error) {
	rows := make([][]*eval.ExprEvaluator, len(n.Rows))
	for r, row := range n.Rows {
		if len(row) != len(n.Columns) {
			return nil, fmt.Errorf(
				"%w: values row %d has %d expressions, want %d",
				ErrInvalidArgument,
				r,
				len(row),
				len(n.Columns),
			)
		}
		evalRow := make([]*eval.ExprEvaluator, len(row))
		for c, expr := range row {
			ev, err := eval.NewExprEvaluator(expr, nil, nil)
			if err != nil {
				return nil, err
			}
			evalRow[c] = ev
		}
		rows[r] = evalRow
	}
	return &compiledValues{
		outSchema:  columnTypesFromPRQL(n.Columns),
		prqlCols:   clonePRQLCols(n.Columns),
		rows:       rows,
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledValues) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledValues) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledValues) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &valuesOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
	}, nil
}

type valuesOp struct {
	opBase
	tmpl        *compiledValues
	rowIdx      int
	outChunk    *eval.Chunk
	batchRows   [][]record.Value
	colResolved []bool
}

func (o *valuesOp) Open(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = o.Close()
	o.startRun()
	o.rowIdx = 0
	return nil
}

func unifyDynamicColumnType(cur eval.ColumnType, val record.Value, allowAdopt bool) eval.ColumnType {
	if val.IsNull() {
		return cur
	}
	vt := eval.ColumnTypeFromValue(val)
	if allowAdopt {
		return vt
	}
	if cur.Type == record.TypeInt && vt.Type == record.TypeFloat {
		return eval.ColumnType{Type: record.TypeFloat, Nullable: cur.Nullable}
	}
	if cur.Type == record.TypeFloat && vt.Type == record.TypeInt {
		return eval.ColumnType{Type: record.TypeFloat, Nullable: cur.Nullable}
	}
	return cur
}

func (o *valuesOp) ensureBatchRows(batchLen, numCols int) {
	if cap(o.batchRows) < batchLen {
		o.batchRows = make([][]record.Value, batchLen)
	} else {
		o.batchRows = o.batchRows[:batchLen]
	}
	for i := range batchLen {
		if cap(o.batchRows[i]) < numCols {
			o.batchRows[i] = make([]record.Value, numCols)
		} else {
			o.batchRows[i] = o.batchRows[i][:numCols]
		}
	}
}

func (o *valuesOp) resolveBatchChunk(batchLen int) error {
	numCols := len(o.outSchema)
	targetTypes := make([]eval.ColumnType, numCols)
	if o.outChunk != nil {
		for c := range numCols {
			targetTypes[c] = o.outChunk.Cols[c].ColumnType()
		}
	} else {
		copy(targetTypes, o.outSchema)
	}
	if len(o.colResolved) != numCols {
		o.colResolved = make([]bool, numCols)
		for c := range numCols {
			isDyn := c < len(o.tmpl.prqlCols) &&
				(o.tmpl.prqlCols[c].Type == ir.TypeUnknown || o.tmpl.prqlCols[c].Type == ir.TypeNull)
			o.colResolved[c] = !isDyn
		}
	}

	for c := range numCols {
		isDyn := c < len(o.tmpl.prqlCols) &&
			(o.tmpl.prqlCols[c].Type == ir.TypeUnknown || o.tmpl.prqlCols[c].Type == ir.TypeNull)
		for r := range batchLen {
			val := o.batchRows[r][c]
			if val.IsNull() {
				continue
			}
			allowAdopt := isDyn && !o.colResolved[c]
			if allowAdopt || isDyn {
				targetTypes[c] = unifyDynamicColumnType(targetTypes[c], val, allowAdopt)
			}
			o.colResolved[c] = true
		}
	}

	needRebuild := o.outChunk == nil
	if !needRebuild {
		for c := range numCols {
			if !o.outChunk.Cols[c].ColumnType().Equal(targetTypes[c]) {
				needRebuild = true
				break
			}
		}
	}
	if needRebuild {
		if o.outChunk != nil {
			o.outChunk.Close()
			o.outChunk = nil
		}
		ch, err := eval.NewChunk(targetTypes, min(len(o.tmpl.rows), eval.DefaultBatchSize), o.mem)
		if err != nil {
			return err
		}
		o.outChunk = ch
		o.stats.AllocBytes += ch.EstimatedBytes()
	} else {
		o.outChunk.Reset()
	}

	for r := range batchLen {
		row := o.batchRows[r]
		for c := range numCols {
			if targetTypes[c].Type == record.TypeFloat && !row[c].IsNull() && row[c].Type() == record.TypeInt {
				row[c] = record.FloatValue(float64(row[c].Int64()))
			}
		}
		prevBytes := o.outChunk.EstimatedBytes()
		if err := o.outChunk.AppendRow(row); err != nil {
			return err
		}
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
	}
	return nil
}

func (o *valuesOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.rowIdx >= len(o.tmpl.rows) {
		return nil, nil
	}

	batchEnd := min(o.rowIdx+eval.DefaultBatchSize, len(o.tmpl.rows))
	batchLen := batchEnd - o.rowIdx
	numCols := len(o.outSchema)
	o.ensureBatchRows(batchLen, numCols)

	evalCtx := o.evalContext(o.tmpl.prqlCols)
	for r := range batchLen {
		for c, ev := range o.tmpl.rows[o.rowIdx+r] {
			val, err := ev.EvalRow(evalCtx)
			if err != nil {
				return nil, err
			}
			o.batchRows[r][c] = val
		}
	}
	if err := o.resolveBatchChunk(batchLen); err != nil {
		return nil, err
	}
	o.rowIdx = batchEnd
	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *valuesOp) Close() error {
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.colResolved = nil
	o.closed = true
	return nil
}

func (o *valuesOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *valuesOp) Children() []Operator      { return nil }
func (o *valuesOp) Explain() ExplainNode      { return o.buildExplain("Values", o.tmpl.explainStr, nil) }
func (o *valuesOp) Stats() OperatorStats      { return o.snapshotStats() }
func (o *valuesOp) Rebind(params eval.Params) error {
	_ = o.Close()
	o.params = slices.Clone(params)
	return nil
}

// ---------------------------------------------------------------------------
// VirtualScan Operator
// ---------------------------------------------------------------------------

type compiledVirtualScan struct {
	tableName     string
	projectedCols []uint16
	outSchema     []eval.ColumnType
	prqlCols      []ir.Column
	explainStr    string
}

func compileVirtualScanNode(n *plan.PhysicalVirtualScan) (*compiledVirtualScan, error) {
	if n.VirtualTable == nil {
		return nil, fmt.Errorf("%w: VirtualScan missing VirtualTable", ErrInvalidArgument)
	}
	return &compiledVirtualScan{
		tableName:     n.VirtualTable.Name,
		projectedCols: slices.Clone(n.ProjectedCols),
		outSchema:     columnTypesFromPRQL(n.Columns),
		prqlCols:      clonePRQLCols(n.Columns),
		explainStr:    n.Explain(),
	}, nil
}

func (c *compiledVirtualScan) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledVirtualScan) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledVirtualScan) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &virtualScanOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
	}, nil
}

type virtualScanOp struct {
	opBase
	tmpl     *compiledVirtualScan
	cur      VirtualCursor
	outChunk *eval.Chunk
	eof      bool
}

func (o *virtualScanOp) Open(ctx context.Context) error {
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
	o.eof = false

	if o.env.virtualTables == nil {
		return fmt.Errorf("%w: VirtualTableProvider is nil for %s", ErrInvalidArgument, o.tmpl.tableName)
	}
	cur, err := o.env.virtualTables.OpenVirtual(ctx, o.env.cat, o.tmpl.tableName, o.tmpl.projectedCols)
	if err != nil {
		return err
	}
	ch, err := eval.NewChunk(o.outSchema, 64, o.mem)
	if err != nil {
		_ = cur.Close()
		return err
	}
	o.cur = cur
	o.outChunk = ch
	o.stats.AllocBytes += ch.EstimatedBytes()
	return nil
}

func (o *virtualScanOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.eof || o.cur == nil {
		return nil, nil
	}
	for {
		o.outChunk.Reset()
		prevBytes := o.outChunk.EstimatedBytes()
		hasMore, err := o.cur.Next(ctx, o.outChunk)
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		if err != nil {
			_ = o.closeCursor()
			return nil, err
		}
		if !hasMore {
			o.eof = true
			_ = o.closeCursor()
		}
		if o.outChunk.LogicalLen() > 0 {
			o.stats.RowsOut += int64(o.outChunk.LogicalLen())
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
		if o.eof {
			return nil, nil
		}
	}
}

func (o *virtualScanOp) closeCursor() error {
	if o.cur == nil {
		return nil
	}
	err := o.cur.Close()
	o.cur = nil
	return err
}

func (o *virtualScanOp) Close() error {
	err := o.closeCursor()
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.closed = true
	return err
}

func (o *virtualScanOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *virtualScanOp) Children() []Operator      { return nil }
func (o *virtualScanOp) Explain() ExplainNode {
	return o.buildExplain("VirtualScan", o.tmpl.explainStr, nil)
}
func (o *virtualScanOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *virtualScanOp) Rebind(params eval.Params) error {
	err := o.Close()
	o.params = slices.Clone(params)
	return err
}

// ---------------------------------------------------------------------------
// TableScan Operator
// ---------------------------------------------------------------------------

type compiledTableScan struct {
	table         *catalog.TableDef
	recSchema     *record.Schema
	projInts      []int
	recProjInts   []int
	rowKeyPos     int
	outSchema     []eval.ColumnType
	prqlCols      []ir.Column
	hasRange      bool
	pkRange       compiledColRange
	reverse       bool
	limitHint     int64
	batchSizeHint int
	explainStr    string
}

func compileTableScanNode(n *plan.PhysicalTableScan) (*compiledTableScan, error) {
	if n.Table == nil || n.Table.RecordSchema() == nil {
		return nil, fmt.Errorf("%w: TableScan missing table or record schema", ErrInvalidArgument)
	}
	recSchema := n.Table.RecordSchema()
	projInts, recProjInts, rowKeyPos, err := splitProjectedCols(n.ProjectedCols, recSchema.NumColumns())
	if err != nil {
		return nil, err
	}
	c := &compiledTableScan{
		table:         n.Table,
		recSchema:     recSchema,
		projInts:      projInts,
		recProjInts:   recProjInts,
		rowKeyPos:     rowKeyPos,
		outSchema:     tableScanColumnTypes(n.Table, n.Columns, n.ProjectedCols),
		prqlCols:      clonePRQLCols(n.Columns),
		reverse:       n.Reverse,
		limitHint:     n.LimitHint,
		batchSizeHint: n.BatchSizeHint,
		explainStr:    n.Explain(),
	}
	if n.RowKeyRange != nil {
		cr, err := compileColumnRange(*n.RowKeyRange)
		if err != nil {
			return nil, err
		}
		c.hasRange = true
		c.pkRange = cr
	}
	return c, nil
}

func (c *compiledTableScan) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledTableScan) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledTableScan) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &tableScanOp{
		opBase: newOpBase(env, c.outSchema, params),
		tmpl:   c,
		valBuf: make([]record.Value, len(c.projInts)),
	}, nil
}

type resolvedIntBounds struct {
	empty    bool
	hasLower bool
	lower    int64
	hasUpper bool
	upper    int64
	isExact  bool
}

func resolveEndpointValue(cb compiledBound, ectx *eval.EvalContext) (record.Value, error) {
	if cb.eval != nil {
		return cb.eval.EvalRow(ectx)
	}
	return cb.ep.Value, nil
}

func resolvePKBounds(cr compiledColRange, ectx *eval.EvalContext) (resolvedIntBounds, error) {
	var res resolvedIntBounds
	if cr.colRange.IsExact && cr.lower.ep.IsSet && cr.upper.ep.IsSet &&
		cr.lower.ep.Expr == cr.upper.ep.Expr && cr.lower.ep.Expr != nil {
		v, err := resolveEndpointValue(cr.lower, ectx)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		nb, err := valcmp.NarrowNumericBound(valcmp.OpEq, v)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		if nb.Kind == valcmp.BoundEmpty {
			return resolvedIntBounds{empty: true}, nil
		}
		return resolvedIntBounds{
			hasLower: true,
			lower:    *nb.Lower,
			hasUpper: true,
			upper:    *nb.Upper,
			isExact:  true,
		}, nil
	}

	if cr.lower.ep.IsSet {
		v, err := resolveEndpointValue(cr.lower, ectx)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		op := valcmp.OpGt
		if cr.lower.ep.Inclusive {
			op = valcmp.OpGte
		}
		nb, err := valcmp.NarrowNumericBound(op, v)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			return resolvedIntBounds{empty: true}, nil
		case valcmp.BoundExact, valcmp.BoundRange:
			if nb.Lower != nil {
				res.hasLower = true
				res.lower = *nb.Lower
			}
		}
	}

	if cr.upper.ep.IsSet {
		v, err := resolveEndpointValue(cr.upper, ectx)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		op := valcmp.OpLt
		if cr.upper.ep.Inclusive {
			op = valcmp.OpLte
		}
		nb, err := valcmp.NarrowNumericBound(op, v)
		if err != nil {
			return resolvedIntBounds{}, err
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			return resolvedIntBounds{empty: true}, nil
		case valcmp.BoundExact, valcmp.BoundRange:
			if nb.Upper != nil {
				res.hasUpper = true
				res.upper = *nb.Upper
			}
		}
	}

	if res.hasLower && res.hasUpper {
		if res.lower > res.upper {
			return resolvedIntBounds{empty: true}, nil
		}
		res.isExact = res.lower == res.upper
	}
	return res, nil
}

type tableScanOp struct {
	opBase
	tmpl        *compiledTableScan
	reader      countingPageReader
	table       btree.Table
	bounds      resolvedIntBounds
	cur         *btree.TableCursor
	outChunk    *eval.Chunk
	valBuf      []record.Value
	rowScratch  []byte
	remaining   int64
	curBatchCap int
	started     bool
	eof         bool
}

func (o *tableScanOp) initRunState(params eval.Params) error {
	if o.env.pageReader == nil {
		return fmt.Errorf("%w: TableScan requires PageReader", ErrInvalidArgument)
	}
	o.startRun()
	o.copyParamsInPlace(params)
	o.reader = countingPageReader{inner: o.env.pageReader}
	o.table = btree.Table{
		Root:          o.tmpl.table.RootPageID,
		MaxValueBytes: o.env.maxValueBytes,
	}
	return nil
}

func (o *tableScanOp) prepareProbe() error {
	o.started = false
	o.eof = false
	o.remaining = o.tmpl.limitHint
	o.curBatchCap = eval.DefaultBatchSize
	if o.tmpl.batchSizeHint > 0 && o.tmpl.batchSizeHint < eval.DefaultBatchSize {
		o.curBatchCap = o.tmpl.batchSizeHint
	}

	if o.tmpl.hasRange {
		var ectx eval.EvalContext
		bounds, err := resolvePKBounds(o.tmpl.pkRange, o.initEvalContext(&ectx, nil))
		if err != nil {
			return err
		}
		o.bounds = bounds
		if bounds.empty {
			o.eof = true
			return nil
		}
	} else {
		o.bounds = resolvedIntBounds{}
	}

	if o.outChunk == nil {
		initCap := 64
		switch {
		case o.bounds.isExact:
			initCap = 1
		case o.tmpl.limitHint > 0:
			initCap = max(int(min(o.tmpl.limitHint, int64(eval.DefaultBatchSize))), 1)
		case o.tmpl.batchSizeHint > 0:
			initCap = max(min(o.tmpl.batchSizeHint, eval.DefaultBatchSize), 1)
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

func (o *tableScanOp) Open(ctx context.Context) error {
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

func (o *tableScanOp) resetProbe(ctx context.Context, params eval.Params) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.closeCursor(); err != nil {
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

func (o *tableScanOp) releaseProbePins() error {
	return o.closeCursor()
}

func (o *tableScanOp) positionCursor(ctx context.Context) (bool, error) {
	cur, err := o.table.OpenCursor(ctx, &o.reader)
	if err != nil {
		return false, err
	}
	o.cur = cur

	if !o.tmpl.reverse {
		if o.bounds.hasLower {
			return cur.Seek(ctx, o.bounds.lower)
		}
		return cur.First(ctx)
	}

	if o.bounds.hasUpper {
		ok, err := cur.Seek(ctx, o.bounds.upper)
		if err != nil {
			return false, err
		}
		if !ok {
			return cur.Last(ctx)
		}
		if cur.Key() > o.bounds.upper {
			return cur.Prev(ctx)
		}
		return true, nil
	}
	return cur.Last(ctx)
}

func (o *tableScanOp) stepCursor(ctx context.Context) (bool, error) {
	if !o.tmpl.reverse {
		return o.cur.Next(ctx)
	}
	return o.cur.Prev(ctx)
}

func (o *tableScanOp) keyInBounds(k int64) bool {
	if !o.tmpl.reverse {
		return !o.bounds.hasUpper || k <= o.bounds.upper
	}
	return !o.bounds.hasLower || k >= o.bounds.lower
}

func (o *tableScanOp) Next(ctx context.Context) (*eval.Chunk, error) {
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
	if o.closed || o.eof || o.outChunk == nil {
		return nil, nil
	}
	if o.tmpl.limitHint > 0 && o.remaining <= 0 {
		o.eof = true
		_ = o.closeCursor()
		return nil, nil
	}

	o.outChunk.Reset()
	if !o.started {
		o.started = true
		if o.bounds.isExact {
			o.eof = true
			rowBytes, found, err := o.table.GetInto(ctx, &o.reader, o.bounds.lower, o.rowScratch[:0])
			o.rowScratch = retainRowScratch(o.rowScratch, rowBytes)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, nil
			}
			prevBytes := o.outChunk.EstimatedBytes()
			vb, err := decodeProjectedRowIntoChunk(
				ctx, &o.reader, o.bounds.lower, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
				o.tmpl.rowKeyPos, o.env.maxValueBytes, o.valBuf, o.outChunk,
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

		ok, err := o.positionCursor(ctx)
		if err != nil {
			_ = o.closeCursor()
			return nil, err
		}
		if !ok {
			o.eof = true
			_ = o.closeCursor()
			return nil, nil
		}
	}

	batchCap := o.curBatchCap
	if o.tmpl.limitHint > 0 && o.remaining < int64(batchCap) {
		batchCap = int(o.remaining)
	}

	prevBytes := o.outChunk.EstimatedBytes()
	for o.outChunk.Len < batchCap && o.cur != nil && o.cur.Valid() {
		k := o.cur.Key()
		if !o.keyInBounds(k) {
			o.eof = true
			_ = o.closeCursor()
			break
		}
		rowBytes, err := o.cur.Value(ctx)
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			_ = o.closeCursor()
			return nil, err
		}
		vb, err := decodeProjectedRowIntoChunk(
			ctx, &o.reader, k, rowBytes, o.tmpl.recSchema, o.tmpl.recProjInts,
			o.tmpl.rowKeyPos, o.env.maxValueBytes, o.valBuf, o.outChunk,
		)
		o.valBuf = vb
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			_ = o.closeCursor()
			return nil, err
		}
		if o.tmpl.limitHint > 0 {
			o.remaining--
			if o.remaining <= 0 {
				o.eof = true
				_ = o.closeCursor()
				break
			}
		}

		ok, err := o.stepCursor(ctx)
		if err != nil {
			addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)
			_ = o.closeCursor()
			return nil, err
		}
		if !ok {
			o.eof = true
			_ = o.closeCursor()
			break
		}
	}
	addChunkAllocDelta(o.outChunk, prevBytes, &o.stats)

	if o.outChunk.LogicalLen() == 0 {
		return nil, nil
	}
	if o.tmpl.batchSizeHint > 0 && o.curBatchCap < eval.DefaultBatchSize {
		o.curBatchCap = min(o.curBatchCap*2, eval.DefaultBatchSize)
	}
	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *tableScanOp) closeCursor() error {
	if o.cur == nil {
		return nil
	}
	err := o.cur.Close()
	o.cur = nil
	return err
}

func (o *tableScanOp) Close() error {
	err := o.closeCursor()
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.rowScratch = nil
	o.closed = true
	return err
}

func (o *tableScanOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *tableScanOp) Children() []Operator      { return nil }
func (o *tableScanOp) Explain() ExplainNode {
	return o.buildExplain("TableScan", o.tmpl.explainStr, nil)
}
func (o *tableScanOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *tableScanOp) Rebind(params eval.Params) error {
	err := o.Close()
	o.params = slices.Clone(params)
	return err
}

// ---------------------------------------------------------------------------
// IndexScan Operator (batched RowKey lookup for 16-frame deadlock safety)
// ---------------------------------------------------------------------------

type indexOnlyColSource uint8

const (
	idxColRowKey indexOnlyColSource = iota
	idxColKey
	idxColInclude
)

type indexOnlyColMapping struct {
	source indexOnlyColSource
	pos    int
}

func isLosslessKeyRecordType(t record.Type) bool {
	switch t {
	case record.TypeBool,
		record.TypeInt,
		record.TypeText,
		record.TypeBlob,
		record.TypeDate,
		record.TypeTime,
		record.TypeTimestamp,
		record.TypeUUID,
		record.TypeEnum:
		return true
	default:
		return false
	}
}

type compiledIndexScan struct {
	table         *catalog.TableDef
	index         *catalog.IndexDef
	recSchema     *record.Schema
	keySpecs      []record.KeyColumnSpec
	keyColIdxs    []int
	keySubCols    []int
	keyPaths      [][]int
	keyEvals      []*eval.ExprEvaluator
	keyIsDynamic  []bool
	projInts      []int
	recProjInts   []int
	rowKeyPos     int
	outSchema     []eval.ColumnType
	prqlCols      []ir.Column
	keyBounds     []compiledColRange
	reverse       bool
	unordered     bool
	indexOnly     bool
	needKey       bool
	needInclude   bool
	incSchema     *record.Schema
	indexOnlyMap  []indexOnlyColMapping
	limitHint     int64
	batchSizeHint int
	explainStr    string
}

func resolveCompositeIndexPath(
	colName string,
	colSpec record.ColumnSpec,
	rest []string,
) ([]int, record.ColumnSpec, error) {
	path := make([]int, 0, len(rest))
	curSpec := colSpec
	for _, seg := range rest {
		if curSpec.Type != record.TypeStruct || curSpec.StructSchema == nil {
			return nil, record.ColumnSpec{}, fmt.Errorf(
				"%w: field %q cannot be traversed on column %q", ErrInvalidArgument, seg, colName,
			)
		}
		subIdx := -1
		var subSpec record.ColumnSpec
		for j := range curSpec.StructSchema.NumColumns() {
			cs := curSpec.StructSchema.Column(j)
			if strings.EqualFold(cs.Name, seg) {
				subIdx = j
				subSpec = cs
				break
			}
		}
		if subIdx < 0 {
			return nil, record.ColumnSpec{}, fmt.Errorf(
				"%w: composite field %q not found on column %q", ErrInvalidArgument, seg, colName,
			)
		}
		path = append(path, subIdx)
		curSpec = subSpec
	}
	return path, curSpec, nil
}

func compileIndexScanNode(n *plan.PhysicalIndexScan) (*compiledIndexScan, error) {
	if n.Table == nil || n.Table.RecordSchema() == nil || n.Index == nil {
		return nil, fmt.Errorf("%w: IndexScan missing table or index", ErrInvalidArgument)
	}
	recSchema := n.Table.RecordSchema()
	projInts, recProjInts, rowKeyPos, err := splitProjectedCols(n.ProjectedCols, recSchema.NumColumns())
	if err != nil {
		return nil, err
	}
	if len(n.KeyBounds) > len(n.Index.Keys) {
		return nil, fmt.Errorf("%w: %d key bounds exceed %d index keys",
			ErrInvalidArgument, len(n.KeyBounds), len(n.Index.Keys))
	}
	tblColTypes := eval.ColumnTypesFromSchema(recSchema)
	for colIdx, colDef := range n.Table.Columns {
		if colIdx < len(tblColTypes) && colDef.EnumID != 0 {
			tblColTypes[colIdx].EnumID = colDef.EnumID
		}
	}
	numKeys := len(n.Index.Keys)
	specs := make([]record.KeyColumnSpec, numKeys)
	keyColIdxs := make([]int, numKeys)
	keySubCols := make([]int, numKeys)
	keyPaths := make([][]int, numKeys)
	keyEvals := make([]*eval.ExprEvaluator, numKeys)
	keyIsDynamic := make([]bool, numKeys)
	for i, k := range n.Index.Keys {
		keyColIdxs[i] = -1
		keySubCols[i] = -1
		if k.Expr != nil {
			ev, err := eval.NewExprEvaluator(k.Expr, tblColTypes, nil)
			if err != nil {
				return nil, err
			}
			keyEvals[i] = ev
			ct := ev.OutputType()
			rt := ct.Type
			enumID := ct.EnumID
			if !rt.ValidColumnType() {
				keyIsDynamic[i] = true
				specs[i] = record.KeyColumnSpec{
					Dynamic:    true,
					Desc:       false,
					NullsFirst: false,
				}
				continue
			}
			specs[i] = record.KeyColumnSpec{
				Type:       rt,
				Desc:       false,
				NullsFirst: false,
				EnumID:     enumID,
			}
			continue
		}
		if len(k.Segments) > 1 {
			_, colIdx, ok := n.Table.Column(k.Segments[0])
			if !ok {
				return nil, fmt.Errorf(
					"%w: index %s key column %q not found",
					ErrInvalidArgument,
					n.Index.Name,
					k.Segments[0],
				)
			}
			path, leafSpec, err := resolveCompositeIndexPath(k.Segments[0], recSchema.Column(colIdx), k.Segments[1:])
			if err != nil {
				return nil, err
			}
			keySubCols[i] = colIdx
			keyPaths[i] = path
			specs[i] = record.KeyColumnSpec{
				Type:       leafSpec.Type,
				Desc:       false,
				NullsFirst: false,
				EnumID:     leafSpec.EnumID,
			}
			continue
		}
		name := k.ColumnName
		if len(k.Segments) == 1 {
			name = k.Segments[0]
		}
		colDef, colIdx, ok := n.Table.Column(name)
		if !ok {
			return nil, fmt.Errorf("%w: index %s key column %q not found", ErrInvalidArgument, n.Index.Name, name)
		}
		keyColIdxs[i] = colIdx
		specs[i] = record.KeyColumnSpec{
			Type:       recSchema.Column(colIdx).Type,
			Desc:       false,
			NullsFirst: false,
			EnumID:     colDef.EnumID,
		}
	}
	bounds := make([]compiledColRange, len(n.KeyBounds))
	for i, kb := range n.KeyBounds {
		cb, err := compileColumnRange(kb)
		if err != nil {
			return nil, err
		}
		bounds[i] = cb
	}
	var (
		needKey      bool
		needInclude  bool
		incSchema    *record.Schema
		indexOnlyMap []indexOnlyColMapping
	)
	if n.IndexOnly {
		var incColIdxs []int
		if len(n.Index.Include) > 0 {
			incSpecs := make([]record.ColumnSpec, len(n.Index.Include))
			incColIdxs = make([]int, len(n.Index.Include))
			for i, incName := range n.Index.Include {
				_, colIdx, ok := n.Table.Column(incName)
				if !ok {
					return nil, fmt.Errorf(
						"%w: index %s include column %q not found",
						ErrInvalidArgument,
						n.Index.Name,
						incName,
					)
				}
				incColIdxs[i] = colIdx
				incSpecs[i] = recSchema.Column(colIdx)
			}
			incSchema, err = record.NewSchema(incSpecs)
			if err != nil {
				return nil, err
			}
		}
		isClusteredPKCol := func(colIdx int) bool {
			return n.Table.ClusteredPK && len(n.Table.PKColumns) == 1 &&
				colIdx >= 0 && colIdx < len(n.Table.Columns) &&
				n.Table.Columns[colIdx].Type == ir.TypeInt &&
				strings.EqualFold(n.Table.Columns[colIdx].Name, n.Table.PKColumns[0])
		}
		indexOnlyMap = make([]indexOnlyColMapping, len(n.ProjectedCols))
		for i, ord := range n.ProjectedCols {
			if ord == plan.RowKeyColumn {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColRowKey}
				continue
			}
			colIdx := int(ord)
			if isClusteredPKCol(colIdx) {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColRowKey}
				continue
			}
			if incPos := slices.Index(incColIdxs, colIdx); incPos >= 0 {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColInclude, pos: incPos}
				needInclude = true
				continue
			}
			if keyPos := slices.Index(keyColIdxs, colIdx); keyPos >= 0 &&
				isLosslessKeyRecordType(recSchema.Column(colIdx).Type) {
				indexOnlyMap[i] = indexOnlyColMapping{source: idxColKey, pos: keyPos}
				needKey = true
				continue
			}
			return nil, fmt.Errorf(
				"%w: IndexOnlyScan column %d not covered by index %s",
				ErrInvalidArgument,
				ord,
				n.Index.Name,
			)
		}
	}
	return &compiledIndexScan{
		table:         n.Table,
		index:         n.Index,
		recSchema:     recSchema,
		keySpecs:      specs,
		keyColIdxs:    keyColIdxs,
		keySubCols:    keySubCols,
		keyPaths:      keyPaths,
		keyEvals:      keyEvals,
		keyIsDynamic:  keyIsDynamic,
		projInts:      projInts,
		recProjInts:   recProjInts,
		rowKeyPos:     rowKeyPos,
		outSchema:     tableScanColumnTypes(n.Table, n.Columns, n.ProjectedCols),
		prqlCols:      clonePRQLCols(n.Columns),
		keyBounds:     bounds,
		reverse:       n.Reverse,
		unordered:     n.Unordered,
		indexOnly:     n.IndexOnly,
		needKey:       needKey,
		needInclude:   needInclude,
		incSchema:     incSchema,
		indexOnlyMap:  indexOnlyMap,
		limitHint:     n.LimitHint,
		batchSizeHint: n.BatchSizeHint,
		explainStr:    n.Explain(),
	}, nil
}

func (c *compiledIndexScan) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledIndexScan) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledIndexScan) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	return &indexScanOp{
		opBase:  newOpBase(env, c.outSchema, params),
		tmpl:    c,
		rkBatch: make([]int64, 0, indexFetchBatchSize),
		valBuf:  make([]record.Value, len(c.projInts)),
	}, nil
}

type truncatedBoundCheck struct {
	keyPos  int
	colIdx  int
	subCol  int
	keyPath []int
	keyEval *eval.ExprEvaluator
	enumID  int
	hasLo   bool
	loVal   record.Value
	loIncl  bool
	hasHi   bool
	hiVal   record.Value
	hiIncl  bool
}

type indexRangeScratch struct {
	usedSpecs  []record.KeyColumnSpec
	prefixVals []record.Value
	fullVals   []record.Value
	pfxBytes   []byte
	exactKey   []byte
	loKey      []byte
	hiKey      []byte
	encBuf     []byte
	endBuf     []byte
}

type resolvedIndexRange struct {
	empty         bool
	isUniqueExact bool
	exactKey      []byte
	loKey         []byte
	hiKey         []byte // exclusive upper byte bound; nil means unbounded
	usedSpecs     []record.KeyColumnSpec
	truncCheck    *truncatedBoundCheck
}

func prefixEndInto(dst, p []byte) ([]byte, bool) {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] < 0xFF {
			dst = append(dst[:0], p[:i+1]...)
			dst[i]++
			return dst, true
		}
	}
	return nil, false
}

func truncateKeyPrefix(raw record.Value, maxEscapedBytes int) (record.Value, bool) {
	if maxEscapedBytes < 0 {
		return record.Value{}, false
	}
	switch raw.Type() {
	case record.TypeBlob:
		b := raw.Bytes()
		escaped := 0
		n := 0
		for n < len(b) {
			cost := 1
			if b[n] == 0x00 {
				cost = 2
			}
			if escaped+cost > maxEscapedBytes {
				break
			}
			escaped += cost
			n++
		}
		return record.BlobValue(b[:n]), true
	case record.TypeText:
		s := raw.Text()
		escaped := 0
		pos := 0
		for pos < len(s) {
			_, w := utf8.DecodeRuneInString(s[pos:])
			runeCost := 0
			for j := pos; j < pos+w; j++ {
				if s[j] == 0x00 {
					runeCost += 2
				} else {
					runeCost++
				}
			}
			if escaped+runeCost > maxEscapedBytes {
				break
			}
			escaped += runeCost
			pos += w
		}
		return record.TextValue(s[:pos]), true
	default:
		return record.Value{}, false
	}
}

func resolveTypedBoundValue(
	target record.Type,
	op valcmp.CompareOp,
	raw record.Value,
	isLower bool,
) (val record.Value, hasBound, incl, empty bool, err error) {
	if raw.IsNull() {
		return record.Value{}, false, false, true, nil
	}
	if target == record.TypeInt {
		nb, err := valcmp.NarrowNumericBound(op, raw)
		if err != nil {
			return record.Value{}, false, false, false, err
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			return record.Value{}, false, false, true, nil
		case valcmp.BoundAll:
			return record.Value{}, false, false, false, nil
		case valcmp.BoundExact, valcmp.BoundRange:
			if isLower && nb.Lower != nil {
				return record.IntValue(*nb.Lower), true, nb.LowerInclusive, false, nil
			}
			if !isLower && nb.Upper != nil {
				return record.IntValue(*nb.Upper), true, nb.UpperInclusive, false, nil
			}
			return record.Value{}, false, false, false, nil
		}
	}
	if target == record.TypeFloat && raw.Type() == record.TypeInt {
		i := raw.Int64()
		f := float64(i)
		if f >= -0x1p63 && f < 0x1p63 && int64(f) == i {
			return record.FloatValue(f), true, op == valcmp.OpEq || op == valcmp.OpGte || op == valcmp.OpLte, false, nil
		}
		if op == valcmp.OpEq {
			return record.Value{}, false, false, true, nil
		}
		if isLower {
			return record.FloatValue(math.Nextafter(f, math.Inf(-1))), true, true, false, nil
		}
		return record.FloatValue(math.Nextafter(f, math.Inf(1))), true, true, false, nil
	}
	if raw.Type() != target {
		return record.Value{}, false, false, false, fmt.Errorf(
			"%w: index bound got %s, want %s", record.ErrTypeMismatch, raw.Type(), target,
		)
	}
	return raw, true, op == valcmp.OpEq || op == valcmp.OpGte || op == valcmp.OpLte, false, nil
}

func validateDynamicBoundValue(v record.Value) (bool, error) {
	if v.IsNull() {
		return true, nil
	}
	vt := v.Type()
	if !vt.ValidColumnType() || !vt.KeyOrderable() {
		return false, fmt.Errorf(
			"%w: dynamic index bound type %s is not orderable",
			record.ErrTypeMismatch,
			vt,
		)
	}
	return false, nil
}

func sameDynamicBoundFamily(a, b record.Type) bool {
	if a == b {
		return true
	}
	return (a == record.TypeInt || a == record.TypeFloat) &&
		(b == record.TypeInt || b == record.TypeFloat)
}

func resolveSingleIndexColBound(
	cb compiledColRange,
	spec record.KeyColumnSpec,
	isDynamic bool,
	ectx *eval.EvalContext,
) (loVal record.Value, hasLo, loIncl bool, hiVal record.Value, hasHi, hiIncl, empty bool, resolvedSpec record.KeyColumnSpec, err error) {
	resolvedSpec = spec
	dyn := isDynamic || spec.Dynamic
	if cb.lower.ep.IsSet {
		rawLo, rerr := resolveEndpointValue(cb.lower, ectx)
		if rerr != nil {
			return record.Value{}, false, false, record.Value{}, false, false, false, resolvedSpec, rerr
		}
		op := valcmp.OpGt
		if cb.lower.ep.Inclusive {
			op = valcmp.OpGte
		}
		if cb.colRange.IsExact && cb.lower.ep.Expr == cb.upper.ep.Expr && cb.lower.ep.Expr != nil {
			op = valcmp.OpEq
		}
		if dyn {
			var emptyNull bool
			emptyNull, err = validateDynamicBoundValue(rawLo)
			if err != nil || emptyNull {
				return record.Value{}, false, false, record.Value{}, false, false, emptyNull, resolvedSpec, err
			}
			loVal, hasLo, loIncl = rawLo, true, op == valcmp.OpEq || op == valcmp.OpGte
		} else {
			loVal, hasLo, loIncl, empty, err = resolveTypedBoundValue(resolvedSpec.Type, op, rawLo, true)
			if err != nil || empty {
				return record.Value{}, false, false, record.Value{}, false, false, empty, resolvedSpec, err
			}
		}
		if op == valcmp.OpEq {
			return loVal, true, true, loVal, true, true, false, resolvedSpec, nil
		}
	}
	if cb.upper.ep.IsSet {
		rawHi, rerr := resolveEndpointValue(cb.upper, ectx)
		if rerr != nil {
			return record.Value{}, false, false, record.Value{}, false, false, false, resolvedSpec, rerr
		}
		op := valcmp.OpLt
		if cb.upper.ep.Inclusive {
			op = valcmp.OpLte
		}
		if dyn {
			var emptyNull bool
			emptyNull, err = validateDynamicBoundValue(rawHi)
			if err != nil || emptyNull {
				return record.Value{}, false, false, record.Value{}, false, false, emptyNull, resolvedSpec, err
			}
			hiVal, hasHi, hiIncl = rawHi, true, op == valcmp.OpEq || op == valcmp.OpLte
		} else {
			hiVal, hasHi, hiIncl, empty, err = resolveTypedBoundValue(resolvedSpec.Type, op, rawHi, false)
			if err != nil || empty {
				return record.Value{}, false, false, record.Value{}, false, false, empty, resolvedSpec, err
			}
		}
	}
	if hasLo && hasHi {
		if dyn && !sameDynamicBoundFamily(loVal.Type(), hiVal.Type()) {
			return record.Value{}, false, false, record.Value{}, false, false, true, resolvedSpec, nil
		}
		cmpRes, cerr := valcmp.CompareOrder(
			loVal, hiVal,
			valcmp.OrderOptions{LeftEnumID: resolvedSpec.EnumID, RightEnumID: resolvedSpec.EnumID},
		)
		if cerr != nil {
			return record.Value{}, false, false, record.Value{}, false, false, false, resolvedSpec, cerr
		}
		if cmpRes > 0 || (cmpRes == 0 && (!loIncl || !hiIncl)) {
			return record.Value{}, false, false, record.Value{}, false, false, true, resolvedSpec, nil
		}
	}
	return loVal, hasLo, loIncl, hiVal, hasHi, hiIncl, false, resolvedSpec, nil
}

func encodeBoundSide(
	pfxBytes []byte,
	specs []record.KeyColumnSpec,
	prefixVals []record.Value,
	val record.Value,
	isLower, incl bool,
	sc *indexRangeScratch,
) (loSide, hiSide []byte, truncated, empty bool, err error) {
	spec := specs[len(specs)-1]
	sc.fullVals = append(append(sc.fullVals[:0], prefixVals...), val)
	enc, err := record.EncodeKey(sc.encBuf[:0], specs, sc.fullVals)
	if err == nil {
		sc.encBuf = enc
		if isLower != spec.Desc {
			// Lower byte bound in ASC, or upper value bound in DESC.
			if incl {
				return enc, nil, false, false, nil
			}
			next, ok := prefixEndInto(sc.endBuf[:0], enc)
			if !ok {
				return nil, nil, false, true, nil
			}
			sc.endBuf = next
			return next, nil, false, false, nil
		}
		// Upper byte bound in ASC, or lower value bound in DESC.
		if incl {
			if end, ok := prefixEndInto(sc.endBuf[:0], enc); ok {
				sc.endBuf = end
				return nil, end, false, false, nil
			}
			sc.endBuf = append(append(sc.endBuf[:0], pfxBytes...), 0x02)
			return nil, sc.endBuf, false, false, nil
		}
		return nil, enc, false, false, nil
	}
	if !errors.Is(err, record.ErrIndexKeyTooLarge) {
		return nil, nil, false, false, err
	}

	// Stored index keys are <= MaxIndexKeyBytes; truncate Text/Blob to a valid prefix and filter rows exactly.
	headerBytes := 1
	if spec.Dynamic {
		headerBytes = 2
	}
	budget := record.MaxIndexKeyBytes - len(pfxBytes) - headerBytes - 2
	pfxVal, ok := truncateKeyPrefix(val, budget)
	if !ok {
		return nil, nil, false, true, nil
	}
	sc.fullVals = append(append(sc.fullVals[:0], prefixVals...), pfxVal)
	encP, err := record.EncodeKey(sc.encBuf[:0], specs, sc.fullVals)
	if err != nil {
		if errors.Is(err, record.ErrIndexKeyTooLarge) {
			return nil, nil, false, true, nil
		}
		return nil, nil, false, false, err
	}
	sc.encBuf = encP
	unterm := encP[:len(encP)-2]
	if isLower != spec.Desc {
		if !spec.Desc {
			return encP, nil, true, false, nil
		}
		return unterm, nil, true, false, nil
	}
	if end, ok := prefixEndInto(sc.endBuf[:0], unterm); ok {
		sc.endBuf = end
		return nil, end, true, false, nil
	}
	sc.endBuf = append(append(sc.endBuf[:0], pfxBytes...), 0x02)
	return nil, sc.endBuf, true, false, nil
}

func tightenScratchByteInterval(sc *indexRangeScratch, newLo, newHi []byte) {
	if newLo != nil && (sc.loKey == nil || bytes.Compare(newLo, sc.loKey) > 0) {
		sc.loKey = append(sc.loKey[:0], newLo...)
	}
	if newHi != nil && (sc.hiKey == nil || bytes.Compare(newHi, sc.hiKey) < 0) {
		sc.hiKey = append(sc.hiKey[:0], newHi...)
	}
}

func resolveIndexKeyRange(
	tmpl *compiledIndexScan,
	ectx *eval.EvalContext,
	sc *indexRangeScratch,
) (resolvedIndexRange, error) {
	if sc == nil {
		sc = &indexRangeScratch{}
	}
	if cap(sc.usedSpecs) < len(tmpl.keySpecs) {
		sc.usedSpecs = slices.Clone(tmpl.keySpecs)
	} else {
		sc.usedSpecs = sc.usedSpecs[:len(tmpl.keySpecs)]
		copy(sc.usedSpecs, tmpl.keySpecs)
	}
	usedSpecs := sc.usedSpecs
	if len(tmpl.keyBounds) == 0 {
		return resolvedIndexRange{usedSpecs: usedSpecs}, nil
	}

	m := len(tmpl.keyBounds)
	prefixVals := sc.prefixVals[:0]
	var lastLo, lastHi record.Value
	var hasLo, loIncl, hasHi, hiIncl bool

	for i := range m {
		lv, hLo, lIn, hv, hHi, hIn, empty, rSpec, err := resolveSingleIndexColBound(
			tmpl.keyBounds[i], usedSpecs[i], tmpl.keyIsDynamic[i], ectx,
		)
		if err != nil {
			sc.prefixVals = prefixVals
			return resolvedIndexRange{}, err
		}
		if empty {
			sc.prefixVals = prefixVals
			return resolvedIndexRange{empty: true}, nil
		}
		usedSpecs[i] = rSpec
		if i < m-1 {
			if !hLo || !hHi || !lIn || !hIn {
				sc.prefixVals = prefixVals
				return resolvedIndexRange{}, fmt.Errorf("%w: non-exact prefix bound at key %d", ErrInvalidArgument, i)
			}
			c, err := valcmp.CompareOrder(
				lv, hv, valcmp.OrderOptions{LeftEnumID: rSpec.EnumID, RightEnumID: rSpec.EnumID},
			)
			if err != nil {
				sc.prefixVals = prefixVals
				return resolvedIndexRange{}, err
			}
			if c != 0 {
				sc.prefixVals = prefixVals
				return resolvedIndexRange{empty: true}, nil
			}
			prefixVals = append(prefixVals, lv)
			continue
		}
		lastLo, hasLo, loIncl = lv, hLo, lIn
		lastHi, hasHi, hiIncl = hv, hHi, hIn
	}
	sc.prefixVals = prefixVals

	var pfxBytes []byte
	if m > 1 {
		var err error
		pfxBytes, err = record.EncodeKey(sc.pfxBytes[:0], usedSpecs[:m-1], prefixVals)
		if err != nil {
			if errors.Is(err, record.ErrIndexKeyTooLarge) {
				return resolvedIndexRange{empty: true}, nil
			}
			return resolvedIndexRange{}, err
		}
		sc.pfxBytes = pfxBytes
	}

	tailSpec := usedSpecs[m-1]
	allExact := hasLo && hasHi && loIncl && hiIncl
	if allExact {
		c, err := valcmp.CompareOrder(
			lastLo, lastHi,
			valcmp.OrderOptions{LeftEnumID: tailSpec.EnumID, RightEnumID: tailSpec.EnumID},
		)
		if err != nil {
			return resolvedIndexRange{}, err
		}
		allExact = c == 0
	}
	if allExact {
		sc.fullVals = append(append(sc.fullVals[:0], prefixVals...), lastLo)
		exactKey, err := record.EncodeKey(sc.exactKey[:0], usedSpecs[:m], sc.fullVals)
		if err != nil {
			if errors.Is(err, record.ErrIndexKeyTooLarge) {
				return resolvedIndexRange{empty: true}, nil
			}
			return resolvedIndexRange{}, err
		}
		sc.exactKey = exactKey
		if tmpl.index.Unique && m == len(tmpl.index.Keys) {
			return resolvedIndexRange{
				isUniqueExact: true,
				exactKey:      exactKey,
				usedSpecs:     usedSpecs,
			}, nil
		}
	}

	sc.loKey = append(append(sc.loKey[:0], pfxBytes...), 0x01)
	sc.hiKey = append(append(sc.hiKey[:0], pfxBytes...), 0x02)
	if tailSpec.Dynamic {
		var famType record.Type
		if hasLo {
			famType = lastLo.Type()
		} else if hasHi {
			famType = lastHi.Type()
		}
		if famType != record.TypeNull {
			if famLo, famHi, ok := record.EncodeDynamicFamilyPrefix(tailSpec, famType); ok {
				sc.endBuf = append(append(sc.endBuf[:0], pfxBytes...), famLo...)
				sc.encBuf = append(append(sc.encBuf[:0], pfxBytes...), famHi...)
				tightenScratchByteInterval(sc, sc.endBuf, sc.encBuf)
			}
		}
	}
	var truncCheck *truncatedBoundCheck

	makeTruncCheck := func() *truncatedBoundCheck {
		return &truncatedBoundCheck{
			keyPos:  m - 1,
			colIdx:  tmpl.keyColIdxs[m-1],
			subCol:  tmpl.keySubCols[m-1],
			keyPath: tmpl.keyPaths[m-1],
			keyEval: tmpl.keyEvals[m-1],
			enumID:  tailSpec.EnumID,
		}
	}

	if hasLo {
		sLo, sHi, trunc, empty, err := encodeBoundSide(pfxBytes, usedSpecs[:m], prefixVals, lastLo, true, loIncl, sc)
		if err != nil {
			return resolvedIndexRange{}, err
		}
		if empty {
			return resolvedIndexRange{empty: true}, nil
		}
		tightenScratchByteInterval(sc, sLo, sHi)
		if trunc {
			truncCheck = makeTruncCheck()
			truncCheck.hasLo = true
			truncCheck.loVal = lastLo.Clone()
			truncCheck.loIncl = loIncl
		}
	}

	if hasHi {
		sLo, sHi, trunc, empty, err := encodeBoundSide(pfxBytes, usedSpecs[:m], prefixVals, lastHi, false, hiIncl, sc)
		if err != nil {
			return resolvedIndexRange{}, err
		}
		if empty {
			return resolvedIndexRange{empty: true}, nil
		}
		tightenScratchByteInterval(sc, sLo, sHi)
		if trunc {
			if truncCheck == nil {
				truncCheck = makeTruncCheck()
			}
			truncCheck.hasHi = true
			truncCheck.hiVal = lastHi.Clone()
			truncCheck.hiIncl = hiIncl
		}
	}

	if sc.hiKey != nil && bytes.Compare(sc.loKey, sc.hiKey) >= 0 {
		return resolvedIndexRange{empty: true}, nil
	}

	return resolvedIndexRange{
		loKey:      sc.loKey,
		hiKey:      sc.hiKey,
		usedSpecs:  usedSpecs,
		truncCheck: truncCheck,
	}, nil
}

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
		k := cur.Key()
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

func (o *indexScanOp) matchesTruncCheck(ctx context.Context, rowBytes []byte) (bool, error) {
	tc := o.keyRange.truncCheck
	if tc == nil {
		return true, nil
	}
	if tc.keyEval != nil {
		rowVals, err := record.DecodeRow(rowBytes, o.tmpl.recSchema, o.truncRowBuf[:0])
		if err != nil {
			return false, err
		}
		for i := range rowVals {
			if !rowVals[i].IsToast() {
				continue
			}
			resolved, err := record.DetoastValue(
				ctx,
				&o.reader,
				o.tmpl.recSchema.Column(i),
				rowVals[i],
				o.env.maxValueBytes,
			)
			if err != nil {
				return false, err
			}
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
		val, err = record.DetoastValue(ctx, &o.reader, colSpec, val, o.env.maxValueBytes)
		if err != nil {
			return false, err
		}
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
			k := cur.Key()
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
			o.tmpl.rowKeyPos, o.env.maxValueBytes, o.valBuf, o.outChunk,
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
				o.tmpl.rowKeyPos, o.env.maxValueBytes, o.valBuf, o.outChunk,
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
	o.truncRowBuf = o.truncRowBuf[:0]
	o.keyBuf = o.keyBuf[:0]
	o.incBuf = o.incBuf[:0]
	o.hasResume = false
	o.closed = true
	return nil
}

func (o *indexScanOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *indexScanOp) Children() []Operator      { return nil }
func (o *indexScanOp) Explain() ExplainNode {
	name := "IndexScan"
	if o.tmpl.indexOnly {
		name = "IndexOnlyScan"
	}
	return o.buildExplain(name, o.tmpl.explainStr, nil)
}
func (o *indexScanOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *indexScanOp) Rebind(params eval.Params) error {
	err := o.Close()
	o.params = slices.Clone(params)
	return err
}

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
			o.tmpl.rowKeyPos, o.env.maxValueBytes, o.valBuf, o.outChunk,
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

func (o *indexUnionOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *indexUnionOp) Children() []Operator      { return slices.Clone(o.branches) }
func (o *indexUnionOp) Explain() ExplainNode {
	return o.buildExplain("IndexUnion", o.tmpl.explainStr, o.branches)
}
func (o *indexUnionOp) Stats() OperatorStats { return o.snapshotStats() }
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

// ---------------------------------------------------------------------------
// Filter Operator (zero-copy selection vector)
// ---------------------------------------------------------------------------

type compiledFilter struct {
	input      compiledNode
	predEval   *eval.ExprEvaluator
	inPRQLCols []ir.Column
	explainStr string
}

func compileFilterNode(n *plan.PhysicalFilter) (*compiledFilter, error) {
	if n.Input == nil || n.Predicate == nil {
		return nil, fmt.Errorf("%w: Filter missing input or predicate", ErrInvalidArgument)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	predEval, err := eval.NewExprEvaluator(n.Predicate, inNode.schema(), inNode.prqlSchema())
	if err != nil {
		return nil, err
	}
	return &compiledFilter{
		input:      inNode,
		predEval:   predEval,
		inPRQLCols: inNode.prqlSchema(),
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledFilter) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledFilter) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledFilter) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &filterOp{
		opBase: newOpBase(env, c.input.schema(), params),
		tmpl:   c,
		child:  child,
	}, nil
}

type filterOp struct {
	opBase
	tmpl   *compiledFilter
	child  Operator
	selBuf []uint32
}

func (o *filterOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.startRun()
	return o.child.Open(ctx)
}

func (o *filterOp) resetProbe(ctx context.Context, params eval.Params) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if !o.opened || o.closed {
		o.startRun()
	}
	o.copyParamsInPlace(params)
	return o.child.(probeResetter).resetProbe(ctx, params)
}

func (o *filterOp) releaseProbePins() error {
	return o.child.(probeResetter).releaseProbePins()
}

func (o *filterOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed {
		return nil, nil
	}
	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	for {
		chunk, err := o.child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if chunk == nil || chunk.LogicalLen() == 0 {
			return nil, nil
		}
		o.stats.RowsIn += int64(chunk.LogicalLen())

		o.selBuf, err = o.tmpl.predEval.EvalFilter(ctx, chunk, o.selBuf[:0], evalCtx)
		if err != nil {
			return nil, err
		}
		if len(o.selBuf) == 0 {
			continue
		}
		if err := chunk.SetSelection(o.selBuf); err != nil {
			return nil, err
		}
		o.stats.RowsOut += int64(len(o.selBuf))
		o.stats.ChunksOut++
		return chunk, nil
	}
}

func (o *filterOp) Close() error {
	o.selBuf = nil
	o.closed = true
	return o.child.Close()
}

func (o *filterOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *filterOp) Children() []Operator      { return []Operator{o.child} }
func (o *filterOp) Explain() ExplainNode {
	return o.buildExplain("Filter", o.tmpl.explainStr, []Operator{o.child})
}
func (o *filterOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *filterOp) Rebind(params eval.Params) error {
	o.params = slices.Clone(params)
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// Project Operator
// ---------------------------------------------------------------------------

type compiledProject struct {
	input           compiledNode
	exprEvals       []*eval.ExprEvaluator
	passThroughCols []int
	allPassThrough  bool
	outSchema       []eval.ColumnType
	prqlCols        []ir.Column
	inPRQLCols      []ir.Column
	explainStr      string
}

func compileProjectNode(n *plan.PhysicalProject) (*compiledProject, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: Project missing input", ErrInvalidArgument)
	}
	if len(n.Exprs) != len(n.Columns) {
		return nil, fmt.Errorf(
			"%w: Project expr count %d != column count %d",
			ErrInvalidArgument,
			len(n.Exprs),
			len(n.Columns),
		)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	inTypes := inNode.schema()
	inPRQL := inNode.prqlSchema()
	evals := make([]*eval.ExprEvaluator, len(n.Exprs))
	passThroughCols := make([]int, len(n.Exprs))
	allPassThrough := len(n.Exprs) > 0
	for i, expr := range n.Exprs {
		ev, err := eval.NewExprEvaluator(expr, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		evals[i] = ev
		if ref, ok := expr.(*ir.ColumnRef); ok && len(ref.Path) == 0 && ref.Index >= 0 && ref.Index < len(inTypes) {
			passThroughCols[i] = ref.Index
		} else {
			passThroughCols[i] = -1
			allPassThrough = false
		}
	}
	return &compiledProject{
		input:           inNode,
		exprEvals:       evals,
		passThroughCols: passThroughCols,
		allPassThrough:  allPassThrough,
		outSchema:       columnTypesFromPRQL(n.Columns),
		prqlCols:        clonePRQLCols(n.Columns),
		inPRQLCols:      inPRQL,
		explainStr:      n.Explain(),
	}, nil
}

func (c *compiledProject) schema() []eval.ColumnType { return c.outSchema }
func (c *compiledProject) prqlSchema() []ir.Column   { return c.prqlCols }
func (c *compiledProject) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	base := newOpBase(env, c.outSchema, params)
	nCols := len(c.exprEvals)
	return &projectOp{
		opBase:   base,
		tmpl:     c,
		child:    child,
		outChunk: eval.NewChunkFromVectors(make([]*eval.Vector, nCols), base.mem),
		owned:    make([]bool, nCols),
	}, nil
}

type projectOp struct {
	opBase
	tmpl     *compiledProject
	child    Operator
	outChunk *eval.Chunk
	owned    []bool
}

func (o *projectOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseOwnedVectors()
	o.startRun()
	return o.child.Open(ctx)
}

func (o *projectOp) ensureOutChunk() {
	nCols := len(o.tmpl.exprEvals)
	if o.outChunk == nil {
		o.outChunk = eval.NewChunkFromVectors(make([]*eval.Vector, nCols), o.mem)
	}
	if len(o.owned) != nCols {
		o.owned = make([]bool, nCols)
	}
}

func (o *projectOp) releaseOwnedVectors() {
	if o.outChunk == nil {
		return
	}
	for i, col := range o.outChunk.Cols {
		if i < len(o.owned) && o.owned[i] && col != nil {
			col.Close()
		}
		o.outChunk.Cols[i] = nil
		if i < len(o.owned) {
			o.owned[i] = false
		}
	}
	o.outChunk.Len = 0
	o.outChunk.Sel = o.outChunk.Sel[:0]
	o.outChunk.HasSel = false
}

func (o *projectOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed {
		return nil, nil
	}
	o.releaseOwnedVectors()

	inChunk, err := o.child.Next(ctx)
	if err != nil {
		return nil, err
	}
	if inChunk == nil || inChunk.LogicalLen() == 0 {
		return nil, nil
	}

	n := inChunk.LogicalLen()
	o.stats.RowsIn += int64(n)
	o.ensureOutChunk()

	if o.tmpl.allPassThrough {
		canBorrowAll := true
		for _, srcIdx := range o.tmpl.passThroughCols {
			if srcIdx < 0 || srcIdx >= len(inChunk.Cols) || inChunk.Cols[srcIdx].Len() != inChunk.Len {
				canBorrowAll = false
				break
			}
		}
		if canBorrowAll {
			for i, srcIdx := range o.tmpl.passThroughCols {
				o.outChunk.Cols[i] = inChunk.Cols[srcIdx]
				o.owned[i] = false
			}
			o.outChunk.Len = inChunk.Len
			if inChunk.HasSel {
				prevSelBytes := o.outChunk.SelReservedBytes()
				prevSelCap := cap(o.outChunk.Sel)
				if err := o.outChunk.SetSelection(inChunk.Sel); err != nil {
					o.releaseOwnedVectors()
					return nil, err
				}
				if o.mem != nil {
					if curSelBytes := o.outChunk.SelReservedBytes(); curSelBytes > prevSelBytes {
						o.stats.AllocBytes += curSelBytes - prevSelBytes
					}
				} else if curSelCap := cap(o.outChunk.Sel); curSelCap > prevSelCap {
					o.stats.AllocBytes += int64(curSelCap-prevSelCap) * 4
				}
			}
			o.stats.RowsOut += int64(n)
			o.stats.ChunksOut++
			return o.outChunk, nil
		}
	}

	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	for i, ev := range o.tmpl.exprEvals {
		srcIdx := -1
		if i < len(o.tmpl.passThroughCols) {
			srcIdx = o.tmpl.passThroughCols[i]
		}
		if !inChunk.HasSel && srcIdx >= 0 && srcIdx < len(inChunk.Cols) && inChunk.Cols[srcIdx].Len() == inChunk.Len {
			o.outChunk.Cols[i] = inChunk.Cols[srcIdx]
			o.owned[i] = false
			continue
		}
		vec, err := ev.EvalBatch(ctx, inChunk, o.mem, evalCtx)
		if err != nil {
			o.releaseOwnedVectors()
			return nil, err
		}
		o.stats.AllocBytes += vec.EstimatedBytes()
		o.outChunk.Cols[i] = vec
		o.owned[i] = true
	}

	o.outChunk.Len = n
	o.stats.RowsOut += int64(n)
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *projectOp) Close() error {
	if o.outChunk != nil {
		for i, col := range o.outChunk.Cols {
			if i < len(o.owned) && o.owned[i] && col != nil {
				col.Close()
			}
		}
		o.outChunk.ReleaseSelection()
		o.outChunk = nil
	}
	o.owned = nil
	o.closed = true
	return o.child.Close()
}

func (o *projectOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *projectOp) Children() []Operator      { return []Operator{o.child} }
func (o *projectOp) Explain() ExplainNode {
	return o.buildExplain("Project", o.tmpl.explainStr, []Operator{o.child})
}
func (o *projectOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *projectOp) Rebind(params eval.Params) error {
	o.releaseOwnedVectors()
	o.params = slices.Clone(params)
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// Limit Operator
// ---------------------------------------------------------------------------

type compiledLimit struct {
	input      compiledNode
	offset     int64
	limit      int64
	hasLimit   bool
	startEval  *eval.ExprEvaluator
	endEval    *eval.ExprEvaluator
	explainStr string
}

func compileLimitNode(n *plan.PhysicalLimit) (*compiledLimit, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: Limit missing input", ErrInvalidArgument)
	}
	if n.Offset < 0 || (n.HasLimit && n.Limit < 0) {
		return nil, fmt.Errorf("%w: negative limit/offset (%d/%d)", ErrInvalidArgument, n.Offset, n.Limit)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	var startEval, endEval *eval.ExprEvaluator
	if n.StartExpr != nil {
		startEval, err = eval.NewExprEvaluator(n.StartExpr, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	if n.EndExpr != nil {
		endEval, err = eval.NewExprEvaluator(n.EndExpr, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	return &compiledLimit{
		input:      inNode,
		offset:     n.Offset,
		limit:      n.Limit,
		hasLimit:   n.HasLimit,
		startEval:  startEval,
		endEval:    endEval,
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledLimit) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledLimit) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledLimit) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &limitOp{
		opBase: newOpBase(env, c.input.schema(), params),
		tmpl:   c,
		child:  child,
	}, nil
}

type limitOp struct {
	opBase
	tmpl        *compiledLimit
	child       Operator
	effOffset   int64
	effLimit    int64
	hasLimit    bool
	empty       bool
	skipped     int64
	emitted     int64
	childClosed bool
	selBuf      []uint32
}

func (o *limitOp) resolveBounds() error {
	o.effOffset = o.tmpl.offset
	o.effLimit = o.tmpl.limit
	o.hasLimit = o.tmpl.hasLimit
	o.empty = o.hasLimit && o.effLimit == 0

	evalCtx := o.evalContext(nil)
	if o.tmpl.startEval != nil {
		sv, err := o.tmpl.startEval.EvalRow(evalCtx)
		if err != nil {
			return err
		}
		if sv.IsNull() {
			o.empty = true
			return nil
		}
		if sv.Type() != record.TypeInt {
			return fmt.Errorf("%w: take start must be int, got %s", record.ErrTypeMismatch, sv.Type())
		}
		startVal := sv.Int64()
		if startVal < 0 {
			return fmt.Errorf("%w: negative take start %d", ErrInvalidArgument, startVal)
		}
		if startVal > 1 {
			o.effOffset = startVal - 1
		} else {
			o.effOffset = 0
		}
	}

	if o.tmpl.endEval != nil {
		ev, err := o.tmpl.endEval.EvalRow(evalCtx)
		if err != nil {
			return err
		}
		if ev.IsNull() {
			o.empty = true
			return nil
		}
		if ev.Type() != record.TypeInt {
			return fmt.Errorf("%w: take end must be int, got %s", record.ErrTypeMismatch, ev.Type())
		}
		endVal := ev.Int64()
		if endVal < 0 {
			return fmt.Errorf("%w: negative take end %d", ErrInvalidArgument, endVal)
		}
		if endVal == 0 || o.effOffset == math.MaxInt64 {
			o.empty = true
			return nil
		}
		startOneBased := o.effOffset + 1
		if endVal < startOneBased {
			o.empty = true
			return nil
		}
		diff := endVal - startOneBased
		if diff == math.MaxInt64 {
			o.hasLimit = false
			o.effLimit = 0
		} else {
			o.hasLimit = true
			o.effLimit = diff + 1
		}
	}
	return nil
}

func (o *limitOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.startRun()
	o.skipped = 0
	o.emitted = 0
	o.childClosed = false

	if err := o.resolveBounds(); err != nil {
		return err
	}
	if o.empty {
		o.childClosed = true
		return nil
	}
	return o.child.Open(ctx)
}

func (o *limitOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed || o.empty || (o.hasLimit && o.emitted >= o.effLimit) {
		if !o.childClosed {
			o.childClosed = true
			_ = o.child.Close()
		}
		return nil, nil
	}

	for {
		chunk, err := o.child.Next(ctx)
		if err != nil {
			return nil, err
		}
		if chunk == nil || chunk.LogicalLen() == 0 {
			return nil, nil
		}

		n := chunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		startIdx := 0
		if o.skipped < o.effOffset {
			needSkip := o.effOffset - o.skipped
			if int64(n) <= needSkip {
				o.skipped += int64(n)
				continue
			}
			startIdx = int(needSkip)
			o.skipped = o.effOffset
		}

		takeCount := n - startIdx
		if o.hasLimit {
			rem := o.effLimit - o.emitted
			if rem <= 0 {
				o.childClosed = true
				_ = o.child.Close()
				return nil, nil
			}
			if int64(takeCount) > rem {
				takeCount = int(rem)
			}
		}

		o.emitted += int64(takeCount)
		o.stats.RowsOut += int64(takeCount)
		o.stats.ChunksOut++

		if startIdx == 0 && takeCount == n && !chunk.HasSel {
			return chunk, nil
		}
		o.selBuf = o.selBuf[:0]
		for i := range takeCount {
			o.selBuf = append(o.selBuf, uint32(chunk.RowIndex(startIdx+i)))
		}
		if err := chunk.SetSelection(o.selBuf); err != nil {
			return nil, err
		}
		return chunk, nil
	}
}

func (o *limitOp) Close() error {
	o.selBuf = nil
	o.closed = true
	if o.childClosed {
		return nil
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *limitOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *limitOp) Children() []Operator      { return []Operator{o.child} }
func (o *limitOp) Explain() ExplainNode {
	return o.buildExplain("Limit", o.tmpl.explainStr, []Operator{o.child})
}
func (o *limitOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *limitOp) Rebind(params eval.Params) error {
	o.params = slices.Clone(params)
	o.childClosed = false
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// Shared SortKey helper for Sort and TopN
// ---------------------------------------------------------------------------

type compiledSortKey struct {
	eval         *eval.ExprEvaluator
	desc         bool
	enumID       int
	directColIdx int
}

func compileSortKeys(fields []ir.SortField, inNode compiledNode) ([]compiledSortKey, error) {
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: sort requires at least one key", ErrInvalidArgument)
	}
	inTypes := inNode.schema()
	inPRQL := inNode.prqlSchema()
	keys := make([]compiledSortKey, len(fields))
	for i, sf := range fields {
		if sf.Expr == nil {
			return nil, fmt.Errorf("%w: sort key %d has nil expression", ErrInvalidArgument, i)
		}
		ev, err := eval.NewExprEvaluator(sf.Expr, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		keys[i] = compiledSortKey{
			eval:         ev,
			desc:         sf.Desc,
			enumID:       ev.OutputType().EnumID,
			directColIdx: eval.DirectColIndex(ev),
		}
	}
	return keys, nil
}

func evalSortKeyVectors(
	ctx context.Context,
	keys []compiledSortKey,
	chunk *eval.Chunk,
	mem *eval.MemoryAccount,
	evalCtx *eval.EvalContext,
) ([]*eval.Vector, int64, error) {
	vecs := make([]*eval.Vector, len(keys))
	var alloc int64
	for i, k := range keys {
		v, err := k.eval.EvalBatch(ctx, chunk, mem, evalCtx)
		if err != nil {
			for j := range i {
				vecs[j].Close()
			}
			return nil, 0, err
		}
		alloc += v.EstimatedBytes()
		vecs[i] = v
	}
	return vecs, alloc, nil
}

func evalComputedSortKeyVectors(
	ctx context.Context,
	keys []compiledSortKey,
	chunk *eval.Chunk,
	mem *eval.MemoryAccount,
	evalCtx *eval.EvalContext,
) ([]*eval.Vector, int64, error) {
	hasComputed := false
	for _, k := range keys {
		if k.directColIdx < 0 {
			hasComputed = true
			break
		}
	}
	if !hasComputed {
		return nil, 0, nil
	}
	vecs := make([]*eval.Vector, len(keys))
	var alloc int64
	for i, k := range keys {
		if k.directColIdx >= 0 {
			continue
		}
		v, err := k.eval.EvalBatch(ctx, chunk, mem, evalCtx)
		if err != nil {
			for j := range i {
				if vecs[j] != nil {
					vecs[j].Close()
				}
			}
			return nil, 0, err
		}
		alloc += v.EstimatedBytes()
		vecs[i] = v
	}
	return vecs, alloc, nil
}

func closeSortKeyVectors(vecs []*eval.Vector) {
	for _, v := range vecs {
		if v != nil {
			v.Close()
		}
	}
}

// ---------------------------------------------------------------------------
// Sort Operator (WorkMem-bounded)
// ---------------------------------------------------------------------------

type compiledSort struct {
	input      compiledNode
	keys       []compiledSortKey
	inPRQLCols []ir.Column
	explainStr string
}

func compileSortNode(n *plan.PhysicalSort) (*compiledSort, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: Sort missing input", ErrInvalidArgument)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	keys, err := compileSortKeys(n.OrderBy, inNode)
	if err != nil {
		return nil, err
	}
	return &compiledSort{
		input:      inNode,
		keys:       keys,
		inPRQLCols: inNode.prqlSchema(),
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledSort) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledSort) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledSort) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &sortOp{
		opBase: newOpBase(env, c.input.schema(), params),
		tmpl:   c,
		child:  child,
	}, nil
}

type sortRowRef struct {
	batchIdx int32
	rowIdx   int32
	seq      int64
}

type sortOp struct {
	opBase
	tmpl         *compiledSort
	child        Operator
	dataChunks   []*eval.Chunk
	keyVecs      [][]*eval.Vector
	refs         []sortRowRef
	refsReserved int64
	colTypes     []eval.ColumnType
	colAllNull   []bool
	outChunk     *eval.Chunk
	emitPos      int
	materialized bool
	childClosed  bool
}

func (o *sortOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.emitPos = 0
	o.materialized = false
	o.childClosed = false
	return o.child.Open(ctx)
}

func (o *sortOp) releaseKeys() {
	for _, kv := range o.keyVecs {
		closeSortKeyVectors(kv)
	}
	o.keyVecs = nil
}

func (o *sortOp) releaseStorage() {
	o.releaseKeys()
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	for _, c := range o.dataChunks {
		c.Close()
	}
	o.dataChunks = nil
	if o.refsReserved > 0 && o.mem != nil {
		o.mem.Release(o.refsReserved)
		o.refsReserved = 0
	}
	o.refs = nil
	o.colTypes = nil
	o.colAllNull = nil
}

func chunkColHasNonNull(ch *eval.Chunk, col int) bool {
	vec := ch.Cols[col]
	n := ch.LogicalLen()
	for i := range n {
		if !vec.IsNull(ch.RowIndex(i)) {
			return true
		}
	}
	return false
}

func reconcileChunkTypes(
	inChunk *eval.Chunk,
	colTypes *[]eval.ColumnType,
	colAllNull *[]bool,
	onMigrate func(col int, from, to eval.ColumnType) error,
) error {
	if *colTypes == nil {
		types := make([]eval.ColumnType, len(inChunk.Cols))
		allNull := make([]bool, len(inChunk.Cols))
		for i, col := range inChunk.Cols {
			types[i] = col.ColumnType()
			allNull[i] = !chunkColHasNonNull(inChunk, i)
		}
		*colTypes = types
		*colAllNull = allNull
		return nil
	}
	if len(inChunk.Cols) != len(*colTypes) {
		return fmt.Errorf("%w: got %d columns, want %d", record.ErrSchemaMismatch, len(inChunk.Cols), len(*colTypes))
	}
	for i, col := range inChunk.Cols {
		cur := (*colTypes)[i]
		inc := col.ColumnType()
		hasNonNull := chunkColHasNonNull(inChunk, i)
		if cur.Equal(inc) {
			if hasNonNull {
				(*colAllNull)[i] = false
			}
			continue
		}
		if (*colAllNull)[i] {
			if !hasNonNull {
				continue
			}
			if onMigrate != nil {
				if err := onMigrate(i, cur, inc); err != nil {
					return err
				}
			}
			(*colTypes)[i] = inc
			(*colAllNull)[i] = false
			continue
		}
		if !hasNonNull {
			continue
		}
		if cur.Type == record.TypeInt && inc.Type == record.TypeFloat {
			if onMigrate != nil {
				if err := onMigrate(i, cur, inc); err != nil {
					return err
				}
			}
			(*colTypes)[i] = inc
			continue
		}
		if cur.Type == record.TypeFloat && inc.Type == record.TypeInt {
			continue
		}
		return fmt.Errorf("%w: column %d type mismatch (%v vs %v)", record.ErrTypeMismatch, i, cur.Type, inc.Type)
	}
	return nil
}

func migrateSortChunkColumn(
	chunks []*eval.Chunk,
	col int,
	from, to eval.ColumnType,
	mem *eval.MemoryAccount,
) (int64, error) {
	var allocDelta int64
	for _, ch := range chunks {
		oldVec := ch.Cols[col]
		n := oldVec.Len()
		newVec, err := eval.NewVector(to, max(n, 1), mem)
		if err != nil {
			return allocDelta, err
		}
		if err := populateMigratedSortVec(oldVec, newVec, n, from, to); err != nil {
			newVec.Close()
			return allocDelta, err
		}
		oldBytes := oldVec.EstimatedBytes()
		newBytes := newVec.EstimatedBytes()
		ch.Cols[col] = newVec
		oldVec.Close()
		if newBytes > oldBytes {
			allocDelta += newBytes - oldBytes
		}
	}
	return allocDelta, nil
}

func populateMigratedSortVec(oldVec, newVec *eval.Vector, n int, from, to eval.ColumnType) error {
	if from.Type == record.TypeInt && to.Type == record.TypeFloat {
		ints := oldVec.Ints()
		for r := range n {
			if oldVec.IsNull(r) {
				if err := newVec.AppendNull(); err != nil {
					return err
				}
				continue
			}
			if err := newVec.AppendValue(record.FloatValue(float64(ints[r]))); err != nil {
				return err
			}
		}
		return nil
	}
	for range n {
		if err := newVec.AppendNull(); err != nil {
			return err
		}
	}
	return nil
}

func compactChunkWithWidening(src, dst *eval.Chunk, colTypes []eval.ColumnType) error {
	n := src.LogicalLen()
	for c, dstVec := range dst.Cols {
		srcVec := src.Cols[c]
		target := colTypes[c]
		if srcVec.ColumnType().Equal(target) {
			for i := range n {
				if err := srcVec.CopyRowTo(src.RowIndex(i), dstVec); err != nil {
					return err
				}
			}
			continue
		}
		if err := copyWidenedOrNullColumn(src, srcVec, dstVec, target, n); err != nil {
			return err
		}
	}
	dst.Len = n
	return nil
}

func copyWidenedOrNullColumn(
	src *eval.Chunk,
	srcVec, dstVec *eval.Vector,
	target eval.ColumnType,
	n int,
) error {
	for i := range n {
		phys := src.RowIndex(i)
		if srcVec.IsNull(phys) {
			if err := dstVec.AppendNull(); err != nil {
				return err
			}
			continue
		}
		if target.Type == record.TypeFloat && srcVec.Type() == record.TypeInt {
			v := record.FloatValue(float64(srcVec.Ints()[phys]))
			if err := dstVec.AppendValue(v); err != nil {
				return err
			}
			continue
		}
		return fmt.Errorf("%w: got %v, want %v", record.ErrTypeMismatch, srcVec.Type(), target.Type)
	}
	return nil
}

func (o *sortOp) reserveRefs(newCount int) error {
	needBytes := int64(newCount) * sortRowRefSizeBytes
	if needBytes <= o.refsReserved {
		return nil
	}
	newCap := max(newCount, max(len(o.refs)*2, 64))
	targetBytes := int64(newCap) * sortRowRefSizeBytes
	if err := o.mem.Reallocate(o.refsReserved, targetBytes); err != nil {
		return err
	}
	o.stats.AllocBytes += targetBytes - o.refsReserved
	o.refsReserved = targetBytes
	grown := make([]sortRowRef, len(o.refs), newCap)
	copy(grown, o.refs)
	o.refs = grown
	return nil
}

func (o *sortOp) materializeAndSort(ctx context.Context) error {
	o.materialized = true
	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	var seq int64

	for {
		inChunk, err := o.child.Next(ctx)
		if err != nil {
			o.releaseStorage()
			return err
		}
		if inChunk == nil || inChunk.LogicalLen() == 0 {
			break
		}

		n := inChunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		if err := reconcileChunkTypes(
			inChunk,
			&o.colTypes,
			&o.colAllNull,
			func(col int, from, to eval.ColumnType) error {
				delta, mErr := migrateSortChunkColumn(o.dataChunks, col, from, to, o.mem)
				o.stats.AllocBytes += delta
				return mErr
			},
		); err != nil {
			o.releaseStorage()
			return err
		}

		matChunk, err := eval.NewChunk(o.colTypes, n, o.mem)
		if err != nil {
			o.releaseStorage()
			return err
		}
		if err := compactChunkWithWidening(inChunk, matChunk, o.colTypes); err != nil {
			matChunk.Close()
			o.releaseStorage()
			return err
		}
		o.stats.AllocBytes += matChunk.EstimatedBytes()

		kVecs, kAlloc, err := evalComputedSortKeyVectors(ctx, o.tmpl.keys, inChunk, o.mem, evalCtx)
		if err != nil {
			matChunk.Close()
			o.releaseStorage()
			return err
		}
		o.stats.AllocBytes += kAlloc

		batchIdx := int32(len(o.dataChunks))
		o.dataChunks = append(o.dataChunks, matChunk)
		o.keyVecs = append(o.keyVecs, kVecs)

		if err := o.reserveRefs(len(o.refs) + n); err != nil {
			o.releaseStorage()
			return err
		}
		for i := range n {
			o.refs = append(o.refs, sortRowRef{
				batchIdx: batchIdx,
				rowIdx:   int32(i),
				seq:      seq,
			})
			seq++
		}
	}

	o.childClosed = true
	_ = o.child.Close()

	if len(o.refs) == 0 {
		o.releaseStorage()
		return nil
	}

	var sortErr error
	slices.SortFunc(o.refs, func(a, b sortRowRef) int {
		if sortErr != nil {
			return 0
		}
		for i, k := range o.tmpl.keys {
			var vaVec, vbVec *eval.Vector
			if k.directColIdx >= 0 {
				vaVec = o.dataChunks[a.batchIdx].Cols[k.directColIdx]
				vbVec = o.dataChunks[b.batchIdx].Cols[k.directColIdx]
			} else {
				vaVec = o.keyVecs[a.batchIdx][i]
				vbVec = o.keyVecs[b.batchIdx][i]
			}
			c, err := eval.CompareVectorRows(vaVec, int(a.rowIdx), vbVec, int(b.rowIdx), valcmp.OrderOptions{
				Desc:        k.desc,
				NullsFirst:  false,
				LeftEnumID:  k.enumID,
				RightEnumID: k.enumID,
			})
			if err != nil {
				sortErr = err
				return 0
			}
			if c != 0 {
				return c
			}
		}
		return cmp.Compare(a.seq, b.seq)
	})
	if sortErr != nil {
		o.releaseStorage()
		return sortErr
	}

	// Keys are no longer needed once refs are sorted.
	o.releaseKeys()

	outCh, err := eval.NewChunk(o.colTypes, min(len(o.refs), eval.DefaultBatchSize), o.mem)
	if err != nil {
		o.releaseStorage()
		return err
	}
	o.outChunk = outCh
	o.stats.AllocBytes += outCh.EstimatedBytes()
	return nil
}

func (o *sortOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed {
		return nil, nil
	}
	if !o.materialized {
		if err := o.materializeAndSort(ctx); err != nil {
			return nil, err
		}
	}
	if o.emitPos >= len(o.refs) {
		o.releaseStorage()
		return nil, nil
	}

	o.outChunk.Reset()
	end := min(o.emitPos+eval.DefaultBatchSize, len(o.refs))
	for o.emitPos < end {
		ref := o.refs[o.emitPos]
		src := o.dataChunks[ref.batchIdx]
		prevBytes := o.outChunk.EstimatedBytes()
		for c := range o.outChunk.Cols {
			if err := src.Cols[c].CopyRowTo(int(ref.rowIdx), o.outChunk.Cols[c]); err != nil {
				o.releaseStorage()
				return nil, err
			}
		}
		o.outChunk.Len++
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		o.emitPos++
	}

	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *sortOp) Close() error {
	o.releaseStorage()
	o.closed = true
	if o.childClosed {
		return nil
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *sortOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *sortOp) Children() []Operator      { return []Operator{o.child} }
func (o *sortOp) Explain() ExplainNode {
	return o.buildExplain("Sort", o.tmpl.explainStr, []Operator{o.child})
}
func (o *sortOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *sortOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.childClosed = false
	return o.child.Rebind(params)
}

// ---------------------------------------------------------------------------
// TopN Operator (WorkMem-bounded O(N log K) max-heap)
// ---------------------------------------------------------------------------

type compiledTopN struct {
	input      compiledNode
	keys       []compiledSortKey
	offset     int64
	limit      int64
	kCap       int64
	inPRQLCols []ir.Column
	explainStr string
}

func compileTopNNode(n *plan.PhysicalTopN) (*compiledTopN, error) {
	if n.Input == nil {
		return nil, fmt.Errorf("%w: TopN missing input", ErrInvalidArgument)
	}
	if n.Offset < 0 || n.Limit < 0 || n.Offset > math.MaxInt64-n.Limit {
		return nil, fmt.Errorf("%w: invalid TopN offset=%d limit=%d", ErrInvalidArgument, n.Offset, n.Limit)
	}
	inNode, err := compilePhysicalNode(n.Input)
	if err != nil {
		return nil, err
	}
	keys, err := compileSortKeys(n.OrderBy, inNode)
	if err != nil {
		return nil, err
	}
	return &compiledTopN{
		input:      inNode,
		keys:       keys,
		offset:     n.Offset,
		limit:      n.Limit,
		kCap:       n.Offset + n.Limit,
		inPRQLCols: inNode.prqlSchema(),
		explainStr: n.Explain(),
	}, nil
}

func (c *compiledTopN) schema() []eval.ColumnType { return c.input.schema() }
func (c *compiledTopN) prqlSchema() []ir.Column   { return c.input.prqlSchema() }
func (c *compiledTopN) instantiate(env *execEnv, params eval.Params) (Operator, error) {
	child, err := c.input.instantiate(env, params)
	if err != nil {
		return nil, err
	}
	return &topNOp{
		opBase: newOpBase(env, c.input.schema(), params),
		tmpl:   c,
		child:  child,
	}, nil
}

type topNEntry struct {
	keys     []record.Value
	vals     []record.Value
	seq      int64
	memBytes int64
}

func valueHeapBytes(v record.Value) int64 {
	if v.IsNull() {
		return 0
	}
	switch v.Type() {
	case record.TypeText:
		return int64(len(v.Text()))
	case record.TypeBlob, record.TypeJSON:
		return int64(len(v.Bytes()))
	case record.TypeStruct:
		fields := v.StructFields()
		total := int64(len(fields)) * topNValueSlotBytes
		for _, f := range fields {
			total += valueHeapBytes(f)
		}
		return total
	default:
		return 0
	}
}

func entryMemoryBytes(keys, vals []record.Value) int64 {
	total := int64(topNEntryBaseBytes) + int64(len(keys)+len(vals))*topNValueSlotBytes
	for _, k := range keys {
		total += valueHeapBytes(k)
	}
	for _, v := range vals {
		total += valueHeapBytes(v)
	}
	return total
}

type topNOp struct {
	opBase
	tmpl           *compiledTopN
	child          Operator
	heap           []topNEntry
	memBatch       eval.MemoryBatcher
	evalSlots      []int
	evalKeyCount   int
	evalSlotsReady bool
	colTypes       []eval.ColumnType
	colAllNull     []bool
	outChunk       *eval.Chunk
	emitPos        int
	materialized   bool
	childClosed    bool
}

func (o *topNOp) ensureKeySlots() {
	if o.evalSlotsReady {
		return
	}
	o.evalSlotsReady = true
	o.evalSlots = make([]int, len(o.tmpl.keys))
	cnt := 0
	for i, k := range o.tmpl.keys {
		if k.directColIdx >= 0 {
			o.evalSlots[i] = -1
		} else {
			o.evalSlots[i] = cnt
			cnt++
		}
	}
	o.evalKeyCount = cnt
}

func (o *topNOp) entryKeyVal(e *topNEntry, keyIdx int) record.Value {
	k := o.tmpl.keys[keyIdx]
	if k.directColIdx >= 0 {
		return e.vals[k.directColIdx]
	}
	return e.keys[o.evalSlots[keyIdx]]
}

func (o *topNOp) Open(ctx context.Context) error {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	o.releaseStorage()
	o.startRun()
	o.memBatch.Init(o.mem)
	o.ensureKeySlots()
	o.emitPos = int(o.tmpl.offset)
	o.materialized = false
	o.childClosed = false
	if o.tmpl.limit == 0 || o.tmpl.kCap == 0 {
		o.childClosed = true
		o.materialized = true
		return nil
	}
	return o.child.Open(ctx)
}

func (o *topNOp) releaseHeap() {
	o.memBatch.ReleaseAll()
	o.heap = nil
}

func (o *topNOp) releaseStorage() {
	o.releaseHeap()
	if o.outChunk != nil {
		o.outChunk.Close()
		o.outChunk = nil
	}
	o.colTypes = nil
	o.colAllNull = nil
}

// compareEntries orders entries by sort keys ascending (with ties broken by seq ascending).
// In our max-heap, entry a is "worse" (closer to root) than b when compareEntries(a, b) > 0.
func (o *topNOp) compareEntries(a, b *topNEntry) (int, error) {
	for i, k := range o.tmpl.keys {
		c, err := valcmp.CompareOrder(o.entryKeyVal(a, i), o.entryKeyVal(b, i), valcmp.OrderOptions{
			Desc:        k.desc,
			NullsFirst:  false,
			LeftEnumID:  k.enumID,
			RightEnumID: k.enumID,
		})
		if err != nil {
			return 0, err
		}
		if c != 0 {
			return c, nil
		}
	}
	return cmp.Compare(a.seq, b.seq), nil
}

func (o *topNOp) siftUp(idx int) error {
	for idx > 0 {
		parent := (idx - 1) / 2
		c, err := o.compareEntries(&o.heap[idx], &o.heap[parent])
		if err != nil {
			return err
		}
		if c <= 0 {
			break
		}
		o.heap[idx], o.heap[parent] = o.heap[parent], o.heap[idx]
		idx = parent
	}
	return nil
}

func (o *topNOp) siftDown(idx int) error {
	n := len(o.heap)
	for {
		left := 2*idx + 1
		if left >= n {
			break
		}
		largest := left
		if right := left + 1; right < n {
			c, err := o.compareEntries(&o.heap[right], &o.heap[left])
			if err != nil {
				return err
			}
			if c > 0 {
				largest = right
			}
		}
		c, err := o.compareEntries(&o.heap[largest], &o.heap[idx])
		if err != nil {
			return err
		}
		if c <= 0 {
			break
		}
		o.heap[idx], o.heap[largest] = o.heap[largest], o.heap[idx]
		idx = largest
	}
	return nil
}

func (o *topNOp) populateRowEntryInto(
	dst *topNEntry,
	inChunk *eval.Chunk,
	physRow int,
	kVecs []*eval.Vector,
	logicalRow int,
	seq int64,
) {
	numCols := len(inChunk.Cols)
	if cap(dst.vals) >= numCols {
		dst.vals = dst.vals[:numCols]
	} else {
		dst.vals = make([]record.Value, numCols)
	}
	for i, col := range inChunk.Cols {
		v := col.GetValue(physRow).Clone()
		if i < len(o.colTypes) && o.colTypes[i].Type == record.TypeFloat && !v.IsNull() && v.Type() == record.TypeInt {
			v = record.FloatValue(float64(v.Int64()))
		}
		dst.vals[i] = v
	}

	if o.evalKeyCount > 0 {
		if cap(dst.keys) >= o.evalKeyCount {
			dst.keys = dst.keys[:o.evalKeyCount]
		} else {
			dst.keys = make([]record.Value, o.evalKeyCount)
		}
		for i, k := range o.tmpl.keys {
			if k.directColIdx < 0 {
				dst.keys[o.evalSlots[i]] = kVecs[i].GetValue(logicalRow).Clone()
			}
		}
	} else {
		dst.keys = dst.keys[:0]
	}

	dst.seq = seq
	dst.memBytes = entryMemoryBytes(dst.keys, dst.vals)
}

func (o *topNOp) considerRow(
	inChunk *eval.Chunk,
	physRow int,
	kVecs []*eval.Vector,
	logicalRow int,
	seq int64,
) error {
	if int64(len(o.heap)) < o.tmpl.kCap {
		var entry topNEntry
		o.populateRowEntryInto(&entry, inChunk, physRow, kVecs, logicalRow, seq)
		if err := o.memBatch.Reserve(entry.memBytes); err != nil {
			return err
		}
		o.stats.AllocBytes += entry.memBytes
		o.heap = append(o.heap, entry)
		return o.siftUp(len(o.heap) - 1)
	}

	c := 0
	for i, k := range o.tmpl.keys {
		var kv *eval.Vector
		var kRow int
		if k.directColIdx >= 0 {
			kv = inChunk.Cols[k.directColIdx]
			kRow = physRow
		} else {
			kv = kVecs[i]
			kRow = logicalRow
		}
		var err error
		c, err = eval.CompareVectorRowToValue(kv, kRow, o.entryKeyVal(&o.heap[0], i), valcmp.OrderOptions{
			Desc:        k.desc,
			NullsFirst:  false,
			LeftEnumID:  k.enumID,
			RightEnumID: k.enumID,
		})
		if err != nil {
			return err
		}
		if c != 0 {
			break
		}
	}
	// Because seq is strictly increasing, ties (c == 0) cannot beat heap[0].seq.
	if c >= 0 {
		return nil
	}

	oldBytes := o.heap[0].memBytes
	o.populateRowEntryInto(&o.heap[0], inChunk, physRow, kVecs, logicalRow, seq)
	newBytes := o.heap[0].memBytes
	if err := o.memBatch.Reallocate(oldBytes, newBytes); err != nil {
		return err
	}
	if newBytes > oldBytes {
		o.stats.AllocBytes += newBytes - oldBytes
	}
	return o.siftDown(0)
}

func (o *topNOp) materializeTopN(ctx context.Context) error {
	o.materialized = true
	o.ensureKeySlots()
	evalCtx := o.evalContext(o.tmpl.inPRQLCols)
	var seq int64

	for {
		inChunk, err := o.child.Next(ctx)
		if err != nil {
			o.releaseStorage()
			return err
		}
		if inChunk == nil || inChunk.LogicalLen() == 0 {
			break
		}

		n := inChunk.LogicalLen()
		o.stats.RowsIn += int64(n)

		if err := reconcileChunkTypes(
			inChunk,
			&o.colTypes,
			&o.colAllNull,
			func(col int, from, to eval.ColumnType) error {
				if from.Type == record.TypeInt && to.Type == record.TypeFloat {
					for idx := range o.heap {
						v := o.heap[idx].vals[col]
						if !v.IsNull() && v.Type() == record.TypeInt {
							o.heap[idx].vals[col] = record.FloatValue(float64(v.Int64()))
						}
					}
				}
				return nil
			},
		); err != nil {
			o.releaseStorage()
			return err
		}

		kVecs, kAlloc, err := evalComputedSortKeyVectors(ctx, o.tmpl.keys, inChunk, o.mem, evalCtx)
		if err != nil {
			o.releaseStorage()
			return err
		}
		o.stats.AllocBytes += kAlloc

		for i := range n {
			phys := inChunk.RowIndex(i)
			if err := o.considerRow(inChunk, phys, kVecs, i, seq); err != nil {
				closeSortKeyVectors(kVecs)
				o.releaseStorage()
				return err
			}
			seq++
		}
		closeSortKeyVectors(kVecs)
	}
	o.memBatch.FlushUnused()

	o.childClosed = true
	_ = o.child.Close()

	if int64(len(o.heap)) <= o.tmpl.offset {
		o.releaseStorage()
		return nil
	}

	var sortErr error
	slices.SortFunc(o.heap, func(a, b topNEntry) int {
		if sortErr != nil {
			return 0
		}
		c, err := o.compareEntries(&a, &b)
		if err != nil {
			sortErr = err
			return 0
		}
		return c
	})
	if sortErr != nil {
		o.releaseStorage()
		return sortErr
	}

	rem := len(o.heap) - int(o.tmpl.offset)
	outCh, err := eval.NewChunk(o.colTypes, min(rem, eval.DefaultBatchSize), o.mem)
	if err != nil {
		o.releaseStorage()
		return err
	}
	o.outChunk = outCh
	o.stats.AllocBytes += outCh.EstimatedBytes()
	return nil
}

func (o *topNOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if o.env != nil && o.env.collectStats {
		start := time.Now()
		defer func() { o.stats.Duration += time.Since(start) }()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.closed {
		return nil, nil
	}
	if !o.materialized {
		if err := o.materializeTopN(ctx); err != nil {
			return nil, err
		}
	}
	if o.emitPos >= len(o.heap) {
		o.releaseStorage()
		return nil, nil
	}

	o.outChunk.Reset()
	end := min(o.emitPos+eval.DefaultBatchSize, len(o.heap))
	for o.emitPos < end {
		prevBytes := o.outChunk.EstimatedBytes()
		if err := o.outChunk.AppendRow(o.heap[o.emitPos].vals); err != nil {
			o.releaseStorage()
			return nil, err
		}
		if curBytes := o.outChunk.EstimatedBytes(); curBytes > prevBytes {
			o.stats.AllocBytes += curBytes - prevBytes
		}
		o.emitPos++
	}

	o.stats.RowsOut += int64(o.outChunk.LogicalLen())
	o.stats.ChunksOut++
	return o.outChunk, nil
}

func (o *topNOp) Close() error {
	o.releaseStorage()
	o.closed = true
	if o.childClosed {
		return nil
	}
	o.childClosed = true
	return o.child.Close()
}

func (o *topNOp) Schema() []eval.ColumnType { return cloneColumnTypes(o.outSchema) }
func (o *topNOp) Children() []Operator      { return []Operator{o.child} }
func (o *topNOp) Explain() ExplainNode {
	return o.buildExplain("TopN", o.tmpl.explainStr, []Operator{o.child})
}
func (o *topNOp) Stats() OperatorStats { return o.snapshotStats() }
func (o *topNOp) Rebind(params eval.Params) error {
	o.releaseStorage()
	o.params = slices.Clone(params)
	o.childClosed = false
	return o.child.Rebind(params)
}
