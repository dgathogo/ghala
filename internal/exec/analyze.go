package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"ghala.dev/internal/prql"
	"ghala.dev/internal/table"
)

// nodeStat is the measured cost of one operator during an `explain analyze` run.
// initTime and nextTime are cumulative across every Init/Next call the operator
// received; both are inclusive of the operator's subtree, because a parent's
// call into its child is timed by the child's own wrapper.
type nodeStat struct {
	rows     int64
	initTime time.Duration
	nextTime time.Duration
}

// inclusive is the total wall time attributed to the operator and its subtree.
func (s *nodeStat) inclusive() time.Duration { return s.initTime + s.nextTime }

// analyzeNode is one node of the rendered analyze tree: the operator (whose
// label, estimate, and counters are read at render time, after execution), its
// measured stat, and its children in the plan.
type analyzeNode struct {
	op       Operator
	stat     *nodeStat
	children []*analyzeNode
}

// analyzeOperator wraps an operator and records the time and row count of every
// Init and Next call into a nodeStat. instrument inserts one between every
// parent and child, so a parent's call into its child is observed.
type analyzeOperator struct {
	child Operator
	stat  *nodeStat
}

func (o *analyzeOperator) Init(ctx context.Context) error {
	start := time.Now()
	err := o.child.Init(ctx)
	o.stat.initTime += time.Since(start)
	return err
}

func (o *analyzeOperator) Next(ctx context.Context) (*Tuple, error) {
	start := time.Now()
	tuple, err := o.child.Next(ctx)
	o.stat.nextTime += time.Since(start)
	if err == nil {
		o.stat.rows++
	}
	return tuple, err
}

func (o *analyzeOperator) Close() error { return o.child.Close() }

func (o *analyzeOperator) Schema() []string { return o.child.Schema() }

// profiler collects per-operator stats for one `explain analyze` run, keyed by
// the operator pointer so the rendered tree can look each node's stat up.
type profiler struct {
	stats map[Operator]*nodeStat
}

func newProfiler() *profiler {
	return &profiler{stats: make(map[Operator]*nodeStat)}
}

func (p *profiler) statFor(op Operator) *nodeStat {
	s, ok := p.stats[op]
	if !ok {
		s = &nodeStat{}
		p.stats[op] = s
	}
	return s
}

// instrument wraps every operator in the tree rooted at op in an analyzeOperator
// and returns the wrapped root plus the render tree. It mutates each operator's
// child fields to point at the wrapped child, so a parent's call into its child
// is observed. The plan is built fresh for an analyze run, so mutating it is
// safe.
func instrument(op Operator, prof *profiler) (Operator, *analyzeNode) {
	if op == nil {
		return nil, nil
	}
	node := &analyzeNode{op: op, stat: prof.statFor(op)}
	wrap := func(child Operator) Operator {
		wrapped, childNode := instrument(child, prof)
		if childNode != nil {
			node.children = append(node.children, childNode)
		}
		return wrapped
	}
	switch o := op.(type) {
	case *FilterOperator:
		o.Child = wrap(o.Child)
	case *ProjectOperator:
		o.Child = wrap(o.Child)
	case *SortOperator:
		o.Child = wrap(o.Child)
	case *LimitOperator:
		o.Child = wrap(o.Child)
	case *HashAggregateOperator:
		o.Child = wrap(o.Child)
	case *GroupTakeOperator:
		o.Child = wrap(o.Child)
	case *WindowOperator:
		o.Child = wrap(o.Child)
	case *MaterializeOperator:
		o.child = wrap(o.child)
	case *NestedLoopJoinOperator:
		o.Outer = wrap(o.Outer)
		o.Inner = wrap(o.Inner)
	case *HashJoinOperator:
		o.Outer = wrap(o.Outer)
		o.Inner = wrap(o.Inner)
	case *HashAntiJoinOperator:
		o.Outer = wrap(o.Outer)
		o.Inner = wrap(o.Inner)
	case *IndexGroupCountOperator:
		if o.AntiJoin != nil {
			o.AntiJoin.Outer = wrap(o.AntiJoin.Outer)
			o.AntiJoin.Inner = wrap(o.AntiJoin.Inner)
		}
	case *IndexJoinOperator:
		// The inner side is probed through its index, not streamed, so only the
		// outer spine is instrumented.
		o.Outer = wrap(o.Outer)
	case *JoinCountOperator:
		if o.indexJoin != nil {
			o.indexJoin.Outer = wrap(o.indexJoin.Outer)
		} else if o.crossJoin != nil {
			o.crossJoin.Outer = wrap(o.crossJoin.Outer)
		}
	case *AppendOperator:
		o.Left = wrap(o.Left)
		o.Right = wrap(o.Right)
	case *SetOpOperator:
		o.Left = wrap(o.Left)
		o.Right = wrap(o.Right)
	}
	return &analyzeOperator{child: op, stat: node.stat}, node
}

// ExplainAnalyze executes the pipeline and returns the plan text annotated with
// each operator's actual row count and wall time. It is the `explain analyze`
// path: unlike ExplainPlan, it runs the query, so it reports measured cost
// rather than estimates.
func ExplainAnalyze(
	ctx context.Context, p *prql.Pipeline, provider table.Provider, params []any,
) (string, error) {
	return ExplainAnalyzeWithSessions(ctx, p, provider, params, nil)
}

// ExplainAnalyzeWithSessions executes p with an optional SessionSet (for
// self-joins and re-reading set operations) and formats the measured plan.
func ExplainAnalyzeWithSessions(
	ctx context.Context,
	p *prql.Pipeline,
	provider table.Provider,
	params []any,
	sessions *table.SessionSet,
) (string, error) {
	if p == nil {
		return "", errors.New("nil pipeline")
	}
	plan, err := BuildPlanWithSessions(p, provider, params, sessions)
	if err != nil {
		return "", err
	}

	prof := newProfiler()
	root, tree := instrument(plan, prof)

	if err := root.Init(ctx); err != nil {
		_ = root.Close()
		return "", err
	}
	for {
		_, err := root.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = root.Close()
			return "", err
		}
	}
	if err := root.Close(); err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString("Physical Execution Plan (analyze):\n")
	renderAnalyze(&sb, tree, 0)
	fmt.Fprintf(&sb, "Total time: %s\n", fmtDur(tree.stat.inclusive()))
	return sb.String(), nil
}

// renderAnalyze writes one line per operator, depth-first from the root, with
// the operator's estimated rows, execution counters, actual rows, inclusive
// time, and self time (inclusive minus the children's inclusive time).
func renderAnalyze(sb *strings.Builder, n *analyzeNode, depth int) {
	if n == nil {
		return
	}
	self := n.stat.inclusive()
	for _, c := range n.children {
		self -= c.stat.inclusive()
	}
	if self < 0 {
		self = 0
	}
	fmt.Fprintf(
		sb, "%s-> %s  (%srows=%d time=%s self=%s)\n",
		strings.Repeat("  ", depth+1), describeOperator(n.op), formatCounters(n.op),
		n.stat.rows, fmtDur(n.stat.inclusive()), fmtDur(self),
	)
	for _, c := range n.children {
		renderAnalyze(sb, c, depth+1)
	}
}

// formatCounters renders an operator's estimated rows and execution counters
// for the analyze output, or "" when it reports neither. The estimate is the
// planner's build-time bound; the counters are the operator's measured work, so
// a plan's shape and its cost are visible together.
func formatCounters(op Operator) string {
	var parts []string
	if est, ok := estimateRows(op); ok {
		parts = append(parts, fmt.Sprintf("est=%d", est))
	}
	if c, ok := op.(counterOperator); ok {
		cc := c.Counters()
		if cc.IndexProbes > 0 {
			parts = append(parts, fmt.Sprintf("probes=%d", cc.IndexProbes))
		}
		if cc.CandidatesDecoded > 0 {
			parts = append(parts, fmt.Sprintf("candidates=%d", cc.CandidatesDecoded))
		}
		if cc.PairsEvaluated > 0 {
			parts = append(parts, fmt.Sprintf("pairs=%d", cc.PairsEvaluated))
		}
		if cc.CombinesEvaluated > 0 {
			parts = append(parts, fmt.Sprintf("combines=%d", cc.CombinesEvaluated))
		}
		if cc.BuildRows > 0 {
			parts = append(parts, fmt.Sprintf("build=%d", cc.BuildRows))
		}
		if cc.ProbeRows > 0 {
			parts = append(parts, fmt.Sprintf("probe=%d", cc.ProbeRows))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ") + " "
}

// describeOperator returns the human-readable label for one operator, shared by
// the cost-only and analyze plan renderers so the two never drift.
func describeOperator(op Operator) string {
	switch o := op.(type) {
	case *ProjectOperator:
		return "Projection: " + strings.Join(o.Schema(), ", ")
	case *FilterOperator:
		return "Filter"
	case *SortOperator:
		return "Sort"
	case *LimitOperator:
		return fmt.Sprintf("Limit (%d, offset %d)", o.Limit, o.Offset)
	case *NestedLoopJoinOperator:
		// A `true` condition is a cross join: the operator has no predicate, so
		// the row loop evaluates nothing per pair.
		if o.On == nil {
			return fmt.Sprintf("CrossJoin (%s) on %s%s", o.Side, o.InnerTable, joinCostLabel(o))
		}
		return fmt.Sprintf("NestedLoopJoin (%s) on %s%s", o.Side, o.InnerTable, joinCostLabel(o))
	case *HashJoinOperator:
		label := fmt.Sprintf("HashJoin (%s) on %s", o.Side, o.InnerTable)
		if o.buildIsOuter {
			label += " [build outer]"
		}
		return label + joinCostLabel(o)
	case *HashAntiJoinOperator:
		return fmt.Sprintf("HashAntiJoin on %s%s", o.InnerTable, joinCostLabel(o))
	case *IndexJoinOperator:
		label := fmt.Sprintf("IndexJoin (%s) on %s.%s", o.Side, o.InnerTable, o.indexName)
		if o.rangeKey != nil {
			label += " [range]"
		}
		return label + joinCostLabel(o)
	case *HashAggregateOperator:
		return fmt.Sprintf("HashAggregate (%s)", strings.Join(o.Schema(), ", "))
	case *IndexScanOperator:
		return fmt.Sprintf("IndexScan(%s.%s on %s)", o.TableName, o.IndexName, refName(o.Ref))
	case *IndexOrderScanOperator:
		dir := "ASC"
		if o.Desc {
			dir = "DESC"
		}
		return fmt.Sprintf("IndexOrderScan(%s.%s %s)", o.TableName, o.IndexName, dir)
	case *TextScanOperator:
		return fmt.Sprintf("TextScan(%s.%s on %s)", o.TableName, o.IndexName, refName(o.Ref))
	case *TextSearchOperator:
		if o.IndexName != "" {
			return fmt.Sprintf("TextSearch(%s.%s)", o.TableName, o.IndexName)
		}
		return fmt.Sprintf("TextSearch(%s)", o.TableName)
	case *TableScanOperator:
		return fmt.Sprintf("SeqScan(%s)", o.TableName)
	case *RowCountOperator:
		return fmt.Sprintf("RowCount(%s)", o.TableName)
	case *JoinCountOperator:
		if o.indexJoin != nil {
			label := fmt.Sprintf(
				"JoinCount (%s) on %s.%s",
				o.indexJoin.Side, o.indexJoin.InnerTable, o.indexJoin.indexName,
			)
			if o.indexJoin.rangeKey != nil {
				label += " [range]"
			}
			return label
		}
		if o.crossJoin != nil {
			return "JoinCount (cross) on " + o.crossJoin.InnerTable
		}
		return "JoinCount"
	case *IndexGroupCountOperator:
		if o.AntiJoin != nil {
			return fmt.Sprintf(
				"IndexGroupCount(%s.%s) [anti-join on %s]",
				o.TableName, o.IndexName, o.AntiJoin.InnerTable,
			)
		}
		return fmt.Sprintf("IndexGroupCount(%s.%s)", o.TableName, o.IndexName)
	case *IndexDistinctOperator:
		dir := "ASC"
		if o.Desc {
			dir = "DESC"
		}
		return fmt.Sprintf("IndexDistinct(%s.%s %s)", o.TableName, o.IndexName, dir)
	case *ValuesOperator:
		return "Values"
	case *MaterializeOperator:
		return "Subquery"
	case *GroupTakeOperator:
		return "GroupTake"
	case *WindowOperator:
		return "Window"
	case *AppendOperator:
		return "Append"
	case *SetOpOperator:
		if o.Keep {
			return "Intersect"
		}
		return "Remove"
	default:
		return fmt.Sprintf("%T", op)
	}
}

// joinCostLabel renders the estimated cost of the strategy a join operator
// implements, so `explain` and `explain analyze` agree on why it was chosen. It
// returns "" when the inputs' cardinalities are unknown.
func joinCostLabel(op Operator) string {
	var outer, inner Operator
	var keys []joinKey
	var hasIndex bool
	var strategy joinStrategy
	switch o := op.(type) {
	case *HashJoinOperator:
		outer, inner, keys, strategy = o.Outer, o.Inner, o.keys, joinStrategyHash
	case *HashAntiJoinOperator:
		outer, inner, keys, strategy = o.Outer, o.Inner, o.keys, joinStrategyHash
	case *IndexJoinOperator:
		outer, inner, strategy = o.Outer, o.Inner, joinStrategyIndex
		if o.rangeKey == nil {
			keys = o.keys
		}
		hasIndex = true
	case *NestedLoopJoinOperator:
		outer, inner, strategy = o.Outer, o.Inner, joinStrategyNested
	default:
		return ""
	}
	outerRows, outerOK := estimateRows(outer)
	innerRows, innerOK := estimateRows(inner)
	if !outerOK || !innerOK {
		return ""
	}
	matches := expectedInnerMatches(inner, keys)
	costs := estimateJoinCostsWithMatches(outerRows, innerRows, len(keys), hasIndex, matches)
	return fmt.Sprintf(" [cost=%.0f]", costs.cost(strategy))
}

// refName returns a column reference's name, or "" when the reference is absent.
func refName(ref *prql.ColumnRef) string {
	if ref == nil {
		return ""
	}
	return ref.Name
}

// isIndexScanOperator reports whether op reads through an index, which the cost
// model prices as random I/O rather than a sequential scan.
func isIndexScanOperator(op Operator) bool {
	switch op.(type) {
	case *IndexScanOperator, *IndexOrderScanOperator, *IndexGroupCountOperator,
		*IndexDistinctOperator, *TextScanOperator, *TextSearchOperator:
		return true
	default:
		return false
	}
}

// firstChild returns the operator the cost-only renderer walks to next, or nil
// for a leaf. A join is walked through its outer side, matching the plan's
// left-deep shape.
func firstChild(op Operator) Operator {
	switch o := op.(type) {
	case *FilterOperator:
		return o.Child
	case *ProjectOperator:
		return o.Child
	case *SortOperator:
		return o.Child
	case *LimitOperator:
		return o.Child
	case *HashAggregateOperator:
		return o.Child
	case *GroupTakeOperator:
		return o.Child
	case *WindowOperator:
		return o.Child
	case *MaterializeOperator:
		return o.child
	case *NestedLoopJoinOperator:
		return o.Outer
	case *HashJoinOperator:
		return o.Outer
	case *HashAntiJoinOperator:
		return o.Outer
	case *IndexJoinOperator:
		return o.Outer
	case *JoinCountOperator:
		if o.indexJoin != nil {
			return o.indexJoin.Outer
		}
		if o.crossJoin != nil {
			return o.crossJoin.Outer
		}
		return nil
	case *AppendOperator:
		return o.Left
	case *SetOpOperator:
		return o.Left
	default:
		return nil
	}
}

// fmtDur renders a duration in the most readable unit.
func fmtDur(d time.Duration) string {
	switch {
	case d < time.Microsecond:
		return fmt.Sprintf("%dns", d.Nanoseconds())
	case d < time.Millisecond:
		return fmt.Sprintf("%.1fµs", float64(d.Nanoseconds())/1e3)
	case d < time.Second:
		return fmt.Sprintf("%.2fms", float64(d.Nanoseconds())/1e6)
	default:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
}
