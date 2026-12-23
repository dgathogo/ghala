package pager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

// Sidecar file suffixes used by lock-preserving online VACUUM.
const (
	VacuumBuildSuffix = ".vacuum-build"
	VacuumTmpSuffix   = ".vacuum-tmp"
)

const vacuumCopyChunkBytes = 64 * 1024

// FS returns the underlying filesystem backing this Pager.
func (p *Pager) FS() vfs.FS {
	if p == nil {
		return nil
	}
	return p.fs
}

// DBPath returns the database file path used to open this Pager.
func (p *Pager) DBPath() string {
	if p == nil {
		return ""
	}
	return p.dbPath
}

// CloneEncryptionKey returns a defensive copy of the 32-byte master key, or nil if plaintext/closed.
func (p *Pager) CloneEncryptionKey() []byte {
	if p == nil {
		return nil
	}
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	if p.closed || p.closing {
		return nil
	}
	return bytes.Clone(p.encryptionKey)
}

func validateVacuumTempFile(
	fsys vfs.FS,
	tmpPath string,
	encKey []byte,
	expectedReserve uint16,
	hasExpectedReserve bool,
	readOnly bool,
) (tmpFile vfs.File, tmpSize int64, sb *page.Superblock, cipher *page.Cipher, err error) {
	if fsys == nil || tmpPath == "" {
		return nil, 0, nil, nil, fmt.Errorf("%w: invalid vacuum temp path", vfs.ErrInvalidOptions)
	}
	tmpFile, err = fsys.Open(tmpPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
	if err != nil {
		return nil, 0, nil, nil, err
	}
	closeTmp := true
	defer func() {
		if closeTmp && tmpFile != nil {
			_ = tmpFile.Close()
		}
	}()

	tmpSize, err = tmpFile.Size()
	if err != nil {
		return nil, 0, nil, nil, err
	}
	if tmpSize < page.PageSize {
		return nil, 0, nil, nil, page.ErrCorruptSuperblock
	}

	var page0Buf page.Buffer
	if err := readFullAt(tmpFile, page0Buf[:], 0); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, 0, nil, nil, page.ErrCorruptSuperblock
		}
		return nil, 0, nil, nil, err
	}

	sb, cipher, err = page.DecodeSuperblock(&page0Buf, encKey, readOnly)
	if err != nil {
		return nil, 0, nil, nil, err
	}
	if hasExpectedReserve && expectedReserve != sb.ReservedBytesPerPage {
		return nil, 0, nil, nil, page.ErrInvalidReserve
	}
	if tmpSize < int64(sb.Meta.TotalPages)*page.PageSize {
		return nil, 0, nil, nil, page.ErrCorruptSuperblock
	}

	closeTmp = false
	return tmpFile, tmpSize, sb, cipher, nil
}

func copyFileImage(ctx context.Context, src vfs.ReadOnlyFile, dst vfs.File, size int64) error {
	buf := make([]byte, min(int64(vacuumCopyChunkBytes), max(size, int64(page.PageSize))))
	for off := int64(0); off < size; {
		if err := checkContext(ctx); err != nil {
			return err
		}
		chunk := min(int64(len(buf)), size-off)
		if err := readFullAt(src, buf[:chunk], off); err != nil {
			if errors.Is(err, io.EOF) {
				return page.ErrCorruptSuperblock
			}
			return err
		}
		if err := writeFullAt(dst, buf[:chunk], off); err != nil {
			return err
		}
		off += chunk
	}
	return dst.Truncate(size)
}

func cleanupOrphanVacuumBuild(fsys vfs.FS, dbPath string) error {
	removed := false
	for _, p := range []string{dbPath + VacuumBuildSuffix, dbPath + VacuumBuildSuffix + "-wal"} {
		err := fsys.Remove(p)
		if err == nil {
			removed = true
			continue
		}
		if !errors.Is(err, vfs.ErrNotExist) {
			return err
		}
	}
	if removed {
		return fsys.SyncDir(parentDir(dbPath))
	}
	return nil
}

func resetWALOnVacuumRecovery(fsys vfs.FS, dbPath string, sb *page.Superblock) error {
	walPath := dbPath + "-wal"
	walFile, err := fsys.Open(walPath, vfs.OpenOptions{ReadOnly: false, Create: false, Lock: vfs.LockNone})
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() {
		if walFile != nil {
			_ = walFile.Close()
		}
	}()
	if err := writeWALHeaderImage(walFile, makeWALHeaderFromSuperblock(sb)); err != nil {
		return err
	}
	if err := walFile.Truncate(WALHeaderSize); err != nil {
		return err
	}
	if err := walFile.Sync(vfs.SyncFull); err != nil {
		return err
	}
	err = walFile.Close()
	walFile = nil
	return err
}

func recoverVacuumTmpOnRWOpen(
	fsys vfs.FS,
	dbPath string,
	dbFile vfs.File,
	opts Options,
) (recovered bool, sb *page.Superblock, cipher *page.Cipher, err error) {
	if err := cleanupOrphanVacuumBuild(fsys, dbPath); err != nil {
		return false, nil, nil, err
	}

	tmpPath := dbPath + VacuumTmpSuffix
	tmpFile, tmpSize, sb, cipher, err := validateVacuumTempFile(
		fsys, tmpPath, opts.EncryptionKey, opts.ReservedBytes, opts.ReservedBytes != 0, false,
	)
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return false, nil, nil, nil
		}
		return false, nil, nil, err
	}
	defer func() { _ = tmpFile.Close() }()

	if err := copyFileImage(context.Background(), tmpFile, dbFile, tmpSize); err != nil {
		return false, nil, nil, err
	}
	if err := dbFile.Sync(vfs.SyncFull); err != nil {
		return false, nil, nil, err
	}
	// Reset and sync existing <db>-wal in place before unlinking tmpPath so any crash
	// between the two never leaves an old-DBSalt WAL paired with the new database.
	if err := resetWALOnVacuumRecovery(fsys, dbPath, sb); err != nil {
		return false, nil, nil, err
	}
	if err := fsys.Remove(tmpPath); err != nil && !errors.Is(err, vfs.ErrNotExist) {
		return false, nil, nil, err
	}
	if err := fsys.SyncDir(parentDir(dbPath)); err != nil {
		return false, nil, nil, err
	}
	return true, sb, cipher, nil
}

// checkVacuumPreconditionsLocked assumes p.stateMu (R or W) is held.
func (p *Pager) checkVacuumPreconditionsLocked() error {
	if p.closed || p.closing {
		return ErrClosed
	}
	if p.readOnly || p.fs == nil || p.dbPath == "" {
		return ErrReadOnly
	}
	if p.brokenErr != nil {
		return p.brokenErr
	}
	if p.activeWriteTx != nil {
		return ErrTxActive
	}
	return nil
}

// ReplaceFromVacuumTemp atomically replaces the open database image with the
// self-contained compacted database at tmpPath while preserving advisory locks on dbPath.
// It waits for active readers to drain (respecting ctx), rotates encryption state if needed,
// resets the WAL header, clears cached pool frames, and removes tmpPath.
func (p *Pager) ReplaceFromVacuumTemp(ctx context.Context, tmpPath string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	p.stateMu.RLock()
	preErr := p.checkVacuumPreconditionsLocked()
	p.stateMu.RUnlock()
	if preErr != nil {
		return preErr
	}
	if tmpPath == "" {
		return fmt.Errorf("%w: invalid vacuum temp path", vfs.ErrInvalidOptions)
	}
	err := validateDisjointPaths(
		p.fs, []string{p.dbPath, p.dbPath + "-wal"}, []string{tmpPath}, "vacuum temp",
	)
	if err != nil {
		return err
	}

	if err := acquireSem(ctx, p.ckptSem); err != nil {
		return err
	}
	defer func() { <-p.ckptSem }()

	if err := acquireSem(ctx, p.writeSem); err != nil {
		return err
	}
	defer func() { <-p.writeSem }()

	p.stateMu.RLock()
	preErr = p.checkVacuumPreconditionsLocked()
	p.stateMu.RUnlock()
	if preErr != nil {
		return preErr
	}
	if err := validateDisjointPaths(
		p.fs, []string{p.dbPath, p.dbPath + "-wal"}, []string{tmpPath}, "vacuum temp",
	); err != nil {
		return err
	}

	tmpFile, tmpSize, newSB, newCipher, err := validateVacuumTempFile(
		p.fs, tmpPath, p.encryptionKey, p.reservedBytes, true, false,
	)
	if err != nil {
		return err
	}
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
	}()

	// Drain active readers while writeSem prevents new writers and readerDrainCh pauses
	// new BeginRead calls, then keep stateMu.Lock() continuously held through the entire
	// swap so BeginRead/Stats/Backup cannot interleave.
	var drainCh chan struct{}
	clearDrainLocked := func() {
		if drainCh != nil {
			close(drainCh)
			p.readerDrainCh = nil
			drainCh = nil
		}
	}
	for {
		p.stateMu.Lock()
		if err := p.checkVacuumPreconditionsLocked(); err != nil {
			clearDrainLocked()
			p.stateMu.Unlock()
			return err
		}
		if p.activeReaders.Load() == 0 {
			clearDrainLocked()
			break
		}
		if drainCh == nil {
			drainCh = make(chan struct{})
			p.readerDrainCh = drainCh
		}
		ch := p.readersZeroCh
		p.stateMu.Unlock()
		if ctx != nil {
			select {
			case <-ch:
			case <-ctx.Done():
				p.stateMu.Lock()
				clearDrainLocked()
				p.stateMu.Unlock()
				return ctx.Err()
			}
		} else {
			<-ch
		}
	}

	failLocked := func(cause error) error {
		brokenErr := fmt.Errorf("%w: %w", ErrPagerBroken, cause)
		p.brokenErr = brokenErr
		p.stateMu.Unlock()
		return brokenErr
	}

	// Copy-back must not abort on caller ctx cancellation once dbFile mutation begins.
	if err := copyFileImage(context.Background(), tmpFile, p.dbFile, tmpSize); err != nil {
		return failLocked(err)
	}
	if err := p.dbFile.Sync(vfs.SyncFull); err != nil {
		return failLocked(err)
	}
	_ = tmpFile.Close()
	tmpFile = nil

	if err := writeWALHeaderImage(p.walFile, makeWALHeaderFromSuperblock(newSB)); err != nil {
		return failLocked(err)
	}
	if err := p.walFile.Truncate(WALHeaderSize); err != nil {
		return failLocked(err)
	}
	if err := p.walFile.Sync(vfs.SyncFull); err != nil {
		return failLocked(err)
	}

	p.pool.resetAllForReplace()

	newWALIdx := NewWALIndex(newSB.Meta.CheckpointLSN, newSB.Meta)
	if newCipher != nil {
		newWALIdx.setLatestEncryptedWrites(newCipher.EncryptedWrites())
	}

	p.sb = newSB
	p.cipher = newCipher
	p.nonceWarn80.Store(false)
	p.nonceWarn95.Store(false)
	p.diskMeta = newSB.Meta
	p.walGen = newSB.Meta.WALGeneration
	p.walWriteOffset = WALHeaderSize
	p.walSizeBytes.Store(WALHeaderSize)
	p.nextLSN = newSB.Meta.CheckpointLSN + 1
	p.nextTxID = 1
	p.walIndex = newWALIdx
	p.availCount = newSB.Meta.FreeListTotalPages
	p.pendingCount = 0
	p.pendingFree = nil
	clear(p.pendingSet)
	p.freeBitmap = freeBitmap{}
	p.freeBitmapLoaded = false

	if err := p.fs.Remove(tmpPath); err != nil && !errors.Is(err, vfs.ErrNotExist) {
		return failLocked(err)
	}
	if err := p.fs.SyncDir(parentDir(p.dbPath)); err != nil {
		return failLocked(err)
	}
	p.stateMu.Unlock()
	return nil
}
