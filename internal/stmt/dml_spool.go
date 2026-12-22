package stmt

import (
	"fmt"
	"slices"
	"strings"
	"unsafe"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// ---------------------------------------------------------------------------
// Pipeline Planning & WorkMem-Bounded Halloween Spooling
// ---------------------------------------------------------------------------

func spoolPipelineChunks(
	st *execState,
	cat *catalog.Catalog,
	p *ir.Pipeline,
	includeRowKey bool,
) ([]*eval.Chunk, error) {
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{
		Catalog:       cat,
		Folder:        stmtFolder{},
		IncludeRowKey: includeRowKey,
	})
	if err != nil {
		return nil, err
	}
	cp, err := exec.Build(phys)
	if err != nil {
		return nil, err
	}
	return spoolCompiledPipelineChunks(st, cat, cp)
}

func spoolCompiledPipelineChunks(
	st *execState,
	cat *catalog.Catalog,
	cp *exec.CompiledPlan,
) ([]*eval.Chunk, error) {
	op, err := cp.NewExecution(&exec.ExecContext{
		PageReader:    st.sctx.RW,
		Catalog:       cat,
		Mem:           st.mem,
		Params:        st.sctx.Params,
		VirtualTables: st.sctx.VirtualTables,
		Now:           st.now,
		MaxValueBytes: st.maxValueBytes,
	})
	if err != nil {
		return nil, err
	}
	if err := op.Open(st.ctx); err != nil {
		_ = op.Close()
		return nil, err
	}

	var spooled []*eval.Chunk
	cleanup := func(cause error) ([]*eval.Chunk, error) {
		closeChunks(spooled)
		_ = op.Close()
		return nil, cause
	}

	schema := op.Schema()
	for {
		ch, err := op.Next(st.ctx)
		if err != nil {
			return cleanup(err)
		}
		if ch == nil {
			break
		}
		n := ch.LogicalLen()
		if n == 0 {
			continue
		}
		dst, err := eval.NewChunk(schema, n, st.mem)
		if err != nil {
			return cleanup(err)
		}
		if err := ch.CompactInto(dst); err != nil {
			dst.Close()
			return cleanup(err)
		}
		spooled = append(spooled, dst)
	}
	if err := op.Close(); err != nil {
		closeChunks(spooled)
		return nil, err
	}
	return spooled, nil
}

func closeChunks(chunks []*eval.Chunk) {
	for _, ch := range chunks {
		ch.Close()
	}
}

func spoolTargetRowsWithPlan(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	targetAlias string,
	p *ir.Pipeline,
	origins []targetColOrigin,
	keepPipelineRow bool,
	precompiled *exec.CompiledPlan,
) ([]dmlSpoolTarget, func(), error) {
	complexOps := pipelineHasComplexOps(p)
	includeRK := !complexOps
	var (
		chunks []*eval.Chunk
		err    error
	)
	if precompiled != nil {
		chunks, err = spoolCompiledPipelineChunks(st, cat, precompiled)
	} else {
		runPipeline := p
		if !complexOps && !keepPipelineRow {
			runPipeline = &ir.Pipeline{
				Subquery: p,
				Transforms: []ir.Transform{
					&ir.Select{},
				},
			}
		}
		chunks, err = spoolPipelineChunks(st, cat, runPipeline, includeRK)
	}
	if err != nil {
		return nil, func() {}, err
	}
	defer closeChunks(chunks)

	var targets []dmlSpoolTarget
	seenRK := make(map[int64]struct{})
	var reserved int64
	release := func() {
		if reserved > 0 {
			st.mem.Release(reserved)
			reserved = 0
		}
	}

	for _, ch := range chunks {
		n := ch.LogicalLen()
		numCols := len(ch.Cols)
		rowBuf := make([]record.Value, numCols)
		for r := range n {
			if err := ch.GetRow(r, rowBuf); err != nil {
				release()
				return nil, func() {}, err
			}
			var rk int64
			var pipeRow []record.Value
			if includeRK {
				rk = rowBuf[numCols-1].Int64()
				if keepPipelineRow {
					pipeRow = slices.Clone(rowBuf[:numCols-1])
				}
			} else {
				var matched bool
				rk, matched, err = resolveRowKeyFromPipelineRow(st, tbl, targetAlias, p.Columns, origins, rowBuf)
				if err != nil {
					release()
					return nil, func() {}, err
				}
				if !matched {
					continue
				}
				if keepPipelineRow {
					pipeRow = slices.Clone(rowBuf)
				}
			}
			if _, dup := seenRK[rk]; dup {
				continue
			}
			tgt := dmlSpoolTarget{
				rowKey:      rk,
				pipelineRow: pipeRow,
			}
			needBytes := estimateSpoolTargetBytes(tgt)
			if err := st.mem.Reserve(needBytes); err != nil {
				release()
				return nil, func() {}, err
			}
			reserved += needBytes
			seenRK[rk] = struct{}{}
			targets = append(targets, tgt)
		}
	}
	return targets, release, nil
}

const recordValueSlotBytes = int64(unsafe.Sizeof(record.Value{}))

func estimateSpoolTargetBytes(tgt dmlSpoolTarget) int64 {
	total := int64(64)
	if len(tgt.pipelineRow) > 0 {
		total += int64(len(tgt.pipelineRow)) * recordValueSlotBytes
		for _, v := range tgt.pipelineRow {
			total += estimateValueHeapBytes(v)
		}
	}
	return total
}

func estimateValueHeapBytes(v record.Value) int64 {
	if v.IsNull() {
		return 0
	}
	switch v.Type() {
	case record.TypeText:
		return int64(len(v.Text()))
	case record.TypeBlob, record.TypeJSON:
		return int64(len(v.Bytes()))
	case record.TypeStruct:
		fs := v.StructFields()
		total := int64(len(fs)) * recordValueSlotBytes
		for _, f := range fs {
			total += estimateValueHeapBytes(f)
		}
		return total
	default:
		return 0
	}
}

func findTargetPipelineColIdx(
	_ *catalog.TableDef,
	_ string,
	pipeCols []ir.Column,
	origins []targetColOrigin,
	tableColIdx int,
	_ string,
) int {
	if len(origins) != len(pipeCols) {
		return -1
	}
	for ci, org := range origins {
		if org.isTarget && org.tableColIdx == tableColIdx {
			return ci
		}
	}
	return -1
}

func resolveRowKeyFromPipelineRow(
	st *execState,
	tbl *catalog.TableDef,
	targetAlias string,
	pipeCols []ir.Column,
	origins []targetColOrigin,
	row []record.Value,
) (int64, bool, error) {
	if tbl.ClusteredPK {
		pkName := tbl.PKColumns[0]
		_, pkTableIdx, ok := tbl.Column(pkName)
		if !ok {
			return 0, false, fmt.Errorf(
				"%w: clustered PK column %q not found on %q",
				catalog.ErrNotFound,
				pkName,
				tbl.Name,
			)
		}
		ci := findTargetPipelineColIdx(tbl, targetAlias, pipeCols, origins, pkTableIdx, pkName)
		if ci < 0 || ci >= len(row) {
			return 0, false, fmt.Errorf("%w: primary key column %q not in pipeline output", ErrInvalidArgument, pkName)
		}
		if row[ci].IsNull() {
			return 0, false, nil
		}
		if row[ci].Type() != record.TypeInt {
			return 0, false, fmt.Errorf(
				"%w: primary key column %q must be int, got %s",
				record.ErrTypeMismatch,
				pkName,
				row[ci].Type(),
			)
		}
		return row[ci].Int64(), true, nil
	}
	for i := range tbl.Indexes {
		idx := &tbl.Indexes[i]
		if !idx.IsPKBacking {
			continue
		}
		specs := make([]record.KeyColumnSpec, len(idx.Keys))
		vals := make([]record.Value, len(idx.Keys))
		for j, k := range idx.Keys {
			colName := k.ColumnName
			if len(k.Segments) == 1 {
				colName = k.Segments[0]
			}
			colDef, tableColIdx, ok := tbl.Column(colName)
			if !ok {
				return 0, false, fmt.Errorf(
					"%w: primary key column %q not found on %q",
					catalog.ErrNotFound,
					colName,
					tbl.Name,
				)
			}
			ci := findTargetPipelineColIdx(tbl, targetAlias, pipeCols, origins, tableColIdx, colName)
			if ci < 0 || ci >= len(row) {
				return 0, false, fmt.Errorf(
					"%w: primary key column %q not in pipeline output",
					ErrInvalidArgument,
					colName,
				)
			}
			if row[ci].IsNull() {
				return 0, false, nil
			}
			rt, ok := prqlTypeToRecordType(colDef.Type)
			if !ok {
				return 0, false, record.ErrTypeMismatch
			}
			specs[j] = record.KeyColumnSpec{Type: rt, EnumID: colDef.EnumID}
			vals[j] = row[ci]
		}
		kBytes, err := record.EncodeKey(nil, specs, vals)
		if err != nil {
			return 0, false, err
		}
		rk, _, ok, err := (btree.Index{
			Root:          idx.RootPageID,
			Unique:        true,
			MaxValueBytes: st.maxValueBytes,
		}).LookupUnique(st.ctx, st.sctx.RW, kBytes)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, false, fmt.Errorf("%w: PK row not found", btree.ErrKeyNotFound)
		}
		return rk, true, nil
	}
	return 0, false, fmt.Errorf("%w: update/delete with join requires primary key on %q", ErrUnimplemented, tbl.Name)
}

func resolvePipelineTargetTable(cat *catalog.Catalog, p *ir.Pipeline) (*catalog.TableDef, string, error) {
	cur := p
	for cur != nil && cur.Subquery != nil {
		cur = cur.Subquery
	}
	if cur == nil || cur.Source == "" {
		return nil, "", fmt.Errorf("%w: DML pipeline missing target table", ErrInvalidArgument)
	}
	tbl, ok := cat.Table(cur.Source)
	if !ok {
		if _, isView := cat.View(cur.Source); isView {
			return nil, "", fmt.Errorf("%w: view %q is not updatable", ErrInvalidArgument, cur.Source)
		}
		return nil, "", fmt.Errorf("%w: table %q", catalog.ErrNotFound, cur.Source)
	}
	return tbl, cur.SourceAlias, nil
}

type targetColOrigin struct {
	isTarget    bool
	tableColIdx int
}

type trackedOriginCol struct {
	segs   []string
	origin targetColOrigin
}

func tracePipelineTargetOrigins(tbl *catalog.TableDef, p *ir.Pipeline) []targetColOrigin {
	cols := tracePipelineOriginCols(tbl, p)
	out := make([]targetColOrigin, len(cols))
	for i, c := range cols {
		out[i] = c.origin
	}
	return out
}

func tracePipelineOriginCols(tbl *catalog.TableDef, p *ir.Pipeline) []trackedOriginCol {
	if p == nil {
		return nil
	}
	var cols []trackedOriginCol
	switch {
	case p.Subquery != nil:
		cols = tracePipelineOriginCols(tbl, p.Subquery)
	case p.Source != "":
		cols = make([]trackedOriginCol, len(tbl.Columns))
		for i, c := range tbl.Columns {
			cols[i] = trackedOriginCol{
				segs:   []string{c.Name},
				origin: targetColOrigin{isTarget: true, tableColIdx: i},
			}
		}
	default:
		return nil
	}

	for _, tr := range p.Transforms {
		switch t := tr.(type) {
		case *ir.Join:
			if t.Side == ir.JoinSemi || t.Side == ir.JoinAnti {
				continue
			}
			for _, jc := range t.Columns {
				segs := slices.Clone(jc.Segments)
				if len(segs) == 0 && jc.Name != "" {
					segs = []string{jc.Name}
				}
				cols = append(cols, trackedOriginCol{segs: segs})
			}
		case *ir.Select:
			next := make([]trackedOriginCol, len(t.Fields))
			for i, f := range t.Fields {
				var segs []string
				if i < len(t.Segments) && len(t.Segments[i]) > 0 {
					segs = slices.Clone(t.Segments[i])
				} else if i < len(t.Names) && t.Names[i] != "" {
					segs = []string{t.Names[i]}
				}
				var org targetColOrigin
				if cr, ok := f.(*ir.ColumnRef); ok && len(cr.Path) == 0 &&
					cr.Index >= 0 && cr.Index < len(cols) {
					org = cols[cr.Index].origin
				}
				next[i] = trackedOriginCol{segs: segs, origin: org}
			}
			cols = next
		case *ir.Derive:
			for _, a := range t.Assignments {
				cols = applyOriginAssignment(cols, a)
			}
		case *ir.Window:
			for _, a := range t.Assignments {
				cols = applyOriginAssignment(cols, ir.Assignment{
					Name:     a.Name,
					Segments: a.Segments,
					Value:    nil,
				})
			}
		case *ir.Group:
			if win, ok := t.Body.(*ir.Window); ok {
				for _, a := range win.Assignments {
					cols = applyOriginAssignment(cols, ir.Assignment{
						Name:     a.Name,
						Segments: a.Segments,
						Value:    nil,
					})
				}
			} else {
				for i := range cols {
					cols[i].origin = targetColOrigin{}
				}
			}
		case *ir.SearchTransform:
			if t.Score != "" {
				segs := []string{t.Score}
				if idx := findTrackedColBySegs(cols, segs); idx >= 0 {
					cols[idx].origin = targetColOrigin{}
				} else {
					cols = append(cols, trackedOriginCol{segs: segs})
				}
			}
		case *ir.SetOp, *ir.Aggregate:
			for i := range cols {
				cols[i].origin = targetColOrigin{}
			}
		}
	}
	return cols
}

func applyOriginAssignment(cols []trackedOriginCol, a ir.Assignment) []trackedOriginCol {
	segs := slices.Clone(a.Segments)
	if len(segs) == 0 && a.Name != "" {
		segs = []string{a.Name}
	}
	var org targetColOrigin
	if cr, ok := a.Value.(*ir.ColumnRef); ok && len(cr.Path) == 0 &&
		cr.Index >= 0 && cr.Index < len(cols) {
		org = cols[cr.Index].origin
	}
	if idx := findTrackedColBySegs(cols, segs); idx >= 0 {
		cols[idx].origin = org
		return cols
	}
	return append(cols, trackedOriginCol{segs: segs, origin: org})
}

func findTrackedColBySegs(cols []trackedOriginCol, segs []string) int {
	if len(segs) == 0 {
		return -1
	}
	for i, c := range cols {
		if len(c.segs) != len(segs) {
			continue
		}
		eq := true
		for j := range segs {
			if !strings.EqualFold(c.segs[j], segs[j]) {
				eq = false
				break
			}
		}
		if eq {
			return i
		}
	}
	return -1
}

func pipelineHasComplexOps(p *ir.Pipeline) bool {
	for cur := p; cur != nil; cur = cur.Subquery {
		if cur.Relation != nil {
			return true
		}
		for _, tr := range cur.Transforms {
			switch t := tr.(type) {
			case *ir.Join, *ir.SetOp, *ir.Aggregate:
				return true
			case *ir.Group:
				if _, isWin := t.Body.(*ir.Window); !isWin {
					return true
				}
			}
		}
	}
	return false
}

func pipelineHasSelectOrDerive(p *ir.Pipeline) bool {
	for cur := p; cur != nil; cur = cur.Subquery {
		for _, tr := range cur.Transforms {
			switch t := tr.(type) {
			case *ir.Select, *ir.Derive, *ir.Window:
				return true
			case *ir.SearchTransform:
				if t.Score != "" {
					return true
				}
			case *ir.Group:
				if _, isWin := t.Body.(*ir.Window); isWin {
					return true
				}
			}
		}
	}
	return false
}
