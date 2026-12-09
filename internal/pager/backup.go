package pager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

// Backup writes a self-contained, checkpointed online snapshot of the database
// to dstPath at a consistent ReadTx snapshot while bypassing the buffer pool.
func (p *Pager) Backup(ctx context.Context, dstPath string) error {
	return p.BackupTo(ctx, nil, dstPath)
}

// BackupTo writes a self-contained, checkpointed online snapshot of the database
// to dstPath on dstFS (defaulting to the pager's FS or OSFS when nil).
func (p *Pager) BackupTo(ctx context.Context, dstFS vfs.FS, dstPath string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if dstPath == "" {
		return fmt.Errorf("%w: empty backup destination path", vfs.ErrInvalidOptions)
	}

	p.stateMu.RLock()
	closed := p.closed || p.closing
	broken := p.brokenErr
	dbPath := p.dbPath
	fsys := p.fs
	p.stateMu.RUnlock()

	if closed {
		return ErrClosed
	}
	if broken != nil {
		return broken
	}

	if dstFS == nil {
		dstFS = fsys
		if dstFS == nil {
			dstFS = vfs.NewOSFS()
		}
	}

	_, srcIsOS := fsys.(*vfs.OSFS)
	_, dstIsOS := dstFS.(*vfs.OSFS)
	if dbPath != "" && (dstFS == fsys || (srcIsOS && dstIsOS)) {
		if err := validateBackupDestPaths(dstFS, dbPath, dstPath); err != nil {
			return err
		}
	} else if !dstIsOS {
		if clean, err := vfs.CleanVirtualPath(dstPath); err != nil || clean == "." {
			return fmt.Errorf("%w: invalid backup destination path %q", vfs.ErrInvalidOptions, dstPath)
		}
	}

	snapTx, err := p.BeginRead()
	if err != nil {
		return err
	}
	return p.runBackupWithSnapshot(ctx, dstFS, dstPath, snapTx)
}

func validateBackupDestPaths(fsys vfs.FS, dbPath, dstPath string) error {
	srcSet := [3]string{dbPath, dbPath + "-wal", dbPath + ".bkp.tmp"}
	dstSet := [3]string{dstPath, dstPath + "-wal", dstPath + ".bkp.tmp"}

	if _, isOS := fsys.(*vfs.OSFS); isOS {
		return validateBackupOSPaths(srcSet, dstSet)
	}
	return validateBackupVirtualPaths(srcSet, dstSet)
}

func canonicalOSPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("%w: invalid path %q: %w", vfs.ErrInvalidOptions, p, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	if dirResolved, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(dirResolved, filepath.Base(abs)), nil
	}
	return abs, nil
}

func validateBackupOSPaths(srcSet, dstSet [3]string) error {
	var srcCanon, dstCanon [3]string
	var srcInfo, dstInfo [3]os.FileInfo
	for i := range 3 {
		var err error
		srcCanon[i], err = canonicalOSPath(srcSet[i])
		if err != nil {
			return err
		}
		dstCanon[i], err = canonicalOSPath(dstSet[i])
		if err != nil {
			return err
		}
		srcInfo[i], _ = os.Stat(srcSet[i])
		dstInfo[i], _ = os.Stat(dstSet[i])
	}

	for i := range 3 {
		for j := range 3 {
			if srcCanon[i] == dstCanon[j] {
				return fmt.Errorf("%w: backup path collides with live database path", vfs.ErrInvalidOptions)
			}
			if srcInfo[i] != nil && dstInfo[j] != nil && os.SameFile(srcInfo[i], dstInfo[j]) {
				return fmt.Errorf("%w: backup path aliases live database file", vfs.ErrInvalidOptions)
			}
		}
	}
	return nil
}

func validateBackupVirtualPaths(srcSet, dstSet [3]string) error {
	var srcClean, dstClean [3]string
	for i := range 3 {
		var err error
		srcClean[i], err = vfs.CleanVirtualPath(srcSet[i])
		if err != nil {
			return err
		}
		dstClean[i], err = vfs.CleanVirtualPath(dstSet[i])
		if err != nil {
			return err
		}
		if dstClean[i] == "." {
			return fmt.Errorf("%w: invalid backup destination path %q", vfs.ErrInvalidOptions, dstSet[i])
		}
	}
	for i := range 3 {
		for j := range 3 {
			if srcClean[i] == dstClean[j] {
				return fmt.Errorf("%w: backup path collides with live database path", vfs.ErrInvalidOptions)
			}
		}
	}
	return nil
}

func openBackupTempFile(dstFS vfs.FS, tmpPath string) (vfs.File, error) {
	f, err := dstFS.Open(tmpPath, vfs.OpenOptions{
		ReadOnly:  false,
		Create:    true,
		Exclusive: true,
		Lock:      vfs.LockExclusive,
	})
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, vfs.ErrExist) {
		return nil, err
	}

	f, err = dstFS.Open(tmpPath, vfs.OpenOptions{
		ReadOnly: false,
		Create:   false,
		Truncate: true,
		Lock:     vfs.LockExclusive,
	})
	if err == nil {
		return f, nil
	}
	if errors.Is(err, vfs.ErrNotExist) {
		return dstFS.Open(tmpPath, vfs.OpenOptions{
			ReadOnly:  false,
			Create:    true,
			Exclusive: true,
			Lock:      vfs.LockExclusive,
		})
	}
	return nil, err
}

func (p *Pager) runBackupWithSnapshot(
	ctx context.Context,
	dstFS vfs.FS,
	dstPath string,
	snapTx *ReadTx,
) error {
	tmpPath := dstPath + ".bkp.tmp"
	dstWALPath := dstPath + "-wal"

	var tmpFile vfs.File
	var dstLockFile vfs.File
	snapClosed := false
	tmpRemoved := false

	cleanup := func() {
		if dstLockFile != nil {
			_ = dstLockFile.Close()
			dstLockFile = nil
		}
		if tmpFile != nil {
			_ = tmpFile.Close()
			tmpFile = nil
		}
		if !tmpRemoved {
			_ = dstFS.Remove(tmpPath)
			tmpRemoved = true
		}
		if !snapClosed {
			_ = snapTx.Close()
			snapClosed = true
		}
	}

	var err error
	tmpFile, err = openBackupTempFile(dstFS, tmpPath)
	if err != nil {
		tmpRemoved = true
		cleanup()
		return wrapLockError(tmpPath, err)
	}

	dstLockFile, err = dstFS.Open(dstPath, vfs.OpenOptions{
		ReadOnly: false,
		Create:   false,
		Lock:     vfs.LockExclusive,
	})
	if err != nil {
		if !errors.Is(err, vfs.ErrNotExist) {
			cleanup()
			return wrapLockError(dstPath, err)
		}
		dstLockFile = nil
	}

	if err := p.streamBackupPages(ctx, snapTx, tmpFile); err != nil {
		cleanup()
		return err
	}

	oldGen, removeOldWALPreRename, err := inspectBackupDestState(
		dstFS,
		dstWALPath,
		dstLockFile,
		p.sb,
		p.encryptionKey,
	)
	if err != nil {
		cleanup()
		return err
	}
	if oldGen >= math.MaxUint64-1 {
		cleanup()
		return ErrCounterExhausted
	}

	dstMeta := snapTx.meta
	dstMeta.MetaSeq = 1
	dstMeta.CheckpointLSN = snapTx.snapshotLSN
	dstMeta.WALGeneration = max(uint64(1), oldGen+1)

	var dstPage0 page.Buffer
	if err := p.sb.EncodeWALPage0(&dstPage0, dstMeta, p.cipher); err != nil {
		cleanup()
		return err
	}
	if p.cipher != nil {
		p.stateMu.Lock()
		p.walIndex.setLatestEncryptedWrites(p.cipher.EncryptedWrites())
		p.stateMu.Unlock()
	}

	if err := checkContext(ctx); err != nil {
		cleanup()
		return err
	}
	if err := writeFullAt(tmpFile, dstPage0[:], 0); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Sync(vfs.SyncFull); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		cleanup()
		return err
	}
	tmpFile = nil

	// Remove incompatible/stale destination WAL only after tmpFile is durable & closed.
	if removeOldWALPreRename {
		if err := dstFS.Remove(dstWALPath); err != nil && !errors.Is(err, vfs.ErrNotExist) {
			cleanup()
			return err
		}
	}

	if dstLockFile != nil {
		if err := dstLockFile.Close(); err != nil {
			dstLockFile = nil
			cleanup()
			return err
		}
		dstLockFile = nil
	}

	if err := dstFS.Rename(tmpPath, dstPath); err != nil {
		cleanup()
		return err
	}
	tmpRemoved = true

	if err := dstFS.Remove(dstWALPath); err != nil && !errors.Is(err, vfs.ErrNotExist) {
		cleanup()
		return err
	}
	if err := dstFS.SyncDir(parentDir(dstPath)); err != nil {
		cleanup()
		return err
	}

	snapClosed = true
	return snapTx.Close()
}

func (p *Pager) streamBackupPages(ctx context.Context, snapTx *ReadTx, tmpFile vfs.File) error {
	var frameBuf [WALFrameHeaderSize + page.PageSize]byte
	var plainBuf page.Buffer
	pageBuf := (*page.Buffer)(frameBuf[WALFrameHeaderSize:])

	totalPages := snapTx.meta.TotalPages
	snapLSN := snapTx.snapshotLSN
	dbSalt := p.sb.DBSalt
	usableSize := p.usableSize
	cipher := p.cipher

	for id := page.ID(1); uint32(id) < totalPages; id++ {
		if err := checkContext(ctx); err != nil {
			return err
		}

		p.stateMu.RLock()
		walLSN, walOff, inWAL := p.walIndex.Lookup(id, snapLSN)
		walGen := p.walGen
		p.stateMu.RUnlock()

		if inWAL {
			if err := readFullAt(p.walFile, frameBuf[:], walOff); err != nil {
				if errors.Is(err, io.EOF) {
					return ErrCorruptWAL
				}
				return err
			}
			fh, err := page.DecodeWALFrameHeader(frameBuf[:WALFrameHeaderSize], dbSalt, walGen)
			if err != nil || fh.Type != page.FramePage || fh.PageID != id || fh.LSN != walLSN {
				return ErrCorruptWAL
			}
			if page.WALPayloadCRC32C(dbSalt, walGen, pageBuf) != fh.PayloadCRC32C {
				return ErrCorruptWAL
			}
		} else {
			if err := readFullAt(p.dbFile, pageBuf[:], int64(id)*page.PageSize); err != nil {
				if errors.Is(err, io.EOF) {
					return page.ErrCorruptPage
				}
				return err
			}
		}

		if err := page.OpenPage(&plainBuf, pageBuf, id, dbSalt, usableSize, cipher); err != nil {
			return err
		}
		if err := writeFullAt(tmpFile, pageBuf[:], int64(id)*page.PageSize); err != nil {
			return err
		}
	}
	return nil
}

func inspectBackupDestState(
	dstFS vfs.FS,
	dstWALPath string,
	dstLockFile vfs.File,
	srcSB *page.Superblock,
	encKey []byte,
) (oldGen uint64, removeOldWALPreRename bool, err error) {
	if dstLockFile != nil {
		sz, err := dstLockFile.Size()
		if err != nil {
			return 0, false, err
		}
		if sz >= page.PageSize {
			var oldP0 page.Buffer
			if err := readFullAt(dstLockFile, oldP0[:], 0); err != nil {
				if !errors.Is(err, io.EOF) {
					return 0, false, err
				}
			} else {
				oldSB, _, decErr := page.DecodeSuperblock(&oldP0, encKey, true)
				if decErr == nil && oldSB.DBSalt == srcSB.DBSalt && oldSB.Encrypted() == srcSB.Encrypted() {
					oldGen = max(oldGen, oldSB.Meta.WALGeneration)
				}
			}
		}
	}

	walF, err := dstFS.Open(dstWALPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return oldGen, false, nil
		}
		return 0, false, err
	}
	walSize, sizeErr := walF.Size()
	if sizeErr != nil {
		_ = walF.Close()
		return 0, false, sizeErr
	}
	hdrBytes, readErr := readPrefixUpTo(walF, min(walSize, int64(WALHeaderSize)))
	_ = walF.Close()
	if readErr != nil {
		return 0, false, readErr
	}

	anyValidMatching := false
	incompatible := false
	checkSlot := func(slotBytes []byte, slotIdx int) {
		s, sErr := page.DecodeWALHeaderSlot(slotBytes, slotIdx)
		if errors.Is(sErr, page.ErrUnsupportedFormat) {
			incompatible = true
			return
		}
		if sErr != nil {
			return
		}
		if s.DBSalt != srcSB.DBSalt || s.Encrypted() != srcSB.Encrypted() {
			incompatible = true
			return
		}
		anyValidMatching = true
		oldGen = max(oldGen, s.WALGeneration)
	}

	if len(hdrBytes) >= page.WALHeaderSlotSize {
		checkSlot(hdrBytes[:page.WALHeaderSlotSize], 0)
	}
	if len(hdrBytes) >= page.WALHeaderSlot1Off+page.WALHeaderSlotSize {
		checkSlot(hdrBytes[page.WALHeaderSlot1Off:page.WALHeaderSlot1Off+page.WALHeaderSlotSize], 1)
	}

	if dstLockFile == nil || incompatible || !anyValidMatching {
		removeOldWALPreRename = true
	}
	return oldGen, removeOldWALPreRename, nil
}
