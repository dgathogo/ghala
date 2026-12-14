package plan

import (
	"slices"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql/ir"
)

// LogicalNode is a relational algebra node in the unoptimized or optimized logical plan.
type LogicalNode interface {
	Schema() []ir.Column
	Children() []LogicalNode
	logicalNode()
}

// LogicalScan reads rows from a persistent base table.
type LogicalScan struct {
	Table         *catalog.TableDef
	Alias         string
	Columns       []ir.Column
	ProjectedCols []uint16
}

func (n *LogicalScan) Schema() []ir.Column     { return n.Columns }
func (n *LogicalScan) Children() []LogicalNode { return nil }
func (*LogicalScan) logicalNode()              {}

// LogicalVirtualScan reads rows from an information_schema.* virtual table.
type LogicalVirtualScan struct {
	VirtualTable  *catalog.VirtualTableDef
	Alias         string
	Columns       []ir.Column
	ProjectedCols []uint16
}

func (n *LogicalVirtualScan) Schema() []ir.Column     { return n.Columns }
func (n *LogicalVirtualScan) Children() []LogicalNode { return nil }
func (*LogicalVirtualScan) logicalNode()              {}

// LogicalValues produces rows from an inline relation literal.
type LogicalValues struct {
	Columns       []ir.Column
	Rows          [][]ir.Expr
	ProjectedCols []uint16
}

func (n *LogicalValues) Schema() []ir.Column     { return n.Columns }
func (n *LogicalValues) Children() []LogicalNode { return nil }
func (*LogicalValues) logicalNode()              {}

// LogicalFilter keeps rows matching Predicate.
type LogicalFilter struct {
	Input     LogicalNode
	Predicate ir.Expr
}

func (n *LogicalFilter) Schema() []ir.Column     { return n.Input.Schema() }
func (n *LogicalFilter) Children() []LogicalNode { return []LogicalNode{n.Input} }
func (*LogicalFilter) logicalNode()              {}

// LogicalProject evaluates Exprs to produce a new schema.
type LogicalProject struct {
	Input   LogicalNode
	Columns []ir.Column
	Exprs   []ir.Expr
	Names   []string
}

func (n *LogicalProject) Schema() []ir.Column     { return n.Columns }
func (n *LogicalProject) Children() []LogicalNode { return []LogicalNode{n.Input} }
func (*LogicalProject) logicalNode()              {}

// LogicalSort orders input rows by OrderBy.
type LogicalSort struct {
	Input   LogicalNode
	OrderBy []ir.SortField
}

func (n *LogicalSort) Schema() []ir.Column     { return n.Input.Schema() }
func (n *LogicalSort) Children() []LogicalNode { return []LogicalNode{n.Input} }
func (*LogicalSort) logicalNode()              {}

// LogicalLimit restricts output rows by Offset and optional Limit (or runtime bound expressions).
type LogicalLimit struct {
	Input     LogicalNode
	Offset    int64
	Limit     int64
	HasLimit  bool
	StartExpr ir.Expr
	EndExpr   ir.Expr
}

func (n *LogicalLimit) Schema() []ir.Column     { return n.Input.Schema() }
func (n *LogicalLimit) Children() []LogicalNode { return []LogicalNode{n.Input} }
func (*LogicalLimit) logicalNode()              {}

// LogicalEmpty represents a relation statically proven to produce zero rows.
type LogicalEmpty struct {
	Columns []ir.Column
}

func (n *LogicalEmpty) Schema() []ir.Column     { return n.Columns }
func (n *LogicalEmpty) Children() []LogicalNode { return nil }
func (*LogicalEmpty) logicalNode()              {}

// LogicalJoin combines Left and Right relations under Side and optional On predicate.
type LogicalJoin struct {
	Left      LogicalNode
	Right     LogicalNode
	Side      string
	On        ir.Expr
	Columns   []ir.Column
	RightCols []ir.Column
}

func (n *LogicalJoin) Schema() []ir.Column     { return n.Columns }
func (n *LogicalJoin) Children() []LogicalNode { return []LogicalNode{n.Left, n.Right} }
func (*LogicalJoin) logicalNode()              {}

// AggregateCall describes one aggregate function invocation inside LogicalAggregate
// or physical aggregate nodes.
type AggregateCall struct {
	Name     string
	Segments []string
	Func     string
	Args     []ir.CallArg
	Type     ir.Type
	TypeName string
	EnumID   int
	Fields   []ir.Column
}

// LogicalAggregate groups Child by GroupKeys (empty for scalar aggregation),
// evaluates Aggs, and evaluates PostExprs into OutputCols.
type LogicalAggregate struct {
	Child      LogicalNode
	GroupKeys  []ir.Assignment
	Aggs       []AggregateCall
	PostExprs  []ir.Expr
	OutputCols []ir.Column
}

func (n *LogicalAggregate) Schema() []ir.Column     { return n.OutputCols }
func (n *LogicalAggregate) Children() []LogicalNode { return []LogicalNode{n.Child} }
func (*LogicalAggregate) logicalNode()              {}

// WindowCall describes one window function invocation inside LogicalWindow or PhysicalWindow.
type WindowCall struct {
	Name     string
	Segments []string
	Func     string
	Args     []ir.CallArg
	Type     ir.Type
	TypeName string
	EnumID   int
	Fields   []ir.Column
}

// WindowOutput maps one output column of LogicalWindow / PhysicalWindow to either
// a pass-through child column (InputCol >= 0), a computed window call (CallIdx >= 0),
// or a pure scalar expression over the child row (ScalarExpr != nil).
type WindowOutput struct {
	Column     ir.Column
	InputCol   int
	CallIdx    int
	ScalarExpr ir.Expr
}

// LogicalWindow partitions Child by PartitionKeys, orders each partition by OrderBy,
// and computes window Calls and Outputs under optional Frame.
type LogicalWindow struct {
	Child         LogicalNode
	PartitionKeys []ir.Assignment
	OrderBy       []ir.SortField
	Frame         *ir.WindowFrame
	Calls         []WindowCall
	Outputs       []WindowOutput
	OutputCols    []ir.Column
}

func (n *LogicalWindow) Schema() []ir.Column     { return n.OutputCols }
func (n *LogicalWindow) Children() []LogicalNode { return []LogicalNode{n.Child} }
func (*LogicalWindow) logicalNode()              {}

// LogicalSetOp combines Left and Right under Kind ("append", "remove", "intersect").
type LogicalSetOp struct {
	Kind     string
	ByName   bool
	Left     LogicalNode
	Right    LogicalNode
	LeftMap  []int
	RightMap []int
	Columns  []ir.Column
}

func (n *LogicalSetOp) Schema() []ir.Column     { return n.Columns }
func (n *LogicalSetOp) Children() []LogicalNode { return []LogicalNode{n.Left, n.Right} }
func (*LogicalSetOp) logicalNode()              {}

func cloneColumns(cols []ir.Column) []ir.Column {
	if len(cols) == 0 {
		return nil
	}
	out := make([]ir.Column, len(cols))
	for i, c := range cols {
		out[i] = cloneColumn(c)
	}
	return out
}

func cloneColumn(c ir.Column) ir.Column {
	out := c
	out.Segments = slices.Clone(c.Segments)
	out.Fields = cloneColumns(c.Fields)
	return out
}
