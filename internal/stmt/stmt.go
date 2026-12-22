// Package stmt implements transactional DML and DDL statement execution with
// internal auto-savepoints, WorkMem-bounded Halloween spooling, and per-column
// TOAST and B+Tree page reclamation.
package stmt

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql/ir"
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
	ErrNoRecords           = errors.New("csv: no records")
	ErrConstraintViolation = errors.New("stmt: constraint violation")
	ErrNotNullViolation    = fmt.Errorf("%w: %w", ErrConstraintViolation, record.ErrNullConstraint)
	ErrCheckViolation      = fmt.Errorf("%w: check constraint failed", ErrConstraintViolation)
	ErrForeignKeyViolation = fmt.Errorf("%w: foreign key constraint failed", ErrConstraintViolation)
	ErrUniqueViolation     = fmt.Errorf("%w: %w", ErrConstraintViolation, btree.ErrDuplicateKey)
)

var stmtSavepointSeq atomic.Uint64

// ExecResult summarizes the row mutation outcome of ExecuteDML.
// RowsAffected counts primary statement affected rows.
type ExecResult struct {
	RowsAffected int64
	LastInsertID int64
}

// StmtContext carries transactional storage, catalog, memory, parameter, VFS,
// and clock state for a single ExecuteDML or ExecuteDDL invocation.
//
//nolint:revive // matches statement context API naming
type StmtContext struct {
	RW                pager.PageReadWriter
	WCat              *catalog.WriteCatalog
	Mem               *eval.MemoryAccount
	Params            eval.Params
	VirtualTables     exec.VirtualTableProvider
	FS                vfs.FS
	Now               time.Time
	MaxValueBytes     uint32
	Checks            *CheckCache
	SkipStmtSavepoint bool
}

const (
	maxStmtScratchCap      = 64 << 10
	maxStmtScratchSliceCap = 256
)

var execStatePool = sync.Pool{
	New: func() any { return &execState{} },
}

func retainScratch(cur, next []byte) []byte {
	if cap(next) <= maxStmtScratchCap {
		return next
	}
	return cur
}

type execState struct {
	ctx              context.Context
	sctx             *StmtContext
	mem              *eval.MemoryAccount
	now              time.Time
	maxValueBytes    uint32
	checkCache       map[string]cachedTableChecks
	fts              *ftsStmtBuffer
	evalCtx          eval.EvalContext
	rowScratch       []byte
	encScratch       []byte
	keyScratch       []byte
	oldKeyScratch    []byte
	incScratch       []byte
	oldIncScratch    []byte
	plainValsScratch []record.Value
	oldValsScratch   []record.Value
	assignedScratch  []bool
}

func acquireExecState() *execState {
	return execStatePool.Get().(*execState)
}

func releaseExecState(st *execState) {
	st.ctx = nil
	st.sctx = nil
	st.mem = nil
	st.now = time.Time{}
	st.maxValueBytes = 0
	st.checkCache = nil
	st.fts = nil
	st.evalCtx = eval.EvalContext{}
	if cap(st.rowScratch) > maxStmtScratchCap {
		st.rowScratch = nil
	} else {
		st.rowScratch = st.rowScratch[:0]
	}
	if cap(st.encScratch) > maxStmtScratchCap {
		st.encScratch = nil
	} else {
		st.encScratch = st.encScratch[:0]
	}
	if cap(st.keyScratch) > maxStmtScratchCap {
		st.keyScratch = nil
	} else {
		st.keyScratch = st.keyScratch[:0]
	}
	if cap(st.oldKeyScratch) > maxStmtScratchCap {
		st.oldKeyScratch = nil
	} else {
		st.oldKeyScratch = st.oldKeyScratch[:0]
	}
	if cap(st.incScratch) > maxStmtScratchCap {
		st.incScratch = nil
	} else {
		st.incScratch = st.incScratch[:0]
	}
	if cap(st.oldIncScratch) > maxStmtScratchCap {
		st.oldIncScratch = nil
	} else {
		st.oldIncScratch = st.oldIncScratch[:0]
	}
	if cap(st.plainValsScratch) > maxStmtScratchSliceCap {
		st.plainValsScratch = nil
	} else {
		clear(st.plainValsScratch[:cap(st.plainValsScratch)])
		st.plainValsScratch = st.plainValsScratch[:0]
	}
	if cap(st.oldValsScratch) > maxStmtScratchSliceCap {
		st.oldValsScratch = nil
	} else {
		clear(st.oldValsScratch[:cap(st.oldValsScratch)])
		st.oldValsScratch = st.oldValsScratch[:0]
	}
	if cap(st.assignedScratch) > maxStmtScratchSliceCap {
		st.assignedScratch = nil
	} else {
		st.assignedScratch = st.assignedScratch[:0]
	}
	execStatePool.Put(st)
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
		mem = eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	}
	now := sctx.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	st := acquireExecState()
	st.ctx = ctx
	st.sctx = sctx
	st.mem = mem
	st.now = now
	st.maxValueBytes = maxValBytes
	return st, nil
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
		releaseExecState(st)
	}()

	if sctx.SkipStmtSavepoint {
		return fn(st)
	}

	sp := "__ghala_stmt_" + strconv.FormatUint(stmtSavepointSeq.Add(1), 10)
	if err := sctx.RW.Savepoint(st.ctx, sp); err != nil {
		return err
	}
	if sctx.WCat != nil {
		if err := sctx.WCat.Savepoint(sp); err != nil {
			cleanCtx := context.WithoutCancel(st.ctx)
			rbErr := sctx.RW.RollbackTo(cleanCtx, sp)
			var relErr error
			if rbErr == nil {
				relErr = sctx.RW.ReleaseSavepoint(sp)
			}
			return errors.Join(err, rbErr, relErr)
		}
	}

	rollback := func(cause error) error {
		cleanCtx := context.WithoutCancel(st.ctx)
		var catRbErr, catRelErr error
		if sctx.WCat != nil {
			catRbErr = sctx.WCat.RollbackTo(sp)
			if catRbErr == nil {
				catRelErr = sctx.WCat.ReleaseSavepoint(sp)
			}
		}
		rwRbErr := sctx.RW.RollbackTo(cleanCtx, sp)
		var rwRelErr error
		if rwRbErr == nil {
			rwRelErr = sctx.RW.ReleaseSavepoint(sp)
		}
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

// ExecuteDML executes a resolved DML statement, wrapping it in an internal auto-savepoint unless sctx.SkipStmtSavepoint is set.
func ExecuteDML(ctx context.Context, sctx *StmtContext, stmt ir.Statement) (exec.Operator, ExecResult, error) {
	if stmt == nil {
		return nil, ExecResult{}, ErrInvalidArgument
	}
	return executeDMLWithFn(ctx, sctx, func(st *execState) (exec.Operator, ExecResult, error) {
		switch s := stmt.(type) {
		case *ir.InsertStmt:
			return executeInsertWithPlan(st, s, nil)
		case *ir.UpdateStmt:
			return executeUpdateWithPlan(st, s, nil)
		case *ir.DeleteStmt:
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
		if st.fts != nil {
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

// ExecuteDDL executes a resolved DDL statement, wrapping it in an internal auto-savepoint unless sctx.SkipStmtSavepoint is set.
func ExecuteDDL(ctx context.Context, sctx *StmtContext, stmt ir.Statement) error {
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
