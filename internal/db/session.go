package db

import (
	"context"
	"sync"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
)

// Session tracks persistent `let` bindings and interactive transaction state
// across multiple PRQL Execute calls.
type Session struct {
	mu         sync.Mutex
	engine     *Engine
	compiler   *prql.Compiler
	hasLets    bool
	wtx        *WriteTx
	rtx        *ReadTx
	activeRows *Rows
	closed     bool
}

// NewSession creates a stateful session tracking `let` bindings and interactive transactions.
func (e *Engine) NewSession() *Session {
	return &Session{
		engine:   e,
		compiler: prql.NewCompiler(),
	}
}

// InTx reports whether the session currently has an open transaction and whether it is read-only.
func (s *Session) InTx() (inTx, readOnly bool) {
	if s == nil {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wtx != nil {
		return true, false
	}
	if s.rtx != nil {
		return true, true
	}
	return false, false
}

// Close rolls back any dangling transaction and closes the session.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	var firstErr error
	if s.activeRows != nil {
		if err := s.activeRows.Close(); err != nil {
			firstErr = err
		}
		s.activeRows = nil
	}
	if s.wtx != nil {
		if err := s.wtx.Rollback(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.wtx = nil
	}
	if s.rtx != nil {
		if err := s.rtx.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.rtx = nil
	}
	return firstErr
}

// Execute runs one or more PRQL statements in the session's environment and transaction state.
func (s *Session) Execute(
	ctx context.Context,
	query string,
	args ...any,
) (rowsOut *Rows, resOut ExecResult, errOut error) {
	if s == nil || s.engine == nil {
		return nil, ExecResult{}, ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, ExecResult{}, ErrClosed
	}
	if err := s.engine.checkOpen(); err != nil {
		return nil, ExecResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qStart, qTrack := s.engine.startQueryLogTimer(ctx)
	ctx, qt := s.engine.beginQueryTrace(
		ctx, query, "exec", s.rtx != nil || s.engine.readOnly, false, s.wtx != nil || s.rtx != nil,
	)
	defer func() {
		s.engine.finishQueryMetric(ctx, qStart, qTrack, query, errOut)
		if rowsOut != nil && errOut == nil {
			qt.finishQuery(rowsOut, nil)
		} else {
			qt.finishExec(nil, errOut)
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, ExecResult{}, err
	}
	if s.activeRows != nil {
		_ = s.activeRows.Close()
		s.activeRows = nil
	}

	pa, err := parseArgs(args)
	if err != nil {
		return nil, ExecResult{}, err
	}

	if s.wtx == nil && s.rtx == nil && !s.hasLets {
		if rows, res, hit, cerr := s.engine.tryExecuteCached(ctx, query, pa, true); hit || cerr != nil {
			qt.setCacheHit(hit)
			if cerr == nil && rows != nil {
				s.activeRows = rows
			}
			return rows, res, cerr
		}
	}

	parsed, err := prql.ParseStatements(query)
	if err != nil {
		return nil, ExecResult{}, NormalizeQueryError(err, query)
	}
	if len(parsed) == 0 {
		return nil, ExecResult{}, nil
	}

	prevCompiler := s.compiler.Clone()
	prevHasLets := s.hasLets
	rows, res, err := s.executeParsed(ctx, query, parsed, pa)
	if err != nil {
		s.compiler = prevCompiler
		s.hasLets = prevHasLets
		return nil, ExecResult{}, err
	}
	return rows, res, nil
}

func (s *Session) executeParsed(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	pa parsedArgs,
) (*Rows, ExecResult, error) {
	var totalRes ExecResult
	var lastRows *Rows
	usedNamed := make(map[string]bool)
	multiStmt := len(parsed) > 1

	idx := 0
	for idx < len(parsed) {
		if err := ctx.Err(); err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, err
		}

		if s.wtx != nil {
			nextIdx, r, res, err := s.stepInWriteTx(ctx, query, parsed, idx, pa, multiStmt, usedNamed)
			if err != nil {
				if lastRows != nil {
					_ = lastRows.Close()
				}
				return nil, ExecResult{}, err
			}
			if lastRows != nil {
				_ = lastRows.Close()
			}
			lastRows = r
			totalRes.RowsAffected += res.RowsAffected
			if res.LastInsertID != 0 {
				totalRes.LastInsertID = res.LastInsertID
			}
			idx = nextIdx
			continue
		}

		if s.rtx != nil {
			nextIdx, r, err := s.stepInReadTx(ctx, query, parsed, idx, pa, multiStmt, usedNamed)
			if err != nil {
				if lastRows != nil {
					_ = lastRows.Close()
				}
				return nil, ExecResult{}, err
			}
			if lastRows != nil {
				_ = lastRows.Close()
			}
			lastRows = r
			idx = nextIdx
			continue
		}

		nextIdx, r, res, err := s.stepIdle(ctx, query, parsed, idx, pa, multiStmt, usedNamed)
		if err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, err
		}
		if lastRows != nil {
			_ = lastRows.Close()
		}
		lastRows = r
		totalRes.RowsAffected += res.RowsAffected
		if res.LastInsertID != 0 {
			totalRes.LastInsertID = res.LastInsertID
		}
		idx = nextIdx
	}

	if multiStmt && pa.isNamed {
		if err := validateNamedArgsUsed(pa, usedNamed); err != nil {
			if lastRows != nil {
				_ = lastRows.Close()
			}
			return nil, ExecResult{}, err
		}
	}
	if lastRows != nil {
		s.activeRows = lastRows
	}
	return lastRows, totalRes, nil
}

func (s *Session) stepInWriteTx(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	idx int,
	pa parsedArgs,
	multiStmt bool,
	usedNamed map[string]bool,
) (int, *Rows, ExecResult, error) {
	lowered, err := s.compiler.Lower(parsed[idx], s.wtx.wcat.Current())
	if err != nil {
		return idx, nil, ExecResult{}, NormalizeQueryError(err, query)
	}
	switch st := lowered.(type) {
	case *prql.LetStmt:
		s.hasLets = true
		return idx + 1, nil, ExecResult{}, nil
	case *prql.BeginStmt:
		return idx, nil, ExecResult{}, ErrTxState
	case *prql.VacuumStmt:
		return idx, nil, ExecResult{}, ErrTxState
	case *prql.ReleaseStmt:
		if err := s.wtx.ReleaseSavepoint(st.Name); err != nil {
			return idx, nil, ExecResult{}, err
		}
		return idx + 1, nil, ExecResult{}, nil
	case *prql.AdminStmt:
		switch st.Kind {
		case "commit":
			if err := s.wtx.Commit(ctx); err != nil {
				return idx, nil, ExecResult{}, err
			}
			s.wtx = nil
			return idx + 1, nil, ExecResult{}, nil
		case "rollback":
			if err := s.wtx.Rollback(); err != nil {
				return idx, nil, ExecResult{}, err
			}
			s.wtx = nil
			return idx + 1, nil, ExecResult{}, nil
		case "savepoint":
			if err := s.wtx.Savepoint(ctx, st.Name); err != nil {
				return idx, nil, ExecResult{}, err
			}
			return idx + 1, nil, ExecResult{}, nil
		case "rollback_to":
			if err := s.wtx.RollbackTo(ctx, st.Name); err != nil {
				return idx, nil, ExecResult{}, err
			}
			return idx + 1, nil, ExecResult{}, nil
		default:
			return idx, nil, ExecResult{}, ErrTxState
		}
	}

	isLast := idx == len(parsed)-1
	r, res, err := s.engine.execLoweredInWriteTx(
		ctx, query, lowered, pa, s.wtx.tx, s.wtx.wcat,
		isLast, false, multiStmt, !multiStmt && !s.hasLets, usedNamed,
	)
	if err != nil {
		return idx, nil, ExecResult{}, err
	}
	return idx + 1, r, res, nil
}

func (s *Session) stepInReadTx(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	idx int,
	pa parsedArgs,
	multiStmt bool,
	usedNamed map[string]bool,
) (int, *Rows, error) {
	lowered, err := s.compiler.Lower(parsed[idx], s.rtx.cat)
	if err != nil {
		return idx, nil, NormalizeQueryError(err, query)
	}
	switch st := lowered.(type) {
	case *prql.LetStmt:
		s.hasLets = true
		return idx + 1, nil, nil
	case *prql.BeginStmt, *prql.ReleaseStmt, *prql.VacuumStmt:
		return idx, nil, ErrTxState
	case *prql.AdminStmt:
		switch st.Kind {
		case "commit", "rollback":
			err := s.rtx.Close()
			s.rtx = nil
			return idx + 1, nil, err
		case "savepoint", "rollback_to", "backup":
			return idx, nil, ErrTxState
		default:
			return idx, nil, ErrReadOnly
		}
	case *prql.PipelineStmt:
		spec := collectStmtParams(st)
		if multiStmt && pa.isNamed {
			markUsedNamed(spec, usedNamed)
		}
		isLast := idx == len(parsed)-1
		r, err := s.engine.executePipelineStmt(
			ctx, query, st.Pipeline, filterNamedArgs(spec, pa, multiStmt),
			s.rtx.tx, s.rtx.cat, nil, nil, !isLast, false,
		)
		if err != nil {
			return idx, nil, err
		}
		if !isLast {
			return idx + 1, nil, drainAndCloseRows(r)
		}
		return idx + 1, r, nil
	default:
		return idx, nil, ErrReadOnly
	}
}

func (s *Session) stepIdle(
	ctx context.Context,
	query string,
	parsed []prql.ParsedStatement,
	idx int,
	pa parsedArgs,
	multiStmt bool,
	usedNamed map[string]bool,
) (int, *Rows, ExecResult, error) {
	latest := s.engine.catMgr.Latest()
	lowered, err := s.compiler.Lower(parsed[idx], latest)
	if err != nil {
		return idx, nil, ExecResult{}, NormalizeQueryError(err, query)
	}

	switch st := lowered.(type) {
	case *prql.LetStmt:
		s.hasLets = true
		return idx + 1, nil, ExecResult{}, nil
	case *prql.BeginStmt:
		if st.ReadOnly {
			rtx, err := s.engine.BeginRead(ctx)
			if err != nil {
				return idx, nil, ExecResult{}, err
			}
			s.rtx = rtx
		} else {
			wtx, err := s.engine.BeginWrite(ctx)
			if err != nil {
				return idx, nil, ExecResult{}, err
			}
			s.wtx = wtx
		}
		return idx + 1, nil, ExecResult{}, nil
	case *prql.ReleaseStmt:
		return idx, nil, ExecResult{}, ErrTxState
	case *prql.VacuumStmt:
		if err := validateNoVacuumArgs(pa, multiStmt); err != nil {
			return idx, nil, ExecResult{}, err
		}
		if err := s.engine.Vacuum(ctx); err != nil {
			return idx, nil, ExecResult{}, err
		}
		return idx + 1, nil, ExecResult{}, nil
	case *prql.AdminStmt:
		spec := collectStmtParams(st)
		if multiStmt && pa.isNamed {
			markUsedNamed(spec, usedNamed)
		}
		r, res, aerr := s.engine.runStatelessAdmin(ctx, query, st, filterNamedArgs(spec, pa, multiStmt))
		if aerr != nil {
			return idx, nil, ExecResult{}, aerr
		}
		return idx + 1, r, res, nil
	case *prql.PipelineStmt:
		if handled, rRows, nextComp, nextHasLets, rErr := s.engine.tryRunReadOnlyScript(
			ctx, query, parsed[idx:], s.compiler, s.hasLets, pa, true, multiStmt, usedNamed,
		); handled {
			if rErr != nil {
				return idx, nil, ExecResult{}, rErr
			}
			s.compiler = nextComp
			s.hasLets = nextHasLets
			return len(parsed), rRows, ExecResult{}, nil
		}
	}

	// Single DDL/DML statement when idle (and last in script): use group-commit Engine.Update.
	if idx == len(parsed)-1 {
		if s.engine.readOnly {
			return idx, nil, ExecResult{}, ErrReadOnly
		}
		var outRows *Rows
		var outRes ExecResult
		err := s.engine.Update(ctx, func(wtx *WriteTx) error {
			curLowered := lowered
			if wtx.wcat.Current() != latest {
				var lerr error
				curLowered, lerr = s.compiler.Lower(parsed[idx], wtx.wcat.Current())
				if lerr != nil {
					return NormalizeQueryError(lerr, query)
				}
			}
			var xerr error
			outRows, outRes, xerr = s.engine.execLoweredInWriteTx(
				ctx, query, curLowered, pa, wtx.tx, wtx.wcat,
				curLowered.ReturnsRows(), true, multiStmt, !multiStmt && !s.hasLets, usedNamed,
			)
			return xerr
		})
		if err != nil {
			if outRows != nil {
				_ = outRows.Close()
			}
			return idx, nil, ExecResult{}, err
		}
		return idx + 1, outRows, outRes, nil
	}

	// Multi-statement idle segment: run atomically in Engine.Update until tx-control or admin boundary.
	if s.engine.readOnly {
		return idx, nil, ExecResult{}, ErrReadOnly
	}
	segEnd := len(parsed)
	var segRows *Rows
	var segRes ExecResult
	err = s.engine.Update(ctx, func(wtx *WriteTx) error {
		var prevRows *Rows
		for k := idx; k < len(parsed); k++ {
			var curLowered prql.Statement
			if k == idx && wtx.wcat.Current() == latest {
				curLowered = lowered
			} else {
				var lerr error
				curLowered, lerr = s.compiler.Lower(parsed[k], wtx.wcat.Current())
				if lerr != nil {
					if prevRows != nil {
						_ = prevRows.Close()
					}
					return NormalizeQueryError(lerr, query)
				}
			}
			switch st := curLowered.(type) {
			case *prql.LetStmt:
				s.hasLets = true
				continue
			case *prql.ReleaseStmt:
				if prevRows != nil {
					_ = prevRows.Close()
				}
				return ErrTxState
			case *prql.VacuumStmt:
				segEnd = k
				segRows = prevRows
				return nil
			case *prql.BeginStmt:
				segEnd = k
				segRows = prevRows
				return nil
			case *prql.AdminStmt:
				switch st.Kind {
				case "commit", "rollback", "savepoint", "rollback_to":
					if prevRows != nil {
						_ = prevRows.Close()
					}
					return ErrTxState
				default:
					segEnd = k
					segRows = prevRows
					return nil
				}
			}
			if prevRows != nil {
				_ = prevRows.Close()
				prevRows = nil
			}
			isLast := k == len(parsed)-1
			r, res, xerr := s.engine.execLoweredInWriteTx(
				ctx, query, curLowered, pa, wtx.tx, wtx.wcat,
				isLast && curLowered.ReturnsRows(), true, true, false, usedNamed,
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
		return nil
	})
	if err != nil {
		if segRows != nil {
			_ = segRows.Close()
		}
		return idx, nil, ExecResult{}, err
	}
	return segEnd, segRows, segRes, nil
}

// Compile-time interface sanity check.
var (
	_ exec.Operator    = exec.Operator(nil)
	_ pager.PageReader = pager.PageReader(nil)
)
