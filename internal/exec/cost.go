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

	// Walk the left-deep plan spine, printing each operator's label. The leaf —
	// the scan the plan reads through — carries the estimated cost.
	for curr := plan; curr != nil; {
		label := describeOperator(curr)
		child := firstChild(curr)
		if child == nil {
			cost := EstimateScanCost(rows, isIndexScanOperator(curr))
			fmt.Fprintf(&sb, "  -> %s [Est. Cost: %.2f]\n", label, cost)
			break
		}
		fmt.Fprintf(&sb, "  -> %s\n", label)
		curr = child
	}
	return sb.String(), nil
}
