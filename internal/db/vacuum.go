package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime/trace"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
	"ghala.dev/internal/vfs"
)

func (e *Engine) enterWrite(outerCtx, acqCtx context.Context) error {
	for {
		e.writeMu.Lock()
		if e.closed.Load() || e.closing {
			e.writeMu.Unlock()
			return ErrClosed
		}
		if !e.vacActive {
			e.activeWriters++
			e.writeMu.Unlock()
			return nil
		}
		if e.noBusyTimeout {
			e.writeMu.Unlock()
			if e.logger != nil && e.logger.Enabled(context.Background(), slog.LevelWarn) {
				e.logger.Warn("write lock contention", slog.String("reason", "vacuum"))
			}
			return fmt.Errorf("%w: write blocked by vacuum", ErrLocked)
		}
		ch := e.vacDoneCh
		e.writeMu.Unlock()
		if ch == nil {
			continue
		}
		var waitReg *trace.Region
		if trace.IsEnabled() {
			waitCtx := outerCtx
			if waitCtx == nil {
				waitCtx = context.Background()
			}
			waitReg = trace.StartRegion(waitCtx, "ghala.write_gate_wait")
		}
		select {
		case <-ch:
			if waitReg != nil {
				waitReg.End()
			}
		case <-acqCtx.Done():
			if waitReg != nil {
				waitReg.End()
			}
			if outerCtx != nil && outerCtx.Err() != nil {
				return outerCtx.Err()
			}
			e.telemetry.RecordGateBusy()
			return e.wrapWriteLockErr(acqCtx.Err())
		}
	}
}

func (e *Engine) leaveWrite() {
	e.writeMu.Lock()
	if e.activeWriters > 0 {
		e.activeWriters--
	}
	if e.activeWriters == 0 && e.writersZeroCh != nil {
		close(e.writersZeroCh)
		e.writersZeroCh = nil
	}
	e.writeMu.Unlock()
}

func (e *Engine) enterVacuum(ctx context.Context) error {
	for {
		e.writeMu.Lock()
		if e.closed.Load() || e.closing {
			e.writeMu.Unlock()
			return ErrClosed
		}
		if !e.vacActive {
			e.vacActive = true
			e.vacDoneCh = make(chan struct{})
			break
		}
		ch := e.vacDoneCh
		e.writeMu.Unlock()
		if ch == nil {
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	for {
		if e.closed.Load() || e.closing {
			e.writeMu.Unlock()
			e.leaveVacuum()
			return ErrClosed
		}
		if e.activeWriters == 0 {
			e.writeMu.Unlock()
			return nil
		}
		if e.writersZeroCh == nil {
			e.writersZeroCh = make(chan struct{})
		}
		ch := e.writersZeroCh
		e.writeMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			e.leaveVacuum()
			return ctx.Err()
		}
		e.writeMu.Lock()
	}
}

func (e *Engine) leaveVacuum() {
	e.writeMu.Lock()
	e.vacActive = false
	if e.vacDoneCh != nil {
		close(e.vacDoneCh)
		e.vacDoneCh = nil
	}
	e.writeMu.Unlock()
}

// rejectSymlinkOnOSFS refuses to operate on vacuum sidecar paths that are symlinks
// when backed by *vfs.OSFS. Leaf-only os.Lstat preserves symlinked parent directories
// such as /var -> /private/var on macOS.
func rejectSymlinkOnOSFS(fsys vfs.FS, paths ...string) error {
	if _, ok := fsys.(*vfs.OSFS); !ok {
		return nil
	}
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return NormalizeError(fmt.Errorf("stat vacuum file %q: %w", p, err))
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing symlink vacuum file %q", ErrInvalidArgument, p)
		}
	}
	return nil
}

// Vacuum online-compacts the database into a sidecar image without blocking concurrent readers,
// compacts FTS segments, eliminates free pages, rotates encryption salts, bumps SchemaEpoch,
// and swaps the live pager image while preserving advisory locks.
func (e *Engine) Vacuum(ctx context.Context) (vacErr error) {
	if err := e.checkOpen(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.readOnly {
		return ErrReadOnly
	}

	if trace.IsEnabled() {
		defer trace.StartRegion(ctx, "ghala.vacuum").End()
	}
	if err := e.enterVacuum(ctx); err != nil {
		return NormalizeError(err)
	}
	defer e.leaveVacuum()

	fsys := e.pager.FS()
	dbPath := e.pager.DBPath()
	if fsys == nil || dbPath == "" {
		return ErrReadOnly
	}

	ctx, lc := beginLifecycleTrace(ctx, e.traceHooks, e.now, "vacuum", "")
	defer func() {
		if lc != nil {
			lc.done(LifecycleDoneInfo{Err: vacErr})
		}
	}()
	start := e.now()
	buildPath := dbPath + pager.VacuumBuildSuffix
	buildWAL := buildPath + "-wal"
	tmpPath := dbPath + pager.VacuumTmpSuffix
	cleanupBuildOnly := func() {
		_ = fsys.Remove(buildPath)
		_ = fsys.Remove(buildWAL)
	}
	cleanupAll := func() {
		cleanupBuildOnly()
		_ = fsys.Remove(tmpPath)
	}
	// Acquire srcRtx BEFORE cleanupAll so a broken pager never unlinks a preserved .vacuum-tmp recovery image.
	srcRtx, err := e.pager.BeginReadContext(ctx)
	if err != nil {
		return NormalizeError(err)
	}
	defer func() {
		if srcRtx != nil {
			_ = srcRtx.Close()
		}
	}()

	if err := rejectSymlinkOnOSFS(fsys, buildPath, buildWAL, tmpPath); err != nil {
		return err
	}
	cleanupAll()

	srcCat, err := e.catMgr.CatalogForReadTx(ctx, srcRtx)
	if err != nil {
		return NormalizeError(err)
	}
	newEpoch := srcRtx.Superblock().SchemaEpoch + 1

	encKey := e.pager.CloneEncryptionKey()
	defer clear(encKey)

	bp, err := pager.Open(ctx, buildPath, pager.Options{
		FS:                    fsys,
		CacheSizeBytes:        e.cacheSizeBytes,
		EncryptionKey:         encKey,
		ReservedBytes:         e.pager.ReservedBytesPerPage(),
		Durability:            pager.DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		cleanupAll()
		return NormalizeError(err)
	}

	var committedCat *catalog.Catalog
	if uerr := bp.Update(ctx, func(dstRW pager.PageReadWriter) error {
		var cerr error
		committedCat, cerr = e.buildCompactedImage(ctx, srcRtx, srcCat, dstRW, newEpoch)
		return cerr
	}); uerr != nil {
		_ = bp.Close()
		cleanupAll()
		return NormalizeError(uerr)
	}

	// Close snapshot reader before ReplaceFromVacuumTemp drains readers.
	if err := srcRtx.Close(); err != nil {
		_ = bp.Close()
		cleanupAll()
		return NormalizeError(err)
	}
	srcRtx = nil

	if _, err := bp.Checkpoint(ctx, pager.CheckpointRestart); err != nil {
		_ = bp.Close()
		cleanupAll()
		return NormalizeError(err)
	}
	if err := bp.Close(); err != nil {
		cleanupAll()
		return NormalizeError(err)
	}
	if err := fsys.Remove(buildWAL); err != nil && !errors.Is(err, vfs.ErrNotExist) {
		cleanupAll()
		return NormalizeError(err)
	}
	if err := fsys.Rename(buildPath, tmpPath); err != nil {
		cleanupAll()
		return NormalizeError(err)
	}
	if err := fsys.SyncDir(vacuumParentDir(fsys, dbPath)); err != nil {
		cleanupAll()
		return NormalizeError(err)
	}

	if err := e.pager.ReplaceFromVacuumTemp(ctx, tmpPath); err != nil {
		// Preserve committed .vacuum-tmp whenever ErrPagerBroken indicates copy-back may have touched <db>.
		if errors.Is(err, pager.ErrPagerBroken) {
			cleanupBuildOnly()
		} else {
			cleanupAll()
			_ = fsys.SyncDir(vacuumParentDir(fsys, dbPath))
		}
		normErr := NormalizeError(err)
		return normErr
	}

	e.catMgr.Replace(committedCat)
	e.planCache.reset()
	e.ftsCache.Reset()
	e.batchMu.Lock()
	e.activeBatch = nil
	e.batchMu.Unlock()
	e.telemetry.RecordTxCommitted()
	lc.done(LifecycleDoneInfo{})
	lc = nil
	if e.logger != nil && e.logger.Enabled(ctx, slog.LevelInfo) {
		e.logger.InfoContext(ctx, "vacuum complete", slog.Duration("duration", e.now().Sub(start)))
	}
	return nil
}

func validateNoVacuumArgs(pa parsedArgs, multiStmt bool) error {
	if !pa.isNamed {
		if !multiStmt && len(pa.positional) > 0 {
			return fmt.Errorf("%w: unexpected parameter(s) for vacuum", ErrInvalidArgument)
		}
		return nil
	}
	vacPA := filterNamedArgs(stmtParamSpec{}, pa, multiStmt)
	_, err := bindStmtParams(stmtParamSpec{}, vacPA, false)
	return err
}

func vacuumParentDir(fsys vfs.FS, p string) string {
	if _, isOS := fsys.(*vfs.OSFS); isOS {
		return filepath.Dir(p)
	}
	return path.Dir(p)
}

func (e *Engine) buildCompactedImage(
	ctx context.Context,
	srcRtx pager.PageReader,
	srcCat *catalog.Catalog,
	dstRW pager.PageReadWriter,
	newEpoch uint64,
) (*catalog.Catalog, error) {
	builder := catalog.BuilderFromCatalog(srcCat, newEpoch)
	builder.SetSchemaRoot(0)

	seqWMs, err := catalog.ReadAllSequenceWatermarks(ctx, srcRtx)
	if err != nil {
		return nil, err
	}
	for _, tbl := range srcCat.Tables() {
		if err := e.vacuumCopyTable(ctx, srcRtx, dstRW, tbl, seqWMs, builder); err != nil {
			return nil, err
		}
	}

	newCat, err := builder.Build()
	if err != nil {
		return nil, err
	}
	dstMgr := &catalog.Manager{}
	return dstMgr.PersistCatalog(ctx, dstRW, newCat)
}

func (e *Engine) vacuumCopyTable(
	ctx context.Context,
	srcRtx pager.PageReader,
	dstRW pager.PageReadWriter,
	tbl *catalog.TableDef,
	seqWMs map[string]int64,
	builder *catalog.Builder,
) error {
	recSchema := tbl.RecordSchema()
	srcTbl := btree.Table{Root: tbl.RootPageID, MaxValueBytes: e.maxValueBytes}
	tblLoader, err := btree.NewTableBulkLoader(ctx, dstRW, btree.BulkLoadOptions{MaxValueBytes: e.maxValueBytes})
	if err != nil {
		return err
	}
	abortTbl := true
	defer func() {
		if abortTbl {
			_ = tblLoader.Close()
		}
	}()

	cur, err := srcTbl.OpenCursor(ctx, srcRtx)
	if err != nil {
		return err
	}
	defer func() { _ = cur.Close() }()

	ok, err := cur.First(ctx)
	if err != nil {
		return err
	}
	for ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		rk := cur.Key()
		rawRow, verr := cur.Value(ctx)
		if verr != nil {
			return verr
		}
		toasts, terr := record.InspectToastPointers(rawRow, recSchema)
		if terr != nil {
			return terr
		}

		dstRow := rawRow
		if len(toasts) > 0 {
			decoded, derr := record.DecodeRowWithTOAST(ctx, srcRtx, rawRow, recSchema, e.maxValueBytes)
			if derr != nil {
				return derr
			}
			dstRow, _, derr = record.EncodeRowWithTOASTLimitTo(
				ctx, dstRW, recSchema, decoded, record.DefaultInlineTargetBytes, e.maxValueBytes, nil,
			)
			if derr != nil {
				return derr
			}
		}

		if err := tblLoader.Add(ctx, rk, dstRow); err != nil {
			return err
		}
		ok, err = cur.Next(ctx)
		if err != nil {
			return err
		}
	}
	if err := cur.Close(); err != nil {
		return err
	}

	newTbl, err := tblLoader.Finish(ctx)
	if err != nil {
		return err
	}
	abortTbl = false

	for _, tidx := range tbl.TextIndexes {
		newManifestID, ferr := ftsindex.CopyCompacted(ctx, srcRtx, tidx.RootPageID, dstRW)
		if ferr != nil {
			return ferr
		}
		builder.UpdateTextIndexRoot(tbl.Name, tidx.Name, newManifestID)
	}

	for _, idx := range tbl.Indexes {
		newRoot, ierr := vacuumCopyIndex(ctx, srcRtx, dstRW, idx, e.maxValueBytes)
		if ierr != nil {
			return ierr
		}
		builder.UpdateIndexRoot(tbl.Name, idx.Name, newRoot)
	}

	seqVal := tbl.SequenceVal
	if wm, hasWM := seqWMs[strings.ToLower(tbl.Name)]; hasWM && wm > seqVal {
		seqVal = wm
	}
	builder.UpdateTable(tbl.Name, newTbl.Root, seqVal)
	return nil
}

func vacuumCopyIndex(
	ctx context.Context,
	srcRtx pager.PageReader,
	dstRW pager.PageReadWriter,
	idx catalog.IndexDef,
	maxValBytes uint32,
) (page.ID, error) {
	srcIdx := btree.Index{Root: idx.RootPageID, Unique: idx.Unique, MaxValueBytes: maxValBytes}
	cur, err := srcIdx.OpenCursor(ctx, srcRtx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = cur.Close() }()

	loader, err := btree.NewIndexBulkLoader(ctx, dstRW, idx.Unique, btree.BulkLoadOptions{MaxValueBytes: maxValBytes})
	if err != nil {
		return 0, err
	}
	abort := true
	defer func() {
		if abort {
			_ = loader.Close()
		}
	}()

	ok, err := cur.First(ctx)
	if err != nil {
		return 0, err
	}
	for ok {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var incBytes []byte
		if len(idx.Include) > 0 {
			incBytes, err = cur.Include(ctx)
			if err != nil {
				return 0, err
			}
		}
		if err := loader.Add(ctx, cur.Key(), cur.HasNull(), cur.RowKey(), incBytes); err != nil {
			return 0, err
		}
		ok, err = cur.Next(ctx)
		if err != nil {
			return 0, err
		}
	}
	if err := cur.Close(); err != nil {
		return 0, err
	}

	built, err := loader.Finish(ctx)
	if err != nil {
		return 0, err
	}
	abort = false
	return built.Root, nil
}
