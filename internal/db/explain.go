package db

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
)

// ExplainOptions configures (*Engine).Explain.
type ExplainOptions struct {
	Analyze         bool
	DisallowAnalyze bool
	Args            []any
}

// ExplainOperatorStats holds per-operator execution counters collected under Explain Analyze.
type ExplainOperatorStats struct {
	RowsIn       int64
	RowsOut      int64
	ChunksOut    int64
	PagesRead    int64
	AllocBytes   int64
	PeakMemBytes int64
	Duration     time.Duration
}

// ExplainNode describes one operator in a structured execution plan tree.
type ExplainNode struct {
	Name     string
	Detail   string
	Children []ExplainNode
	Stats    *ExplainOperatorStats
}

// ExplainReport summarizes the compiled (and optionally executed) query plan and metadata.
type ExplainReport struct {
	Plan              ExplainNode
	Text              string
	Analyze           bool
	PlanCacheHit      bool
	CompileDuration   time.Duration
	WorkMemLimitBytes int64
	WorkMemPeakBytes  int64
}

// Explain compiles a single PRQL pipeline query under a read snapshot, optionally
// executing it to collect runtime operator metrics, without mutating plan-cache state.
func (e *Engine) Explain(ctx context.Context, query string, opts ExplainOptions) (*ExplainReport, error) {
	if err := e.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pa, err := parseArgs(opts.Args)
	if err != nil {
		return nil, err
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return nil, NormalizeQueryError(err, query)
	}
	if len(parsed) != 1 {
		return nil, fmt.Errorf("%w: explain requires exactly one pipeline statement", ErrInvalidArgument)
	}

	var report *ExplainReport
	err = e.View(ctx, func(rtx *ReadTx) error {
		compiler := prql.NewCompiler()
		lowered, lerr := compiler.Lower(parsed[0], rtx.cat)
		if lerr != nil {
			return NormalizeQueryError(lerr, query)
		}
		ps, ok := lowered.(*ir.PipelineStmt)
		if !ok || ps.Pipeline == nil {
			return fmt.Errorf("%w: explain requires a pipeline query", ErrInvalidArgument)
		}

		analyze := opts.Analyze || ps.Pipeline.Analyze
		if opts.DisallowAnalyze && analyze {
			return fmt.Errorf("%w: explain analyze is disabled", ErrReadOnly)
		}
		epoch := rtx.cat.Epoch()
		cacheHit := e.planCache.peek(epoch, query)
		if !cacheHit {
			if stripped := stripExplainPrefix(query); stripped != query {
				cacheHit = e.planCache.peek(epoch, stripped)
			}
		}

		compileStart := e.now()
		physPlan, oerr := plan.OptimizeQuery(ps.Pipeline, plan.OptimizeOptions{
			Catalog: rtx.cat,
			Folder:  constantFolder{},
			Stats:   makeTableStatsProvider(ctx, rtx.tx),
		})
		if oerr != nil {
			return NormalizeQueryError(oerr, query)
		}
		cp, berr := exec.Build(physPlan)
		if berr != nil {
			return NormalizeQueryError(berr, query)
		}
		compileDur := max(e.now().Sub(compileStart), 0)

		spec := collectStmtParams(ps)
		params, bperr := bindStmtParams(spec, pa, false)
		if bperr != nil {
			return bperr
		}

		ectx := e.newExecContext(rtx.tx, rtx.cat, nil, params)
		ectx.CollectStats = analyze
		op, nerr := cp.NewExecution(ectx)
		if nerr != nil {
			return NormalizeError(nerr)
		}
		if analyze {
			if _, _, derr := materializeAndCloseOperatorWithStats(ctx, op, true, false); derr != nil {
				return NormalizeError(derr)
			}
		}
		execTree := op.Explain()
		_ = op.Close()
		if !analyze {
			clearExecExplainStats(&execTree)
		}
		text := execTree.Format(analyze)

		limitBytes := e.workMemBytes
		if e.unlimitedWorkMem {
			limitBytes = 0
		}
		report = &ExplainReport{
			Plan:              convertExecExplainNode(execTree),
			Text:              text,
			Analyze:           analyze,
			PlanCacheHit:      cacheHit,
			CompileDuration:   compileDur,
			WorkMemLimitBytes: limitBytes,
			WorkMemPeakBytes:  ectx.Mem.Peak(),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}

func clearExecExplainStats(node *exec.ExplainNode) {
	node.Stats = nil
	for i := range node.Children {
		clearExecExplainStats(&node.Children[i])
	}
}

func convertExecExplainNode(n exec.ExplainNode) ExplainNode {
	out := ExplainNode{
		Name:   n.Name,
		Detail: n.Detail,
	}
	if n.Stats != nil {
		out.Stats = &ExplainOperatorStats{
			RowsIn:       n.Stats.RowsIn,
			RowsOut:      n.Stats.RowsOut,
			ChunksOut:    n.Stats.ChunksOut,
			PagesRead:    n.Stats.PagesRead,
			AllocBytes:   n.Stats.AllocBytes,
			PeakMemBytes: n.Stats.PeakMemBytes,
			Duration:     n.Stats.Duration,
		}
	}
	if len(n.Children) > 0 {
		out.Children = make([]ExplainNode, len(n.Children))
		for i, ch := range n.Children {
			out.Children[i] = convertExecExplainNode(ch)
		}
	}
	return out
}

func stripExplainPrefix(queryText string) string {
	trimmedLeft := strings.TrimLeftFunc(queryText, unicode.IsSpace)
	consumed := len(queryText) - len(trimmedLeft)
	for strings.HasPrefix(queryText[consumed:], "#") {
		nl := strings.IndexByte(queryText[consumed:], '\n')
		if nl < 0 {
			return ""
		}
		consumed += nl + 1
		restTrimmed := strings.TrimLeftFunc(queryText[consumed:], unicode.IsSpace)
		consumed = len(queryText) - len(restTrimmed)
	}
	body := queryText[consumed:]
	fields := strings.Fields(body)
	if len(fields) == 0 || fields[0] != "explain" {
		return body
	}
	afterExplain := strings.TrimLeftFunc(body[len("explain"):], unicode.IsSpace)
	afterFields := strings.Fields(afterExplain)
	if len(afterFields) > 0 && afterFields[0] == "analyze" {
		return strings.TrimLeftFunc(afterExplain[len("analyze"):], unicode.IsSpace)
	}
	return afterExplain
}
