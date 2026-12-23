package db

import (
	"context"
	"fmt"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
)

// SplitStatements splits src into trimmed, non-empty PRQL statements using the canonical scanner.
func SplitStatements(src string) ([]string, error) {
	sc := prql.NewStatementScanner(strings.NewReader(src), prql.MaxQueryBytes)
	var out []string
	for sc.Scan() {
		if s := strings.TrimSpace(sc.Text()); s != "" {
			out = append(out, s)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, NormalizeQueryError(err, src)
	}
	return out, nil
}

// Query executes a row-producing query (pipeline, EXPLAIN, or DML | returning) autocommitted.
func (e *Engine) Query(ctx context.Context, query string, args ...any) (rowsOut *Rows, errOut error) {
	if err := e.checkOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, qs := e.startQueryScope(ctx, query, "query", true, false)
	defer func() {
		qs.endQuery(rowsOut, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var posBuf [8]record.Value
	pa, err := parseArgsInto(args, &posBuf)
	if err != nil {
		return nil, err
	}

	if rows, _, hit, err := e.tryExecuteCached(ctx, query, pa, true); hit || err != nil {
		qs.setCacheHit(hit)
		if err == nil && rows == nil {
			rows = newEmptyRows()
		}
		return rows, err
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return nil, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("%w: empty query", ErrInvalidArgument)
	}

	rows, _, err := e.runStatelessScript(ctx, query, parsed, pa, true)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return newEmptyRows(), nil
	}
	return rows, nil
}

// Exec executes one or more statements autocommitted and returns mutation counts.
func (e *Engine) Exec(ctx context.Context, query string, args ...any) (resOut ExecResult, errOut error) {
	if err := e.checkOpen(); err != nil {
		return ExecResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, qs := e.startQueryScope(ctx, query, "exec", false, false)
	var tracedRows *Rows
	defer func() {
		qs.endExec(tracedRows, errOut)
	}()
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	var posBuf [8]record.Value
	pa, err := parseArgsInto(args, &posBuf)
	if err != nil {
		return ExecResult{}, err
	}

	if rows, res, hit, err := e.tryExecuteCached(ctx, query, pa, false); hit || err != nil {
		qs.setCacheHit(hit)
		if rows != nil {
			derr := drainAndCloseRows(rows)
			tracedRows = rows
			if err == nil {
				err = derr
			}
		}
		return res, err
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return ExecResult{}, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return ExecResult{}, nil
	}

	rows, res, err := e.runStatelessScript(ctx, query, parsed, pa, false)
	if rows != nil {
		_ = rows.Close()
		tracedRows = rows
	}
	return res, err
}

func (e *Engine) tryExecuteCached(
	ctx context.Context,
	query string,
	pa parsedArgs,
	wantRows bool,
) (*Rows, ExecResult, bool, error) {
	if e.planCacheSize <= 0 {
		return nil, ExecResult{}, false, nil
	}
	latest := e.catMgr.Latest()
	if latest == nil {
		return nil, ExecResult{}, false, nil
	}
	cp, cd, spec, ok := e.planCache.getEntry(latest.Epoch(), query)
	if !ok {
		return nil, ExecResult{}, false, nil
	}

	if cp != nil {
		rtx, err := e.pager.BeginReadContext(ctx)
		if err != nil {
			return nil, ExecResult{}, true, NormalizeError(err)
		}
		cat, err := e.catMgr.CatalogForReadTx(ctx, rtx)
		if err != nil {
			_ = rtx.Close()
			return nil, ExecResult{}, true, NormalizeError(err)
		}
		if cat.Epoch() != latest.Epoch() {
			cp, spec, ok = e.planCache.get(cat.Epoch(), query)
			if !ok {
				_ = rtx.Close()
				return nil, ExecResult{}, false, nil
			}
		}
		rows, err := e.executeCompiledPipeline(ctx, cp, spec, pa, rtx, cat, nil, rtx.Close, false)
		if err != nil {
			return nil, ExecResult{}, true, err
		}
		return rows, ExecResult{}, true, nil
	}

	if cd != nil {
		if e.readOnly {
			return nil, ExecResult{}, true, ErrReadOnly
		}
		var (
			outRows *Rows
			outRes  ExecResult
		)
		uerr := e.Update(ctx, func(wtx *WriteTx) error {
			curCat := wtx.wcat.Current()
			curDML := cd
			curSpec := spec
			if wtx.wcat.HasUncommittedDDL() || curCat.Epoch() != latest.Epoch() {
				var (
					nextDML  *stmt.CompiledDML
					nextSpec stmtParamSpec
					hit      bool
				)
				if !wtx.wcat.HasUncommittedDDL() {
					_, nextDML, nextSpec, hit = e.planCache.getEntry(curCat.Epoch(), query)
				}
				if hit && nextDML != nil {
					curDML = nextDML
					curSpec = nextSpec
				} else {
					parsed, perr := prql.ParseStatements(query)
					if perr != nil {
						return NormalizeQueryError(perr, query)
					}
					if len(parsed) != 1 {
						return fmt.Errorf("%w: cached DML query shape changed", ErrInvalidArgument)
					}
					lowered, lerr := prql.NewCompiler().Lower(parsed[0], curCat)
					if lerr != nil {
						return NormalizeQueryError(lerr, query)
					}
					r, res, xerr := e.execLoweredInWriteTx(
						ctx, query, lowered, pa, wtx.tx, wtx.wcat, wantRows, true, false, false, nil, true,
					)
					if xerr != nil {
						return xerr
					}
					outRows = r
					outRes = res
					return nil
				}
			}
			r, res, xerr := e.executeCompiledDMLInTx(
				ctx, curDML, curSpec, pa, wtx, wtx.tx, wtx.wcat, wantRows, true, true,
			)
			if xerr != nil {
				return xerr
			}
			outRows = r
			outRes = res
			return nil
		})
		if uerr != nil {
			if outRows != nil {
				_ = outRows.Close()
			}
			return nil, ExecResult{}, true, uerr
		}
		return outRows, outRes, true, nil
	}

	return nil, ExecResult{}, false, nil
}

func (e *Engine) runStatelessScript(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	pa parsedArgs,
	wantRows bool,
) (*Rows, ExecResult, error) {
	compiler := prql.NewCompiler()
	latest := e.catMgr.Latest()
	hasLets := false

	idx := 0
	for idx < len(parsed) {
		lowered, err := compiler.Lower(parsed[idx], latest)
		if err != nil {
			return nil, ExecResult{}, NormalizeQueryError(err, query)
		}
		if _, isLet := lowered.(*ir.LetStmt); isLet {
			hasLets = true
			idx++
			continue
		}
		if idx == len(parsed)-1 {
			switch s := lowered.(type) {
			case *ir.PipelineStmt:
				rtx, err := e.pager.BeginReadContext(ctx)
				if err != nil {
					return nil, ExecResult{}, NormalizeError(err)
				}
				cat, err := e.catMgr.CatalogForReadTx(ctx, rtx)
				if err != nil {
					_ = rtx.Close()
					return nil, ExecResult{}, NormalizeError(err)
				}
				if cat.Epoch() != latest.Epoch() {
					reCompiler := prql.NewCompiler()
					for j := range idx + 1 {
						lowered, err = reCompiler.Lower(parsed[j], cat)
						if err != nil {
							_ = rtx.Close()
							return nil, ExecResult{}, NormalizeQueryError(err, query)
						}
					}
					s = lowered.(*ir.PipelineStmt)
				}
				allowCache := !hasLets && !s.Pipeline.Explain
				rows, err := e.executePipelineStmt(
					ctx, query, s.Pipeline, pa, rtx, cat, nil, rtx.Close, false, allowCache,
				)
				if err != nil {
					return nil, ExecResult{}, err
				}
				if !wantRows {
					return nil, ExecResult{}, drainAndCloseRows(rows)
				}
				return rows, ExecResult{}, nil

			case *ir.InsertStmt, *ir.UpdateStmt, *ir.DeleteStmt:
				if e.readOnly {
					return nil, ExecResult{}, ErrReadOnly
				}
				if !hasLets && idx == 0 {
					cdml, cerr := stmt.CompileDML(latest, lowered)
					if cerr != nil {
						return nil, ExecResult{}, NormalizeQueryError(cerr, query)
					}
					spec, serr := collectStmtParams(lowered)
					if serr != nil {
						return nil, ExecResult{}, serr
					}
					var (
						outRows *Rows
						outRes  ExecResult
					)
					uerr := e.Update(ctx, func(wtx *WriteTx) error {
						curCat := wtx.wcat.Current()
						if !wtx.wcat.HasUncommittedDDL() &&
							curCat.Epoch() == latest.Epoch() &&
							curCat.SchemaRootPageID() == latest.SchemaRootPageID() {
							if e.planCacheSize > 0 {
								e.planCache.putDML(curCat.Epoch(), query, cdml, spec)
							}
							r, res, xerr := e.executeCompiledDMLInTx(
								ctx, cdml, spec, pa, wtx, wtx.tx, wtx.wcat, wantRows, true, true,
							)
							if xerr != nil {
								return xerr
							}
							outRows = r
							outRes = res
							return nil
						}
						reLowered, lerr := prql.NewCompiler().Lower(parsed[idx], curCat)
						if lerr != nil {
							return NormalizeQueryError(lerr, query)
						}
						r, res, xerr := e.execLoweredInWriteTx(
							ctx, query, reLowered, pa, wtx.tx, wtx.wcat, wantRows, true, false, false, nil, true,
						)
						if xerr != nil {
							return xerr
						}
						outRows = r
						outRes = res
						return nil
					})
					if uerr != nil {
						if outRows != nil {
							_ = outRows.Close()
						}
						return nil, ExecResult{}, uerr
					}
					return outRows, outRes, nil
				}

			case *ir.BeginStmt, *ir.ReleaseStmt:
				return nil, ExecResult{}, ErrTxState
			case *ir.VacuumStmt:
				if e.readOnly {
					return nil, ExecResult{}, ErrReadOnly
				}
				if err := validateNoVacuumArgs(pa, false); err != nil {
					return nil, ExecResult{}, err
				}
				if err := e.Vacuum(ctx); err != nil {
					return nil, ExecResult{}, err
				}
				return nil, ExecResult{}, nil
			case *ir.AdminStmt:
				return e.runStatelessAdmin(ctx, query, s, pa)
			}
		}
		break
	}

	if idx == len(parsed) {
		if wantRows {
			return nil, ExecResult{}, fmt.Errorf("%w: query contains no executable statement", ErrInvalidArgument)
		}
		return nil, ExecResult{}, nil
	}

	// Pre-validate named parameters across the full script before any write or admin call.
	if len(parsed) > 1 && pa.isNamed {
		if err := precheckMultiStmtNamedArgs(query, pa, false); err != nil {
			return nil, ExecResult{}, err
		}
	}

	// Execute remaining script via segments: contiguous DML/DDL/Pipeline segments
	// run atomically inside Engine.Update, while read-only segments run in ReadTx and
	// admin/vacuum statements run outside Update.
	var lastRows *Rows
	var totalRes ExecResult
	usedNamed := make(map[string]bool)

	if handled, rRows, _, _, rErr := e.tryRunReadOnlyScript(
		ctx, query, parsed[idx:], compiler, hasLets, pa, wantRows, len(parsed) > 1, usedNamed,
	); handled {
		if rErr != nil {
			return nil, ExecResult{}, rErr
		}
		if len(parsed) > 1 && pa.isNamed {
			if err := validateNamedArgsUsed(pa, usedNamed); err != nil {
				if rRows != nil {
					_ = rRows.Close()
				}
				return nil, ExecResult{}, err
			}
		}
		return rRows, ExecResult{}, nil
	}

	closeLastRows := func() {
		if lastRows != nil {
			_ = lastRows.Close()
			lastRows = nil
		}
	}

	for idx < len(parsed) {
		if err := ctx.Err(); err != nil {
			closeLastRows()
			return nil, ExecResult{}, err
		}

		// Try lowering against latest to inspect if this is an admin/tx/vacuum statement.
		probe, err := compiler.Lower(parsed[idx], e.catMgr.Latest())
		if err == nil {
			switch s := probe.(type) {
			case *ir.LetStmt:
				idx++
				continue
			case *ir.BeginStmt, *ir.ReleaseStmt:
				closeLastRows()
				return nil, ExecResult{}, ErrTxState
			case *ir.VacuumStmt:
				closeLastRows()
				if err := validateNoVacuumArgs(pa, len(parsed) > 1); err != nil {
					return nil, ExecResult{}, err
				}
				if err := e.Vacuum(ctx); err != nil {
					return nil, ExecResult{}, err
				}
				idx++
				continue
			case *ir.AdminStmt:
				closeLastRows()
				spec, serr := collectStmtParams(s)
				if serr != nil {
					return nil, ExecResult{}, serr
				}
				if len(parsed) > 1 && pa.isNamed {
					markUsedNamed(spec, usedNamed)
				}
				if _, _, aerr := e.runStatelessAdmin(
					ctx,
					query,
					s,
					filterNamedArgs(spec, pa, len(parsed) > 1),
				); aerr != nil {
					return nil, ExecResult{}, aerr
				}
				idx++
				continue
			}
		}

		// Collect contiguous mutating/query segment up to next admin/tx/vacuum statement.
		segEnd, segRows, segRes, segComp, uerr := e.execAutocommitWriteSegment(
			ctx, query, parsed, idx, wantRows, nil, nil, compiler, &hasLets, pa, false, usedNamed,
		)
		if uerr != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, uerr
		}
		if segComp != nil {
			compiler = segComp
		}
		if lastRows != nil {
			_ = lastRows.Close()
		}
		lastRows = segRows
		totalRes.RowsAffected += segRes.RowsAffected
		if segRes.LastInsertID != 0 {
			totalRes.LastInsertID = segRes.LastInsertID
		}
		idx = segEnd
	}

	if len(parsed) > 1 && pa.isNamed {
		if err := validateNamedArgsUsed(pa, usedNamed); err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, err
		}
	}
	return lastRows, totalRes, nil
}

func probeReadOnlyScript(
	stmts []prql.ParsedStatement,
	baseCompiler *prql.Compiler,
	latest *catalog.Catalog,
) (int, bool) {
	probe := baseCompiler.Clone()
	lastPipeIdx := -1
	for i, ps := range stmts {
		lowered, err := probe.Lower(ps, latest)
		if err != nil {
			return -1, false
		}
		switch lowered.(type) {
		case *ir.LetStmt:
		case *ir.PipelineStmt:
			lastPipeIdx = i
		default:
			return -1, false
		}
	}
	return lastPipeIdx, lastPipeIdx >= 0
}

func (e *Engine) tryRunReadOnlyScript(
	ctx context.Context,
	query string,
	stmts []prql.ParsedStatement,
	baseCompiler *prql.Compiler,
	baseHasLets bool,
	pa parsedArgs,
	wantRows bool,
	allowUnusedNamed bool,
	usedNamed map[string]bool,
) (bool, *Rows, *prql.Compiler, bool, error) {
	if len(stmts) == 0 {
		return false, nil, baseCompiler, baseHasLets, nil
	}
	lastPipeIdx, ok := probeReadOnlyScript(stmts, baseCompiler, e.catMgr.Latest())
	if !ok {
		return false, nil, baseCompiler, baseHasLets, nil
	}

	rtx, err := e.pager.BeginReadContext(ctx)
	if err != nil {
		return true, nil, baseCompiler, baseHasLets, NormalizeError(err)
	}
	cat, err := e.catMgr.CatalogForReadTx(ctx, rtx)
	if err != nil {
		_ = rtx.Close()
		return true, nil, baseCompiler, baseHasLets, NormalizeError(err)
	}

	runCompiler := baseCompiler.Clone()
	hasLets := baseHasLets
	var outRows *Rows
	for i, ps := range stmts {
		lowered, lerr := runCompiler.Lower(ps, cat)
		if lerr != nil {
			if outRows != nil {
				_ = outRows.Close()
			} else {
				_ = rtx.Close()
			}
			return true, nil, baseCompiler, baseHasLets, NormalizeQueryError(lerr, query)
		}
		switch s := lowered.(type) {
		case *ir.LetStmt:
			hasLets = true
		case *ir.PipelineStmt:
			isLastPipe := i == lastPipeIdx
			var onClose func() error
			if isLastPipe {
				onClose = rtx.Close
			}
			allowCache := !allowUnusedNamed && len(stmts) == 1 && !hasLets && !s.Pipeline.Explain
			r, rerr := e.execLoweredInReadTx(
				ctx, query, s, rtx, cat, onClose, pa,
				allowUnusedNamed, allowCache, wantRows, isLastPipe, usedNamed,
			)
			if rerr != nil {
				if outRows != nil {
					_ = outRows.Close()
				}
				if !isLastPipe {
					_ = rtx.Close()
				}
				return true, nil, baseCompiler, baseHasLets, rerr
			}
			if r != nil {
				outRows = r
			}
		}
	}
	return true, outRows, runCompiler, hasLets, nil
}

func (e *Engine) execAutocommitWriteSegment(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	segStart int,
	wantRows bool,
	latest *catalog.Catalog,
	preLowered ir.Statement,
	compiler *prql.Compiler,
	hasLets *bool,
	pa parsedArgs,
	allowBegin bool,
	usedNamed map[string]bool,
) (int, *Rows, ExecResult, *prql.Compiler, error) {
	if e.readOnly {
		return segStart, nil, ExecResult{}, nil, ErrReadOnly
	}
	segEnd := len(parsed)
	var segRows *Rows
	var segRes ExecResult
	var nextCompiler *prql.Compiler
	err := e.Update(ctx, func(wtx *WriteTx) error {
		segCompiler := compiler.Clone()
		var prevRows *Rows
		for k := segStart; k < len(parsed); k++ {
			var curLowered ir.Statement
			if k == segStart && preLowered != nil && wtx.wcat.Current() == latest {
				curLowered = preLowered
			} else {
				var lerr error
				curLowered, lerr = segCompiler.Lower(parsed[k], wtx.wcat.Current())
				if lerr != nil {
					if prevRows != nil {
						_ = prevRows.Close()
					}
					return NormalizeQueryError(lerr, query)
				}
			}
			switch s := curLowered.(type) {
			case *ir.LetStmt:
				if hasLets != nil {
					*hasLets = true
				}
				continue
			case *ir.ReleaseStmt:
				if prevRows != nil {
					_ = prevRows.Close()
				}
				return ErrTxState
			case *ir.BeginStmt:
				if !allowBegin {
					if prevRows != nil {
						_ = prevRows.Close()
					}
					return ErrTxState
				}
				segEnd = k
				segRows = prevRows
				nextCompiler = segCompiler
				return nil
			case *ir.VacuumStmt:
				segEnd = k
				segRows = prevRows
				nextCompiler = segCompiler
				return nil
			case *ir.AdminStmt:
				switch s.Kind {
				case "commit", "rollback", "savepoint", "rollback_to":
					if prevRows != nil {
						_ = prevRows.Close()
					}
					return ErrTxState
				default:
					segEnd = k
					segRows = prevRows
					nextCompiler = segCompiler
					return nil
				}
			}
			if prevRows != nil {
				_ = prevRows.Close()
				prevRows = nil
			}
			isLast := k == len(parsed)-1
			wantStmtRows := wantRows && isLast && (!allowBegin || curLowered.ReturnsRows())
			r, res, xerr := e.execLoweredInWriteTx(
				ctx, query, curLowered, pa, wtx.tx, wtx.wcat,
				wantStmtRows, true, len(parsed) > 1, false, usedNamed, false,
			)
			if xerr != nil {
				return xerr
			}
			segRes.RowsAffected += res.RowsAffected
			if res.LastInsertID != 0 {
				segRes.LastInsertID = res.LastInsertID
			}
			prevRows = r
		}
		segRows = prevRows
		nextCompiler = segCompiler
		return nil
	})
	if err != nil {
		if segRows != nil {
			_ = segRows.Close()
		}
		return segStart, nil, ExecResult{}, nil, err
	}
	return segEnd, segRows, segRes, nextCompiler, nil
}

func (e *Engine) execLoweredInReadTx(
	ctx context.Context,
	query string,
	s *ir.PipelineStmt,
	rtx pager.PageReader,
	cat *catalog.Catalog,
	onClose func() error,
	pa parsedArgs,
	allowUnusedNamed, allowCache, wantRows, isLast bool,
	usedNamed map[string]bool,
) (*Rows, error) {
	spec, err := collectStmtParams(s)
	if err != nil {
		if onClose != nil {
			_ = onClose()
		}
		return nil, err
	}
	if allowUnusedNamed && pa.isNamed {
		markUsedNamed(spec, usedNamed)
	}
	r, err := e.executePipelineStmt(
		ctx, query, s.Pipeline, filterNamedArgs(spec, pa, allowUnusedNamed),
		rtx, cat, nil, onClose, false, allowCache,
	)
	if err != nil {
		return nil, err
	}
	if !wantRows || !isLast {
		if derr := drainAndCloseRows(r); derr != nil {
			return nil, derr
		}
		return nil, nil
	}
	return r, nil
}

func (e *Engine) runStatelessAdmin(
	ctx context.Context,
	_ string,
	s *ir.AdminStmt,
	pa parsedArgs,
) (*Rows, ExecResult, error) {
	switch s.Kind {
	case "checkpoint":
		if e.readOnly {
			return nil, ExecResult{}, ErrReadOnly
		}
		if _, err := bindStmtParams(stmtParamSpec{}, pa, false); err != nil {
			return nil, ExecResult{}, err
		}
		if _, err := e.Checkpoint(ctx, pager.CheckpointPassive); err != nil {
			return nil, ExecResult{}, err
		}
		return nil, ExecResult{}, nil
	case "backup":
		dstPath := s.Name
		if s.ParamIndex > 0 {
			if s.ParamIndex > prql.MaxParamIndex {
				return nil, ExecResult{}, fmt.Errorf(
					"%w: backup parameter index $%d exceeds maximum %d",
					ErrInvalidArgument,
					s.ParamIndex,
					prql.MaxParamIndex,
				)
			}
			if !pa.isNamed && s.ParamIndex > len(pa.positional) {
				return nil, ExecResult{}, fmt.Errorf(
					"%w: query requires %d parameters, got %d",
					ErrInvalidArgument,
					s.ParamIndex,
					len(pa.positional),
				)
			}
			spec, serr := collectStmtParams(s)
			if serr != nil {
				return nil, ExecResult{}, serr
			}
			params, err := bindStmtParams(spec, pa, false)
			if err != nil {
				return nil, ExecResult{}, err
			}
			val := params[s.ParamIndex-1]
			if val.IsNull() || val.Type() != record.TypeText {
				return nil, ExecResult{}, fmt.Errorf(
					"%w: backup destination parameter must be text",
					ErrInvalidArgument,
				)
			}
			dstPath = val.Text()
		} else if _, err := bindStmtParams(stmtParamSpec{}, pa, false); err != nil {
			return nil, ExecResult{}, err
		}
		if err := e.Backup(ctx, dstPath); err != nil {
			return nil, ExecResult{}, err
		}
		return nil, ExecResult{}, nil
	default:
		return nil, ExecResult{}, ErrTxState
	}
}
