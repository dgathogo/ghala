package plan

import "ghala.dev/internal/prql/ir"

// OptimizeQuery lowers and optimizes a resolved PRQL pipeline into a physical query plan.
func OptimizeQuery(p *ir.Pipeline, opts OptimizeOptions) (*PhysicalPlan, error) {
	if p == nil {
		return nil, ErrInvalidPlan
	}

	var viewExp int
	logical, err := lowerPipeline(p, opts, lowerState{
		visited:        make(map[*ir.Pipeline]bool),
		viewExpansions: &viewExp,
		compiledViews:  make(map[string]*ir.Pipeline),
	})
	if err != nil {
		return nil, err
	}

	optLogical, err := optimizeLogical(logical, opts)
	if err != nil {
		return nil, err
	}

	scanNeeded := collectLogicalScanNeeded(optLogical)
	physRoot, err := toPhysicalWithNeed(optLogical, opts, scanNeeded)
	if err != nil {
		return nil, err
	}

	rootCols := physRoot.Schema()
	rootNeeded := make([]bool, len(rootCols))
	for i := range rootNeeded {
		rootNeeded[i] = true
	}
	prunedRoot, _ := pruneAndReindex(physRoot, rootNeeded)
	markCoveringIndexScans(prunedRoot)
	propagateLimitHints(prunedRoot)

	outSchema := cloneColumns(prunedRoot.Schema())
	if len(p.Columns) == len(outSchema) {
		// Preserve final front-end output column names/segments (e.g. aliases).
		for i := range outSchema {
			outSchema[i].Name = p.Columns[i].Name
			if len(p.Columns[i].Segments) > 0 {
				outSchema[i].Segments = cloneColumn(p.Columns[i]).Segments
			}
		}
	}

	return &PhysicalPlan{
		Root:      prunedRoot,
		Schema:    outSchema,
		IsExplain: p.Explain,
		IsAnalyze: p.Analyze,
	}, nil
}
