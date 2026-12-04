package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"ghala.dev/internal/exec"
)

// backupTo writes a consistent online snapshot of the database to dest without
// blocking writers across the file copy.
//
// It acquires writerMu only long enough to run a forced checkpoint, open the
// base file, record its snapshot size, and arm the base-file freeze watermark
// (activeBackups + backupFreezeLSN). It then releases writerMu immediately so
// concurrent writers keep committing to the WAL and buffer pool while io.CopyN
// streams the immutable snapshot to dest.
func (db *Database) backupTo(dest string) error {
	return db.backupToContext(context.Background(), dest)
}

func (db *Database) backupToContext(ctx context.Context, dest string) error {
	if err := exec.CheckContext(ctx); err != nil {
		return err
	}
	if db.path == ":memory:" || db.fm == nil {
		return ErrBackupUnsupported
	}
	if dest == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidBackupPath)
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidBackupPath, err)
	}
	if absDest == db.path {
		return fmt.Errorf("%w: destination is the source database", ErrInvalidBackupPath)
	}

	release, err := db.acquireWriterContext(ctx)
	if err != nil {
		return err
	}

	db.mu.Lock()
	if db.closed {
		db.mu.Unlock()
		release()
		return ErrDatabaseClosed
	}
	if err := db.forcedCheckpoint(); err != nil {
		db.mu.Unlock()
		release()
		return err
	}
	in, err := os.Open(db.path)
	if err != nil {
		db.mu.Unlock()
		release()
		return err
	}
	fi, err := in.Stat()
	if err != nil {
		_ = in.Close()
		db.mu.Unlock()
		release()
		return err
	}
	snapSize := fi.Size()
	var snapLSN uint64
	if db.walWriter != nil {
		snapLSN = db.walWriter.LSN()
	}
	if db.activeBackups.Add(1) == 1 {
		db.backupFreezeLSN.Store(snapLSN)
	}
	db.mu.Unlock()

	// Release writerMu before copying so writers do not block on I/O.
	release()
	defer func() {
		db.activeBackups.Add(-1)
		_ = in.Close()
	}()

	return copySnapshot(in, snapSize, absDest)
}

// copySnapshot streams exactly size bytes from in to dst and fsyncs the result.
func copySnapshot(in *os.File, size int64, dst string) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(out, in, size); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
