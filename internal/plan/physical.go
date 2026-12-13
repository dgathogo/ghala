package plan

import (
	"fmt"
	"math"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

// RowKeyColumn is the synthetic ProjectedCols sentinel requesting the clustered int64 RowKey.
const RowKeyColumn uint16 = math.MaxUint16

// ConstantFolder evaluates pure deterministic scalar expressions at plan time.
type ConstantFolder interface {
	FoldConst(expr prql.Expr) (record.Value, bool, error)
}

// TableStats holds lightweight physical size estimates for a base table.
type TableStats struct {
	RowCount  int64
	LeafPages int64
	Depth     int
}

// TableStatsProvider returns lightweight size estimates for a base table when available.
type TableStatsProvider func(tbl *catalog.TableDef) (TableStats, bool)

// OptimizeOptions configures query planning and constant folding.
type OptimizeOptions struct {
	Catalog       *catalog.Catalog
	Folder        ConstantFolder
	IncludeRowKey bool
	Stats         TableStatsProvider
}

// PhysicalPlan is the optimized executable physical plan and output metadata.
type PhysicalPlan struct {
	Root      PhysicalNode
	Schema    []prql.Column
	IsExplain bool
	IsAnalyze bool
}

// Explain formats the physical plan tree deterministically for inspection and EXPLAIN.
func (p *PhysicalPlan) Explain() string {
	if p == nil || p.Root == nil {
		return "<nil>"
	}
	var b strings.Builder
	writeExplainTree(&b, p.Root, 0)
	return strings.TrimSuffix(b.String(), "\n")
}

// String returns Explain().
func (p *PhysicalPlan) String() string {
	return p.Explain()
}

// PhysicalNode is an operator node in the executable physical query plan.
type PhysicalNode interface {
	Schema() []prql.Column
	Children() []PhysicalNode
	Explain() string
	physicalNode()
}

// BoundEndpoint describes one side (lower or upper) of a B+Tree scan range.
// When Expr is non-nil, the bound is parameterized and evaluated on Rebind.
type BoundEndpoint struct {
	Value     record.Value
	Expr      prql.Expr
	Inclusive bool
	IsSet     bool
}

// ColumnRange represents a narrowed [Lower, Upper] range on a single key column.
type ColumnRange struct {
	ColumnName string
	ColumnIdx  int
	Type       record.Type
	Lower      BoundEndpoint
	Upper      BoundEndpoint
	IsExact    bool
}

// PhysicalTableScan scans a clustered table B+Tree with optional RowKey bounds and column pruning.
type PhysicalTableScan struct {
	Table         *catalog.TableDef
	Alias         string
	Columns       []prql.Column
	ProjectedCols []uint16
	RowKeyRange   *ColumnRange
	Reverse       bool
	LimitHint     int64
	BatchSizeHint int
}

func (n *PhysicalTableScan) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalTableScan) Children() []PhysicalNode { return nil }
func (*PhysicalTableScan) physicalNode()              {}
func (n *PhysicalTableScan) Explain() string {
	var b strings.Builder
	fmt.Fprintf(&b, "TableScan(%s, cols=[%s]", tableNameOrEmpty(n.Table), joinColNames(n.Columns))
	if n.RowKeyRange != nil {
		fmt.Fprintf(&b, ", pk=%s", formatColumnRange(*n.RowKeyRange))
	}
	if n.Reverse {
		b.WriteString(", dir=desc")
	}
	b.WriteByte(')')
	return b.String()
}

// PhysicalIndexScan scans a secondary or PK-backing B+Tree index with prefix bounds.
type PhysicalIndexScan struct {
	Table         *catalog.TableDef
	Index         *catalog.IndexDef
	Alias         string
	Columns       []prql.Column
	ProjectedCols []uint16
	KeyBounds     []ColumnRange
	Reverse       bool
	Unordered     bool
	IndexOnly     bool
	LimitHint     int64
	BatchSizeHint int
}

func (n *PhysicalIndexScan) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalIndexScan) Children() []PhysicalNode { return nil }
func (*PhysicalIndexScan) physicalNode()              {}
func (n *PhysicalIndexScan) Explain() string {
	var b strings.Builder
	scanKind := "IndexScan"
	if n.IndexOnly {
		scanKind = "IndexOnlyScan"
	}
	fmt.Fprintf(
		&b,
		"%s(%s via %s, cols=[%s]",
		scanKind,
		tableNameOrEmpty(n.Table),
		indexNameOrEmpty(n.Index),
		joinColNames(n.Columns),
	)
	if len(n.KeyBounds) > 0 {
		parts := make([]string, len(n.KeyBounds))
		for i, kb := range n.KeyBounds {
			parts[i] = formatColumnRange(kb)
		}
		fmt.Fprintf(&b, ", bounds=[%s]", strings.Join(parts, ", "))
	}
	if n.Reverse {
		b.WriteString(", dir=desc")
	}
	b.WriteByte(')')
	return b.String()
}

// PhysicalIndexUnion executes disjunctive PK or secondary index branch scans
// sequentially, deduplicates and sorts RowKeys, and streams base table rows.
type PhysicalIndexUnion struct {
	Table         *catalog.TableDef
	Alias         string
	Branches      []PhysicalNode
	Columns       []prql.Column
	ProjectedCols []uint16
}

func (n *PhysicalIndexUnion) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalIndexUnion) Children() []PhysicalNode { return n.Branches }
func (*PhysicalIndexUnion) physicalNode()              {}
func (n *PhysicalIndexUnion) Explain() string {
	return fmt.Sprintf("IndexUnion(%s, cols=[%s])", tableNameOrEmpty(n.Table), joinColNames(n.Columns))
}

// PhysicalVirtualScan scans an information_schema.* virtual table with column pruning.
type PhysicalVirtualScan struct {
	VirtualTable  *catalog.VirtualTableDef
	Alias         string
	Columns       []prql.Column
	ProjectedCols []uint16
}

func (n *PhysicalVirtualScan) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalVirtualScan) Children() []PhysicalNode { return nil }
func (*PhysicalVirtualScan) physicalNode()              {}
func (n *PhysicalVirtualScan) Explain() string {
	name := ""
	if n.VirtualTable != nil {
		name = n.VirtualTable.Name
	}
	return fmt.Sprintf("VirtualScan(%s, cols=[%s])", name, joinColNames(n.Columns))
}

// PhysicalValues emits rows from an inline relation literal.
type PhysicalValues struct {
	Columns       []prql.Column
	Rows          [][]prql.Expr
	ProjectedCols []uint16
}

func (n *PhysicalValues) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalValues) Children() []PhysicalNode { return nil }
func (*PhysicalValues) physicalNode()              {}
func (n *PhysicalValues) Explain() string {
	return fmt.Sprintf("Values(rows=%d)", len(n.Rows))
}

// PhysicalFilter filters rows from Input using residual Predicate.
type PhysicalFilter struct {
	Input     PhysicalNode
	Predicate prql.Expr
}

func (n *PhysicalFilter) Schema() []prql.Column    { return n.Input.Schema() }
func (n *PhysicalFilter) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalFilter) physicalNode()              {}
func (n *PhysicalFilter) Explain() string {
	return fmt.Sprintf("Filter(%s)", formatExprSafe(n.Predicate))
}

// PhysicalProject evaluates Exprs over Input to produce Columns.
type PhysicalProject struct {
	Input   PhysicalNode
	Columns []prql.Column
	Exprs   []prql.Expr
	Names   []string
}

func (n *PhysicalProject) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalProject) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalProject) physicalNode()              {}
func (n *PhysicalProject) Explain() string {
	return fmt.Sprintf("Project(cols=[%s])", joinColNames(n.Columns))
}

// PhysicalSort sorts Input rows by OrderBy.
type PhysicalSort struct {
	Input   PhysicalNode
	OrderBy []prql.SortField
}

func (n *PhysicalSort) Schema() []prql.Column    { return n.Input.Schema() }
func (n *PhysicalSort) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalSort) physicalNode()              {}
func (n *PhysicalSort) Explain() string {
	return fmt.Sprintf("Sort(%s)", formatSortFields(n.OrderBy))
}

// PhysicalTopN maintains a bounded heap of Offset+Limit rows ordered by OrderBy.
type PhysicalTopN struct {
	Input   PhysicalNode
	OrderBy []prql.SortField
	Offset  int64
	Limit   int64
}

func (n *PhysicalTopN) Schema() []prql.Column    { return n.Input.Schema() }
func (n *PhysicalTopN) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalTopN) physicalNode()              {}
func (n *PhysicalTopN) Explain() string {
	return fmt.Sprintf("TopN(offset=%d, limit=%d, %s)", n.Offset, n.Limit, formatSortFields(n.OrderBy))
}

// PhysicalLimit slices Input rows by Offset and optional Limit (or runtime bound expressions).
type PhysicalLimit struct {
	Input     PhysicalNode
	Offset    int64
	Limit     int64
	HasLimit  bool
	StartExpr prql.Expr
	EndExpr   prql.Expr
}

func (n *PhysicalLimit) Schema() []prql.Column    { return n.Input.Schema() }
func (n *PhysicalLimit) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalLimit) physicalNode()              {}
func (n *PhysicalLimit) Explain() string {
	return fmt.Sprintf("Limit(offset=%d, limit=%d, hasLimit=%v)", n.Offset, n.Limit, n.HasLimit)
}

// PhysicalEmpty emits zero rows with Columns schema.
type PhysicalEmpty struct {
	Columns []prql.Column
}

func (n *PhysicalEmpty) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalEmpty) Children() []PhysicalNode { return nil }
func (*PhysicalEmpty) physicalNode()              {}
func (n *PhysicalEmpty) Explain() string {
	return fmt.Sprintf("Empty(cols=[%s])", joinColNames(n.Columns))
}

// JoinKeyPair represents one equijoin equality predicate LeftExpr == RightExpr.
type JoinKeyPair struct {
	LeftExpr    prql.Expr
	RightExpr   prql.Expr
	LeftEnumID  int
	RightEnumID int
}

// PhysicalHashJoin executes a WorkMem-bounded vectorized hash join.
type PhysicalHashJoin struct {
	Left      PhysicalNode
	Right     PhysicalNode
	Side      string
	EquiKeys  []JoinKeyPair
	Residual  prql.Expr
	BuildLeft bool
	Columns   []prql.Column
}

func (n *PhysicalHashJoin) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalHashJoin) Children() []PhysicalNode { return []PhysicalNode{n.Left, n.Right} }
func (*PhysicalHashJoin) physicalNode()              {}
func (n *PhysicalHashJoin) Explain() string {
	buildSide := "right"
	if n.BuildLeft {
		buildSide = "left"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "HashJoin(side=%s, keys=[%s], build=%s", n.Side, formatJoinKeys(n.EquiKeys), buildSide)
	if n.Residual != nil {
		fmt.Fprintf(&b, ", residual=%s", formatExprSafe(n.Residual))
	}
	b.WriteByte(')')
	return b.String()
}

// PhysicalIndexNestedLoopJoin probes Right via PK or IndexDef lookup for each Left row.
type PhysicalIndexNestedLoopJoin struct {
	Left        PhysicalNode
	Right       PhysicalNode
	Side        string
	LookupKeys  []prql.Expr
	ParamOffset int
	RightIndex  *catalog.IndexDef
	Residual    prql.Expr
	Columns     []prql.Column
}

func (n *PhysicalIndexNestedLoopJoin) Schema() []prql.Column { return n.Columns }
func (n *PhysicalIndexNestedLoopJoin) Children() []PhysicalNode {
	return []PhysicalNode{n.Left, n.Right}
}
func (*PhysicalIndexNestedLoopJoin) physicalNode() {}
func (n *PhysicalIndexNestedLoopJoin) Explain() string {
	idxName := "pk"
	if n.RightIndex != nil {
		idxName = n.RightIndex.Name
	}
	lkParts := make([]string, len(n.LookupKeys))
	for i, k := range n.LookupKeys {
		lkParts[i] = formatExprSafe(k)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "IndexNestedLoopJoin(side=%s, index=%s, lookup=[%s]", n.Side, idxName, strings.Join(lkParts, ", "))
	if n.Residual != nil {
		fmt.Fprintf(&b, ", residual=%s", formatExprSafe(n.Residual))
	}
	b.WriteByte(')')
	return b.String()
}

// PhysicalNestedLoopJoin executes a WorkMem-bounded nested loop join.
type PhysicalNestedLoopJoin struct {
	Left     PhysicalNode
	Right    PhysicalNode
	Side     string
	Residual prql.Expr
	Columns  []prql.Column
}

func (n *PhysicalNestedLoopJoin) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalNestedLoopJoin) Children() []PhysicalNode { return []PhysicalNode{n.Left, n.Right} }
func (*PhysicalNestedLoopJoin) physicalNode()              {}
func (n *PhysicalNestedLoopJoin) Explain() string {
	if n.Residual == nil {
		return fmt.Sprintf("NestedLoopJoin(side=%s)", n.Side)
	}
	return fmt.Sprintf("NestedLoopJoin(side=%s, cond=%s)", n.Side, formatExprSafe(n.Residual))
}

// PhysicalSimpleAggregate executes ungrouped scalar aggregation over Input,
// always emitting exactly 1 row even when Input yields 0 rows.
type PhysicalSimpleAggregate struct {
	Input      PhysicalNode
	Aggs       []AggregateCall
	PostExprs  []prql.Expr
	OutputCols []prql.Column
}

func (n *PhysicalSimpleAggregate) Schema() []prql.Column    { return n.OutputCols }
func (n *PhysicalSimpleAggregate) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalSimpleAggregate) physicalNode()              {}
func (n *PhysicalSimpleAggregate) Explain() string {
	return fmt.Sprintf("SimpleAggregate(aggs=[%s], cols=[%s])", formatAggCalls(n.Aggs), joinColNames(n.OutputCols))
}

// PhysicalHashAggregate executes WorkMem-bounded grouped hash aggregation over Input.
type PhysicalHashAggregate struct {
	Input      PhysicalNode
	GroupKeys  []prql.Assignment
	Aggs       []AggregateCall
	PostExprs  []prql.Expr
	OutputCols []prql.Column
}

func (n *PhysicalHashAggregate) Schema() []prql.Column    { return n.OutputCols }
func (n *PhysicalHashAggregate) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalHashAggregate) physicalNode()              {}
func (n *PhysicalHashAggregate) Explain() string {
	return fmt.Sprintf(
		"HashAggregate(keys=[%s], aggs=[%s], cols=[%s])",
		formatGroupKeys(n.GroupKeys),
		formatAggCalls(n.Aggs),
		joinColNames(n.OutputCols),
	)
}

// PhysicalWindow executes WorkMem-bounded partitioned/framed window computations over Input.
type PhysicalWindow struct {
	Input         PhysicalNode
	PartitionKeys []prql.Assignment
	OrderBy       []prql.SortField
	Frame         *prql.WindowFrame
	Calls         []WindowCall
	Outputs       []WindowOutput
	OutputCols    []prql.Column
}

func (n *PhysicalWindow) Schema() []prql.Column    { return n.OutputCols }
func (n *PhysicalWindow) Children() []PhysicalNode { return []PhysicalNode{n.Input} }
func (*PhysicalWindow) physicalNode()              {}
func (n *PhysicalWindow) Explain() string {
	var parts []string
	if len(n.PartitionKeys) > 0 {
		parts = append(parts, fmt.Sprintf("part=[%s]", formatGroupKeys(n.PartitionKeys)))
	}
	if len(n.OrderBy) > 0 {
		parts = append(parts, fmt.Sprintf("order=[%s]", formatSortFields(n.OrderBy)))
	}
	if n.Frame != nil {
		parts = append(parts, "frame="+formatWindowFrame(n.Frame))
	}
	parts = append(parts, fmt.Sprintf("calls=[%s]", formatWindowCalls(n.Calls)))
	parts = append(parts, fmt.Sprintf("cols=[%s]", joinColNames(n.OutputCols)))
	return fmt.Sprintf("Window(%s)", strings.Join(parts, ", "))
}

// PhysicalSetOp executes append (streaming UNION ALL), remove (WorkMem EXCEPT ALL),
// or intersect (WorkMem INTERSECT ALL) over Left and Right.
type PhysicalSetOp struct {
	Kind     string
	ByName   bool
	Left     PhysicalNode
	Right    PhysicalNode
	LeftMap  []int
	RightMap []int
	Columns  []prql.Column
}

func (n *PhysicalSetOp) Schema() []prql.Column    { return n.Columns }
func (n *PhysicalSetOp) Children() []PhysicalNode { return []PhysicalNode{n.Left, n.Right} }
func (*PhysicalSetOp) physicalNode()              {}
func (n *PhysicalSetOp) Explain() string {
	name := "SetOp"
	switch n.Kind {
	case "append":
		name = "Append"
	case "remove":
		name = "Remove"
	case "intersect":
		name = "Intersect"
	}
	if n.ByName {
		return fmt.Sprintf("%s(by=name, cols=[%s])", name, joinColNames(n.Columns))
	}
	return fmt.Sprintf("%s(cols=[%s])", name, joinColNames(n.Columns))
}

func formatWindowFrame(f *prql.WindowFrame) string {
	if f == nil {
		return ""
	}
	kind := "rows"
	if f.Kind == prql.FrameRange {
		kind = "range"
	}
	startStr := ""
	if f.Start != nil {
		startStr = fmt.Sprintf("%g", *f.Start)
	}
	endStr := ""
	if f.End != nil {
		endStr = fmt.Sprintf("%g", *f.End)
	}
	return fmt.Sprintf("%s:%s..%s", kind, startStr, endStr)
}

func formatWindowCalls(calls []WindowCall) string {
	if len(calls) == 0 {
		return ""
	}
	parts := make([]string, len(calls))
	for i, c := range calls {
		fn := strings.TrimPrefix(c.Func, "std.")
		if len(c.Args) == 0 {
			parts[i] = fn + "()"
			continue
		}
		argParts := make([]string, len(c.Args))
		for j, a := range c.Args {
			argParts[j] = formatExprSafe(a.Value)
		}
		parts[i] = fmt.Sprintf("%s(%s)", fn, strings.Join(argParts, ", "))
	}
	return strings.Join(parts, ", ")
}

func formatGroupKeys(keys []prql.Assignment) string {
	if len(keys) == 0 {
		return ""
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = formatExprSafe(k.Value)
	}
	return strings.Join(parts, ", ")
}

func formatAggCalls(aggs []AggregateCall) string {
	if len(aggs) == 0 {
		return ""
	}
	parts := make([]string, len(aggs))
	for i, a := range aggs {
		fn := strings.TrimPrefix(a.Func, "std.")
		if len(a.Args) == 0 {
			parts[i] = fn + "()"
			continue
		}
		argParts := make([]string, len(a.Args))
		for j, arg := range a.Args {
			argParts[j] = formatExprSafe(arg.Value)
		}
		parts[i] = fmt.Sprintf("%s(%s)", fn, strings.Join(argParts, ", "))
	}
	return strings.Join(parts, ", ")
}

func formatJoinKeys(keys []JoinKeyPair) string {
	if len(keys) == 0 {
		return ""
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = formatExprSafe(k.LeftExpr) + " == " + formatExprSafe(k.RightExpr)
	}
	return strings.Join(parts, ", ")
}

func writeExplainTree(b *strings.Builder, node PhysicalNode, depth int) {
	for range depth {
		b.WriteString("  ")
	}
	b.WriteString(node.Explain())
	b.WriteByte('\n')
	for _, ch := range node.Children() {
		if ch != nil {
			writeExplainTree(b, ch, depth+1)
		}
	}
}

func tableNameOrEmpty(t *catalog.TableDef) string {
	if t == nil {
		return ""
	}
	return t.Name
}

func indexNameOrEmpty(idx *catalog.IndexDef) string {
	if idx == nil {
		return ""
	}
	return idx.Name
}

func joinColNames(cols []prql.Column) string {
	if len(cols) == 0 {
		return ""
	}
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	return strings.Join(names, ", ")
}

func formatExprSafe(e prql.Expr) string {
	if e == nil {
		return "<nil>"
	}
	s, err := prql.FormatExpr(e)
	if err != nil {
		return fmt.Sprintf("%T", e)
	}
	return s
}

func formatSortFields(fields []prql.SortField) string {
	parts := make([]string, len(fields))
	for i, f := range fields {
		dir := "ASC"
		if f.Desc {
			dir = "DESC"
		}
		parts[i] = formatExprSafe(f.Expr) + " " + dir
	}
	return strings.Join(parts, ", ")
}

func formatColumnRange(cr ColumnRange) string {
	if cr.IsExact {
		return fmt.Sprintf("%s=%s", cr.ColumnName, formatBoundEndpoint(cr.Lower))
	}
	lo := "(-inf"
	if cr.Lower.IsSet {
		br := "("
		if cr.Lower.Inclusive {
			br = "["
		}
		lo = br + formatBoundEndpoint(cr.Lower)
	}
	hi := "+inf)"
	if cr.Upper.IsSet {
		br := ")"
		if cr.Upper.Inclusive {
			br = "]"
		}
		hi = formatBoundEndpoint(cr.Upper) + br
	}
	return fmt.Sprintf("%s:%s,%s", cr.ColumnName, lo, hi)
}

func formatBoundEndpoint(ep BoundEndpoint) string {
	if ep.Expr != nil {
		return formatExprSafe(ep.Expr)
	}
	return formatIntBoundDebug(ep.Value)
}
