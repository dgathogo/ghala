package engine

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// backupTo writes a consistent snapshot of the database to dest. It freezes
// writers, runs a forced checkpoint so every committed page is durable in the
// base file, then copies the base file. The WAL is not copied: after the
// checkpoint the base file alone reconstructs the committed state, and the
// copied Page 0 carries the checkpoint LSN, so opening the backup replays
// nothing.
//
// The writer mutex is held across the checkpoint and the copy, so no statement
// can mutate committed pages between them. Readers are unaffected: they read
// pinned pool pages, not the base file.
func (db *Database) backupTo(dest string) error {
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

	release, err := db.acquireWriter()
	if err != nil {
		return err
	}
	defer release()

	// The checkpoint runs under db.mu (as the admin `checkpoint` does), but the
	// copy does not: holding the writer mutex already freezes the base file, and
	// keeping db.mu free lets readers' IsClosed checks proceed during a large
	// copy.
	db.mu.Lock()
	if db.closed {
		db.mu.Unlock()
		return ErrDatabaseClosed
	}
	err = db.forcedCheckpoint()
	db.mu.Unlock()
	if err != nil {
		return err
	}
	return copyFile(db.path, absDest)
}

// copyFile copies src to dst, truncating dst, and fsyncs the result so the
// backup is durable before the statement returns.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
