package exec

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql"
	"github.com/dgathogo/zenithdb/internal/table"
)

const (
	// SeqPageCost represents standard sequential I/O cost per page.
	SeqPageCost = 1.0

	// RandomPageCost represents random I/O cost per page (B+Tree traversal).
	RandomPageCost = 4.0

	// CPUTupleCost represents CPU evaluation cost per row/tuple.
	CPUTupleCost = 0.01
)

// EstimateScanCost computes the estimated physical I/O and CPU cost for a scan.
func EstimateScanCost(totalRows int, isIndexScan bool) float64 {
	if isIndexScan {
		// B+Tree interior and leaf traversal (~3 random pages) + tuple evaluation
		return 3.0*RandomPageCost + 1.0*CPUTupleCost
	}

	pages := float64(totalRows) / 10.0
	if pages < 1.0 {
		pages = 1.0
	}
	return pages*SeqPageCost + float64(totalRows)*CPUTupleCost
}

// ExplainPlan returns a human-readable textual representation of the execution plan and cost.
func ExplainPlan(p *prql.Pipeline, provider table.Provider, params []any) (string, error) {
	if p == nil {
		return "", errors.New("nil pipeline")
	}

	var rows int
	switch {
	case p.Relation != nil:
		rows = len(p.Relation.Rows)
	case p.Subquery != nil:
		rows = 0
	default:
		view, err := provider.GetTable(p.Source)
		if err != nil {
			return "", err
		}
		rows = view.RowCount()
	}

	plan, err := BuildPlan(p, provider, params)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString("Physical Execution Plan:\n")

	scanType := "SeqScan"
	cost := EstimateScanCost(rows, false)

	// Check if leaf is IndexScanOperator
	curr := plan
	for curr != nil {
		switch op := curr.(type) {
		case *ProjectOperator:
			fmt.Fprintf(&sb, "  -> Projection: %s\n", strings.Join(op.Schema(), ", "))
			curr = op.Child
		case *FilterOperator:
			sb.WriteString("  -> Filter\n")
			curr = op.Child
		case *SortOperator:
			sb.WriteString("  -> Sort\n")
			curr = op.Child
		case *LimitOperator:
			fmt.Fprintf(&sb, "  -> Limit (%d, offset %d)\n", op.Limit, op.Offset)
			curr = op.Child
		case *NestedLoopJoinOperator:
			fmt.Fprintf(&sb, "  -> NestedLoopJoin (%s) on %s\n", op.Side, op.InnerTable)
			curr = op.Outer
		case *HashAggregateOperator:
			fmt.Fprintf(&sb, "  -> HashAggregate (%s)\n", strings.Join(op.Schema(), ", "))
			curr = op.Child
		case *IndexScanOperator:
			scanType = fmt.Sprintf(
				"IndexScan(%s.%s on %s)",
				op.TableName,
				op.IndexName,
				op.Ref.Name,
			)
			cost = EstimateScanCost(rows, true)
			curr = nil
		case *TextScanOperator:
			scanType = fmt.Sprintf(
				"TextScan(%s.%s on %s)",
				op.TableName,
				op.IndexName,
				op.Ref.Name,
			)
			cost = EstimateScanCost(rows, true)
			curr = nil
		case *TextSearchOperator:
			if op.IndexName != "" {
				scanType = fmt.Sprintf("TextSearch(%s.%s)", op.TableName, op.IndexName)
			} else {
				scanType = fmt.Sprintf("TextSearch(%s)", op.TableName)
			}
			cost = EstimateScanCost(rows, true)
			curr = nil
		case *TableScanOperator:
			scanType = fmt.Sprintf("SeqScan(%s)", op.TableName)
			curr = nil
		case *RowCountOperator:
			scanType = fmt.Sprintf("RowCount(%s)", op.TableName)
			curr = nil
		case *ValuesOperator:
			scanType = "Values"
			curr = nil
		case *MaterializeOperator:
			scanType = "Subquery"
			curr = op.child
		default:
			curr = nil
		}
	}

	fmt.Fprintf(&sb, "  -> %s [Est. Cost: %.2f]\n", scanType, cost)
	return sb.String(), nil
}
