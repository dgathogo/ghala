// Package stmt implements transactional DML and DDL statement execution with
// internal auto-savepoints, WorkMem-bounded Halloween spooling, and per-column
// TOAST and B+Tree page reclamation.
package stmt

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

// MaxFKCascadeDepth bounds recursive ON DELETE CASCADE traversal depth.
const MaxFKCascadeDepth = 32

// Sentinel errors returned by internal/stmt.
var (
	ErrInvalidArgument     = errors.New("stmt: invalid argument")
	ErrUnimplemented       = errors.New("stmt: unimplemented statement")
	ErrStalePlan           = errors.New("stmt: compiled plan schema changed")
	ErrConstraintViolation = errors.New("stmt: constraint violation")
	ErrNotNullViolation    = fmt.Errorf("%w: %w", ErrConstraintViolation, record.ErrNullConstraint)
	ErrCheckViolation      = fmt.Errorf("%w: check constraint failed", ErrConstraintViolation)
	ErrForeignKeyViolation = fmt.Errorf("%w: foreign key constraint failed", ErrConstraintViolation)
	ErrUniqueViolation     = fmt.Errorf("%w: %w", ErrConstraintViolation, btree.ErrDuplicateKey)
	ErrNullConstraint      = record.ErrNullConstraint
	ErrNotFound            = catalog.ErrNotFound
)

var stmtSavepointSeq atomic.Uint64

// ExecResult summarizes the row mutation outcome of ExecuteDML.
// RowsAffected counts primary statement affected rows.
type ExecResult struct {
	RowsAffected int64
	LastInsertID int64
}

// FTSHooks provides optional full-text index maintenance callbacks for DML/DDL.
type FTSHooks interface {
	OnInsert(ctx context.Context, tbl *catalog.TableDef, rowKey int64, vals []record.Value) error
	OnUpdate(ctx context.Context, tbl *catalog.TableDef, rowKey int64, oldVals, newVals []record.Value) error
	OnDelete(ctx context.Context, tbl *catalog.TableDef, rowKey int64, oldVals []record.Value) error
	Flush(ctx context.Context, rw pager.PageReadWriter) error
	CreateTextIndex(
		ctx context.Context,
		rw pager.PageReadWriter,
		tbl *catalog.TableDef,
		stmt *prql.CreateIndexStmt,
	) (page.ID, error)
	DropTextIndex(ctx context.Context, rw pager.PageReadWriter, tidx *catalog.TextIndexDef) error
}

// StmtContext carries transactional storage, catalog, memory, parameter, VFS,
// and clock state for a single ExecuteDML or ExecuteDDL invocation.
//
//nolint:revive // matches statement context API naming
type StmtContext struct {
	RW            pager.PageReadWriter
	WCat          *catalog.WriteCatalog
	Mem           *exec.MemoryAccount
	Params        exec.Params
	VirtualTables exec.VirtualTableProvider
	FS            vfs.FS
	Now           time.Time
	MaxValueBytes uint32
	FTSHooks      FTSHooks
	Checks        *CheckCache
}

const maxStmtScratchCap = 64 << 10

func retainScratch(cur, next []byte) []byte {
	if cap(next) <= maxStmtScratchCap {
		return next
	}
	return cur
}

type execState struct {
	ctx           context.Context
	sctx          *StmtContext
	mem           *exec.MemoryAccount
	now           time.Time
	maxValueBytes uint32
	checkCache    map[string]cachedTableChecks
	fkCache       map[string][]incomingFK
	fts           *ftsStmtBuffer
	rowScratch    []byte
	encScratch    []byte
	keyScratch    []byte
	oldKeyScratch []byte
	incScratch    []byte
	oldIncScratch []byte
}

func validateAndInitState(ctx context.Context, sctx *StmtContext) (*execState, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sctx == nil || sctx.RW == nil || sctx.WCat == nil {
		return nil, ErrInvalidArgument
	}
	maxValBytes := sctx.MaxValueBytes
	if maxValBytes == 0 {
		maxValBytes = record.DefaultMaxValueBytes
	} else if maxValBytes > record.MaxAllowedValueBytes {
		return nil, fmt.Errorf(
			"%w: maxValueBytes %d exceeds %d",
			ErrInvalidArgument,
			maxValBytes,
			record.MaxAllowedValueBytes,
		)
	}
	mem := sctx.Mem
	if mem == nil {
		mem = exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil)
	}
	now := sctx.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	return &execState{
		ctx:           ctx,
		sctx:          sctx,
		mem:           mem,
		now:           now,
		maxValueBytes: maxValBytes,
	}, nil
}

func withStmtSavepoint(ctx context.Context, sctx *StmtContext, fn func(*execState) error) error {
	st, err := validateAndInitState(ctx, sctx)
	if err != nil {
		return err
	}
	defer func() {
		if st.fts != nil {
			st.fts.release()
		}
	}()

	sp := "__ghala_stmt_" + strconv.FormatUint(stmtSavepointSeq.Add(1), 10)
	if err := sctx.RW.Savepoint(st.ctx, sp); err != nil {
		return err
	}
	if sctx.WCat != nil {
		if err := sctx.WCat.Savepoint(sp); err != nil {
			cleanCtx := context.WithoutCancel(st.ctx)
			rbErr := sctx.RW.RollbackTo(cleanCtx, sp)
			relErr := sctx.RW.ReleaseSavepoint(sp)
			return errors.Join(err, rbErr, relErr)
		}
	}

	rollback := func(cause error) error {
		cleanCtx := context.WithoutCancel(st.ctx)
		var catRbErr, catRelErr error
		if sctx.WCat != nil {
			catRbErr = sctx.WCat.RollbackTo(sp)
			catRelErr = sctx.WCat.ReleaseSavepoint(sp)
		}
		rwRbErr := sctx.RW.RollbackTo(cleanCtx, sp)
		rwRelErr := sctx.RW.ReleaseSavepoint(sp)
		return errors.Join(cause, catRbErr, catRelErr, rwRbErr, rwRelErr)
	}

	if err := fn(st); err != nil {
		return rollback(err)
	}
	if err := sctx.RW.ReleaseSavepoint(sp); err != nil {
		return rollback(err)
	}
	if sctx.WCat != nil {
		if err := sctx.WCat.ReleaseSavepoint(sp); err != nil {
			return err
		}
	}
	return nil
}

// ExecuteDML executes a resolved DML statement inside an internal auto-savepoint.
func ExecuteDML(ctx context.Context, sctx *StmtContext, stmt prql.Statement) (exec.Operator, ExecResult, error) {
	if stmt == nil {
		return nil, ExecResult{}, ErrInvalidArgument
	}
	return executeDMLWithFn(ctx, sctx, func(st *execState) (exec.Operator, ExecResult, error) {
		switch s := stmt.(type) {
		case *prql.InsertStmt:
			return executeInsertWithPlan(st, s, nil)
		case *prql.UpdateStmt:
			return executeUpdateWithPlan(st, s, nil)
		case *prql.DeleteStmt:
			return executeDeleteWithPlan(st, s, nil)
		default:
			return nil, ExecResult{}, fmt.Errorf("%w: %T is not a DML statement", ErrInvalidArgument, stmt)
		}
	})
}

func executeDMLWithFn(
	ctx context.Context,
	sctx *StmtContext,
	run func(*execState) (exec.Operator, ExecResult, error),
) (exec.Operator, ExecResult, error) {
	var op exec.Operator
	var res ExecResult
	err := withStmtSavepoint(ctx, sctx, func(st *execState) error {
		var derr error
		op, res, derr = run(st)
		if derr != nil {
			if op != nil {
				_ = op.Close()
				op = nil
			}
			return derr
		}
		if st.sctx.FTSHooks != nil {
			if ferr := st.sctx.FTSHooks.Flush(st.ctx, st.sctx.RW); ferr != nil {
				if op != nil {
					_ = op.Close()
					op = nil
				}
				return ferr
			}
		} else if st.fts != nil {
			if ferr := st.fts.flush(st.ctx, st.sctx.RW); ferr != nil {
				if op != nil {
					_ = op.Close()
					op = nil
				}
				return ferr
			}
		}
		return nil
	})
	if err != nil {
		if op != nil {
			_ = op.Close()
		}
		return nil, ExecResult{}, err
	}
	return op, res, nil
}

// ExecuteDDL executes a resolved DDL statement inside an internal auto-savepoint.
func ExecuteDDL(ctx context.Context, sctx *StmtContext, stmt prql.Statement) error {
	if stmt == nil {
		return ErrInvalidArgument
	}
	return withStmtSavepoint(ctx, sctx, func(st *execState) error {
		return executeDDL(st, stmt)
	})
}

func wrapDuplicateErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, btree.ErrDuplicateKey) {
		return fmt.Errorf("%w: %w", ErrUniqueViolation, err)
	}
	return err
}
