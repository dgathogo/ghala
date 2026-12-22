package exec

import (
	"context"
	"fmt"
	"slices"
	"time"
	"unsafe"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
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

// Schema returns a copy of the operator's output column schema.
func (b *opBase) Schema() []eval.ColumnType { return cloneColumnTypes(b.outSchema) }

// Stats returns the execution statistics snapshot for the operator.
func (b *opBase) Stats() OperatorStats { return b.snapshotStats() }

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
	out := eval.ColumnTypesFromPRQL(prqlCols, nil)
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

func detoastValueBudgeted(
	ctx context.Context,
	r pager.PageReader,
	mem *eval.MemoryAccount,
	col record.ColumnSpec,
	val record.Value,
	maxValBytes uint32,
) (record.Value, int64, error) {
	if !val.IsToast() {
		return val, 0, nil
	}
	ptr := val.Toast()
	if err := record.ValidateToastPointer(ptr); err != nil {
		return record.Value{}, 0, err
	}
	effMax := maxValBytes
	if effMax == 0 {
		effMax = record.DefaultMaxValueBytes
	}
	if ptr.TotalByteLen > effMax {
		return record.Value{}, 0, fmt.Errorf("%w: TOAST value %d exceeds limit %d",
			record.ErrValueTooLarge, ptr.TotalByteLen, effMax)
	}
	if col.Type == record.TypeStruct && ptr.TotalByteLen > uint32(record.MaxStructBytes) {
		return record.Value{}, 0, fmt.Errorf("%w: TOAST struct %d exceeds limit %d",
			record.ErrStructTooLarge, ptr.TotalByteLen, record.MaxStructBytes)
	}
	est := int64(ptr.TotalByteLen)
	var reserved int64
	if mem != nil && est > 0 {
		if err := mem.Reserve(est); err != nil {
			return record.Value{}, 0, err
		}
		reserved = est
	}
	resolved, err := record.DetoastValue(ctx, r, col, val, maxValBytes)
	if err != nil {
		if mem != nil && reserved > 0 {
			mem.Release(reserved)
		}
		return record.Value{}, 0, err
	}
	return resolved, reserved, nil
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
	mem *eval.MemoryAccount,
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
		var reservedToast int64
		defer func() {
			if mem != nil && reservedToast > 0 {
				mem.Release(reservedToast)
			}
		}()
		for i, colIdx := range recColIdxs {
			if !vals[i].IsToast() {
				continue
			}
			resolved, res, err := detoastValueBudgeted(
				ctx, r, mem, recSchema.Column(colIdx), vals[i], maxValBytes,
			)
			if err != nil {
				return vals, err
			}
			reservedToast += res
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
		outSchema:  eval.ColumnTypesFromPRQL(n.Columns, nil),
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

func (o *emptyOp) Children() []Operator { return nil }
func (o *emptyOp) Explain() ExplainNode { return o.buildExplain("Empty", o.explainStr, nil) }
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
		outSchema:  eval.ColumnTypesFromPRQL(n.Columns, nil),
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

func (o *valuesOp) Children() []Operator { return nil }
func (o *valuesOp) Explain() ExplainNode { return o.buildExplain("Values", o.tmpl.explainStr, nil) }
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
		outSchema:     eval.ColumnTypesFromPRQL(n.Columns, nil),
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

func (o *virtualScanOp) Children() []Operator { return nil }
func (o *virtualScanOp) Explain() ExplainNode {
	return o.buildExplain("VirtualScan", o.tmpl.explainStr, nil)
}

func (o *virtualScanOp) Rebind(params eval.Params) error {
	err := o.Close()
	o.params = slices.Clone(params)
	return err
}
