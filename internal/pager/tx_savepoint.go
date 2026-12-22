package pager

import (
	"context"
	"fmt"
	"slices"

	"ghala.dev/internal/page"
)

func (tx *WriteTx) allocUndoBuf() *page.Buffer {
	if n := len(tx.undoFree); n > 0 {
		b := tx.undoFree[n-1]
		tx.undoFree[n-1] = nil
		tx.undoFree = tx.undoFree[:n-1]
		return b
	}
	return new(page.Buffer)
}

const maxFreeBeforeMaps = 8

func (tx *WriteTx) allocBeforeMap() map[page.ID]*page.Buffer {
	if n := len(tx.freeBeforeMaps); n > 0 {
		m := tx.freeBeforeMaps[n-1]
		tx.freeBeforeMaps[n-1] = nil
		tx.freeBeforeMaps = tx.freeBeforeMaps[:n-1]
		return m
	}
	return make(map[page.ID]*page.Buffer)
}

func (tx *WriteTx) freeBeforeMap(m map[page.ID]*page.Buffer) {
	if m == nil {
		return
	}
	clear(m)
	if len(tx.freeBeforeMaps) < maxFreeBeforeMaps {
		tx.freeBeforeMaps = append(tx.freeBeforeMaps, m)
	}
}

func (tx *WriteTx) freeUndoBuf(b *page.Buffer) {
	if b == nil {
		return
	}
	if len(tx.undoFree) < 16 {
		tx.undoFree = append(tx.undoFree, b)
	}
}

func (tx *WriteTx) recordFirstDirty(id page.ID) {
	if tx.firstDirtyGen == nil {
		tx.firstDirtyGen = make(map[page.ID]uint64)
	}
	if _, ok := tx.firstDirtyGen[id]; !ok {
		tx.firstDirtyGen[id] = tx.curGen
	}
}

func (tx *WriteTx) needsBeforeImage(id page.ID) bool {
	if len(tx.savepoints) == 0 || tx.firstDirtyGen == nil {
		return false
	}
	gen, ok := tx.firstDirtyGen[id]
	if !ok {
		return false
	}
	top := &tx.savepoints[len(tx.savepoints)-1]
	if gen > top.savedGen {
		return false
	}
	return top.beforeImages[id] == nil
}

func (tx *WriteTx) captureHookFor(id page.ID) func(*page.Buffer) {
	if !tx.needsBeforeImage(id) {
		return nil
	}
	return func(src *page.Buffer) {
		tx.captureBeforeImage(id, src)
	}
}

func (tx *WriteTx) captureBeforeImage(id page.ID, src *page.Buffer) {
	if len(tx.savepoints) == 0 || src == nil {
		return
	}
	top := &tx.savepoints[len(tx.savepoints)-1]
	if top.beforeImages == nil {
		top.beforeImages = tx.allocBeforeMap()
	}
	if top.beforeImages[id] != nil {
		return
	}
	buf := tx.allocUndoBuf()
	*buf = *src
	top.beforeImages[id] = buf
	tx.undoCount++
}

func (tx *WriteTx) ensureBeforeImage(ctx context.Context, id page.ID) error {
	if !tx.needsBeforeImage(id) {
		return nil
	}
	v, err := tx.ReadPage(ctx, id)
	if err != nil {
		return err
	}
	tx.captureBeforeImage(id, v.h.buf)
	v.Release()
	return nil
}

func (tx *WriteTx) clearAllUndoState() {
	for i := range tx.savepoints {
		for pid, buf := range tx.savepoints[i].beforeImages {
			tx.freeUndoBuf(buf)
			delete(tx.savepoints[i].beforeImages, pid)
		}
		tx.savepoints[i].beforeImages = nil
	}
	clear(tx.freeBeforeMaps)
	tx.freeBeforeMaps = nil
	tx.undoCount = 0
	clear(tx.firstDirtyGen)
}

func (tx *WriteTx) lastSpilledLSN(id page.ID) uint64 {
	indices := tx.txSlots[id]
	if len(indices) == 0 {
		return 0
	}
	return tx.walRecords[indices[len(indices)-1]].lsn
}

// Savepoint records a named rollback point without eagerly flushing dirty pages to WAL.
func (tx *WriteTx) Savepoint(ctx context.Context, name string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := tx.checkActive(); err != nil {
		return err
	}
	if tx.PinnedCount() > 0 {
		return ErrPinnedPages
	}
	if err := tx.spillIfUndoBudgetExceeded(ctx); err != nil {
		return err
	}
	savedGen := tx.curGen
	tx.curGen++
	tx.savepoints = append(tx.savepoints, savepointRec{
		name:            name,
		savedGen:        savedGen,
		targetLSN:       tx.nextLSN - 1,
		walOffset:       tx.walWriteOffset,
		walRecLen:       len(tx.walRecords),
		meta:            tx.meta,
		onCommitLen:     len(tx.onCommitFns),
		beforeCommitLen: len(tx.beforeCommitFns),
		rollbackFnLen:   len(tx.rollbackFns),
		freelistOpsLen:  len(tx.freelistOps),
	})
	return nil
}

func (tx *WriteTx) spillIfUndoBudgetExceeded(ctx context.Context) error {
	limit := max(tx.pager.pool.maxDirtyFrames, 128)
	if tx.undoCount < limit {
		return nil
	}
	if err := tx.pager.pool.flushAllDirty(ctx, tx.id); err != nil {
		return err
	}
	for i := range tx.walRecords {
		if tx.walRecords[i].torn {
			return ErrCorruptWAL
		}
	}
	return nil
}

// RollbackTo reverts transaction state back to the most recent savepoint named name.
func (tx *WriteTx) RollbackTo(ctx context.Context, name string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := tx.checkActive(); err != nil {
		return err
	}
	if tx.PinnedCount() > 0 {
		return ErrPinnedPages
	}

	spIdx := -1
	for i, sp := range slices.Backward(tx.savepoints) {
		if sp.internal {
			break
		}
		if sp.name == name {
			spIdx = i
			break
		}
	}
	if spIdx < 0 {
		return ErrNoSuchSavepoint
	}
	return tx.rollbackToSavepointIdx(ctx, spIdx)
}

func (tx *WriteTx) pushInternalSavepoint(ctx context.Context) (int, error) {
	if err := tx.spillIfUndoBudgetExceeded(ctx); err != nil {
		return -1, err
	}
	savedGen := tx.curGen
	tx.curGen++
	spIdx := len(tx.savepoints)
	tx.savepoints = append(tx.savepoints, savepointRec{
		internal:        true,
		savedGen:        savedGen,
		targetLSN:       tx.nextLSN - 1,
		walOffset:       tx.walWriteOffset,
		walRecLen:       len(tx.walRecords),
		meta:            tx.meta,
		onCommitLen:     len(tx.onCommitFns),
		beforeCommitLen: len(tx.beforeCommitFns),
		rollbackFnLen:   len(tx.rollbackFns),
		freelistOpsLen:  len(tx.freelistOps),
	})
	return spIdx, nil
}

func (tx *WriteTx) promoteSavepointsFrom(startIdx int) {
	var parent *savepointRec
	if startIdx > 0 {
		parent = &tx.savepoints[startIdx-1]
	}
	for k := startIdx; k < len(tx.savepoints); k++ {
		sp := &tx.savepoints[k]
		for pid, buf := range sp.beforeImages {
			tx.undoCount--
			if parent != nil {
				if gen, ok := tx.firstDirtyGen[pid]; ok && gen <= parent.savedGen {
					if parent.beforeImages == nil {
						parent.beforeImages = tx.allocBeforeMap()
					}
					if parent.beforeImages[pid] == nil {
						parent.beforeImages[pid] = buf
						tx.undoCount++
						continue
					}
				}
			}
			tx.freeUndoBuf(buf)
		}
		tx.freeBeforeMap(sp.beforeImages)
		sp.beforeImages = nil
	}
	rbStart := tx.savepoints[startIdx].rollbackFnLen
	tx.savepoints = tx.savepoints[:startIdx]
	if parent == nil && rbStart < len(tx.rollbackFns) {
		clear(tx.rollbackFns[rbStart:])
		tx.rollbackFns = tx.rollbackFns[:rbStart]
	}
}

func (tx *WriteTx) popInternalSavepoint(spIdx int) {
	if spIdx >= 0 && spIdx < len(tx.savepoints) {
		tx.promoteSavepointsFrom(spIdx)
	}
}

func (tx *WriteTx) rollbackToInternalSavepoint(spIdx int) error {
	if err := tx.rollbackToSavepointIdx(context.Background(), spIdx); err != nil {
		return err
	}
	tx.popInternalSavepoint(spIdx)
	return nil
}

func (tx *WriteTx) rollbackToSavepointIdx(ctx context.Context, spIdx int) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	sp := tx.savepoints[spIdx]

	// 1. Collect earliest beforeImages across spIdx..top for pages born at or before sp.savedGen.
	var restored map[page.ID]*page.Buffer
	for k := len(tx.savepoints) - 1; k >= spIdx; k-- {
		for pid, buf := range tx.savepoints[k].beforeImages {
			tx.undoCount--
			if gen, ok := tx.firstDirtyGen[pid]; ok && gen <= sp.savedGen {
				if restored == nil {
					restored = tx.allocBeforeMap()
				}
				if prev, exists := restored[pid]; exists {
					tx.freeUndoBuf(prev)
				}
				restored[pid] = buf
			} else {
				tx.freeUndoBuf(buf)
			}
		}
		tx.freeBeforeMap(tx.savepoints[k].beforeImages)
		tx.savepoints[k].beforeImages = nil
	}
	tx.savepoints = tx.savepoints[:spIdx+1]
	// sp.savedGen remains valid if caller mutates and calls RollbackTo(spIdx) again,
	// because tx.curGen > sp.savedGen and Step 4 removes all gen > sp.savedGen.
	savedGen := sp.savedGen
	// Undo state is now mutated; ignore caller cancellation for remaining rollback I/O.
	opCtx := context.Background()
	if ctx != nil {
		opCtx = context.WithoutCancel(ctx)
	}

	// 2. Preserve any pre-savepoint dirty page spilled and evicted during the rolled-back savepoint
	// BEFORE truncating WAL records past sp.walRecLen.
	if sp.walRecLen < len(tx.walRecords) {
		type evictedRec struct {
			lsn uint64
			off int64
		}
		var needReload map[page.ID]evictedRec
		for i := sp.walRecLen; i < len(tx.walRecords); i++ {
			rec := tx.walRecords[i]
			pid := rec.pageID
			if pid < 1 {
				continue
			}
			if gen, ok := tx.firstDirtyGen[pid]; !ok || gen > savedGen {
				continue
			}
			if restored != nil && restored[pid] != nil {
				continue
			}
			if tx.pager.pool.hasDirtySlot(tx.id, pid) {
				continue
			}
			if needReload == nil {
				needReload = make(map[page.ID]evictedRec)
			}
			needReload[pid] = evictedRec{lsn: rec.lsn, off: rec.walOffset}
		}
		for pid, rec := range needReload {
			buf := tx.allocUndoBuf()
			if err := tx.loadFromWALOrBuf(opCtx, pid, rec.lsn, rec.off, buf); err != nil {
				tx.freeUndoBuf(buf)
				for _, b := range restored {
					tx.freeUndoBuf(b)
				}
				dirtyPages := tx.dirtyPageCount()
				broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
				tx.pager.fenceBroken(broken)
				tx.clearAllUndoState()
				tx.pager.pool.discardDirtySlots(tx.id)
				tx.finishRolledBack(dirtyPages, broken)
				return broken
			}
			if restored == nil {
				restored = tx.allocBeforeMap()
			}
			restored[pid] = buf
		}
	}

	// 3. Truncate txSlots / walRecords back to sp.walRecLen so lastSpilledLSN reflects pre-sp WAL state.
	for i := sp.walRecLen; i < len(tx.walRecords); i++ {
		pid := tx.walRecords[i].pageID
		if pid >= 1 {
			s := tx.txSlots[pid]
			for len(s) > 0 && s[len(s)-1] >= sp.walRecLen {
				s = s[:len(s)-1]
			}
			if len(s) == 0 {
				delete(tx.txSlots, pid)
			} else {
				tx.txSlots[pid] = s
			}
		}
	}
	tx.walRecords = tx.walRecords[:sp.walRecLen]

	// 4. Discard dirty slots born after savedGen and restore needsWALFlush/slotLSN on kept spilled slots.
	tx.pager.pool.rollbackDirtySlots(
		tx.id,
		sp.targetLSN,
		func(id page.ID) bool {
			gen, ok := tx.firstDirtyGen[id]
			return !ok || gen > savedGen
		},
		tx.lastSpilledLSN,
	)
	for pid, gen := range tx.firstDirtyGen {
		if gen > savedGen {
			delete(tx.firstDirtyGen, pid)
		}
	}

	// 5. Rewind metadata & truncate WAL back to sp.walOffset BEFORE restoreDirtySlot,
	// so any pool-pressure spill triggered by restoreDirtySlot appends at sp.walOffset.
	tx.meta = sp.meta
	clear(tx.onCommitFns[sp.onCommitLen:])
	tx.onCommitFns = tx.onCommitFns[:sp.onCommitLen]
	clear(tx.beforeCommitFns[sp.beforeCommitLen:])
	tx.beforeCommitFns = tx.beforeCommitFns[:sp.beforeCommitLen]
	tx.undoFreelistOpsTo(sp.freelistOpsLen)

	tx.walWriteOffset = sp.walOffset
	tx.nextLSN = sp.targetLSN + 1

	if len(tx.pager.walWriteBuf) > 0 {
		if sp.walOffset >= tx.walBufStart &&
			sp.walOffset <= tx.walBufStart+int64(len(tx.pager.walWriteBuf)) {
			tx.pager.walWriteBuf = tx.pager.walWriteBuf[:sp.walOffset-tx.walBufStart]
		} else {
			tx.pager.walWriteBuf = tx.pager.walWriteBuf[:0]
		}
	}

	walSize, err := tx.pager.walFile.Size()
	if err == nil && walSize > sp.walOffset {
		err = tx.pager.walFile.Truncate(sp.walOffset)
	}
	if err != nil {
		for _, rem := range restored {
			tx.freeUndoBuf(rem)
		}
		dirtyPages := tx.dirtyPageCount()
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		tx.pager.fenceBroken(broken)
		tx.clearAllUndoState()
		tx.pager.pool.discardDirtySlots(tx.id)
		tx.finishRolledBack(dirtyPages, broken)
		return broken
	}
	tx.pager.walSizeBytes.Store(sp.walOffset)

	if err := tx.pager.pool.drainDirtyExcess(opCtx, tx.id); err != nil {
		for _, rem := range restored {
			tx.freeUndoBuf(rem)
		}
		dirtyPages := tx.dirtyPageCount()
		broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
		tx.pager.fenceBroken(broken)
		tx.clearAllUndoState()
		tx.pager.pool.discardDirtySlots(tx.id)
		tx.finishRolledBack(dirtyPages, broken)
		return broken
	}

	// 6. Restore captured beforeImages into the buffer pool with needsWALFlush=true.
	for pid, buf := range restored {
		prevLSN := tx.lastSpilledLSN(pid)
		if err := tx.pager.pool.restoreDirtySlot(opCtx, tx.id, pid, buf, prevLSN); err != nil {
			tx.freeUndoBuf(buf)
			delete(restored, pid)
			for _, rem := range restored {
				tx.freeUndoBuf(rem)
			}
			dirtyPages := tx.dirtyPageCount()
			broken := fmt.Errorf("%w: %w", ErrPagerBroken, err)
			tx.pager.fenceBroken(broken)
			tx.clearAllUndoState()
			tx.pager.pool.discardDirtySlots(tx.id)
			tx.finishRolledBack(dirtyPages, broken)
			return broken
		}
		tx.freeUndoBuf(buf)
		delete(restored, pid)
	}
	tx.freeBeforeMap(restored)
	rbStart := sp.rollbackFnLen
	for i := len(tx.rollbackFns) - 1; i >= rbStart; i-- {
		if fn := tx.rollbackFns[i]; fn != nil {
			fn()
		}
	}
	if rbStart < len(tx.rollbackFns) {
		clear(tx.rollbackFns[rbStart:])
		tx.rollbackFns = tx.rollbackFns[:rbStart]
	}
	return nil
}

// ReleaseSavepoint removes the most recent savepoint named name and any newer savepoints.
func (tx *WriteTx) ReleaseSavepoint(name string) error {
	if err := tx.checkActive(); err != nil {
		return err
	}
	for i, sp := range slices.Backward(tx.savepoints) {
		if sp.internal {
			break
		}
		if sp.name == name {
			tx.promoteSavepointsFrom(i)
			return nil
		}
	}
	return ErrNoSuchSavepoint
}
