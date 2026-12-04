package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
	"ghala.dev/internal/storage"
	"ghala.dev/internal/table"
	"ghala.dev/internal/wal"
)

// ErrIntegrityViolation indicates that on-disk pages, indexes, overflow chains,
// foreign keys, or page accounting violate structural database invariants.
var ErrIntegrityViolation = errors.New("ghala: integrity violation")

// IntegrityReport summarizes the scope verified by Database.VerifyIntegrity.
type IntegrityReport struct {
	FilePages               uint32
	LivePages               int
	FreeListPages           int
	PendingOrphans          int
	SupersededOverflowPages int
	UnaccountedPages        int
	TablesChecked           int
	IndexesChecked          int
	ForeignKeysChecked      int
}

type tableSnapshot struct {
	name string
	tbl  *table.Table
}

// VerifyIntegrity validates Page 0, system catalog pages, persistent freelist,
// every live table's heap/overflow chains and index bijections, foreign-key
// referential integrity, and complete disk-page ownership accounting.
func (db *Database) VerifyIntegrity() (*IntegrityReport, error) {
	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}

	release, err := db.gate.acquireReadContext(context.Background(), db.busyTimeout)
	if err != nil {
		return nil, err
	}
	defer release()

	if db.IsClosed() {
		return nil, ErrDatabaseClosed
	}

	rep := &IntegrityReport{}
	owners := make(map[uint32]string)
	for pg := range uint32(storage.ReservedPageCount) {
		owners[pg] = "system"
	}
	if db.cat != nil {
		for _, pid := range db.cat.OverflowPageIDs() {
			if err := claimPageOwner(owners, pid, "catalog_overflow"); err != nil {
				return rep, err
			}
		}
	}

	var filePageCount uint32
	vio := db.verifyIO()
	if vio != nil {
		var err error
		filePageCount, err = verifyDiskHeaderAndCatalog(vio, db.cat)
		if err != nil {
			return rep, err
		}
		rep.FilePages = filePageCount
	}

	tables := db.snapshotProviderTables()
	supersededOverflow := make(map[uint32]struct{})
	for _, entry := range tables {
		catTbl, live := db.cat.GetTableByName(entry.name)
		if !live {
			continue
		}
		rep.TablesChecked++
		rep.IndexesChecked += len(entry.tbl.Indexes())

		reachableOverflow, err := entry.tbl.VerifyOverflowChains()
		if err != nil {
			return rep, fmt.Errorf("%w: table %q: %w", ErrIntegrityViolation, entry.name, err)
		}
		entry.tbl.ReadLock()
		heapIDs := entry.tbl.HeapPageIDs()
		idxList := entry.tbl.Indexes()
		idxPages := make(map[string][]uint32, len(idxList))
		for _, idx := range idxList {
			if tr := entry.tbl.IndexTree(idx.Name); tr != nil {
				idxPages[idx.Name] = tr.PageIDs()
			}
		}
		entry.tbl.ReadUnlock()

		rootClaimed := false
		for _, hid := range heapIDs {
			if uint32(hid) == catTbl.RootPageID {
				rootClaimed = true
			}
			if err := claimUserPageOwner(owners, uint32(hid), "heap:"+entry.name); err != nil {
				return rep, err
			}
		}
		if catTbl.RootPageID != 0 && !rootClaimed {
			if err := claimUserPageOwner(owners, catTbl.RootPageID, "heap:"+entry.name); err != nil {
				return rep, err
			}
		}
		for ovID := range reachableOverflow {
			if err := claimUserPageOwner(owners, uint32(ovID), "overflow:"+entry.name); err != nil {
				return rep, err
			}
		}
		for idxName, pids := range idxPages {
			for _, pid := range pids {
				if err := claimUserPageOwner(owners, pid, "index:"+entry.name+"."+idxName); err != nil {
					return rep, err
				}
			}
		}
		for _, ovID := range entry.tbl.OverflowPageIDs() {
			if _, ok := reachableOverflow[ovID]; !ok {
				supersededOverflow[uint32(ovID)] = struct{}{}
			}
		}

		if err := entry.tbl.VerifyIndexes(db.cat); err != nil {
			return rep, fmt.Errorf("%w: table %q: %w", ErrIntegrityViolation, entry.name, err)
		}
	}

	fkCount, err := verifyForeignKeys(db.cat, tables)
	if err != nil {
		return rep, err
	}
	rep.ForeignKeysChecked = fkCount

	freeSet, orphanSet, err := db.verifyFreeAndOrphanPages(owners, filePageCount)
	if err != nil {
		return rep, err
	}

	// Superseded overflow pages that are already reclaimed on freelist/orphans do not double-count.
	for pg := range supersededOverflow {
		if _, isFree := freeSet[pg]; isFree {
			delete(supersededOverflow, pg)
		} else if _, isOrph := orphanSet[pg]; isOrph {
			delete(supersededOverflow, pg)
		}
	}

	rep.LivePages = len(owners)
	rep.FreeListPages = len(freeSet)
	rep.PendingOrphans = len(orphanSet)
	rep.SupersededOverflowPages = len(supersededOverflow)

	if vio != nil {
		unaccounted, err := db.verifyDiskPageCoverage(
			vio,
			filePageCount,
			owners,
			freeSet,
			orphanSet,
			supersededOverflow,
			tables,
		)
		rep.UnaccountedPages = unaccounted
		if err != nil {
			return rep, err
		}
	}

	return rep, nil
}

func (db *Database) verifyIO() storage.IO {
	if db.readIO != nil {
		return db.readIO
	}
	return db.pageIO()
}

func (db *Database) snapshotProviderTables() []tableSnapshot {
	if db.provider == nil {
		return nil
	}
	db.provider.mu.RLock()
	defer db.provider.mu.RUnlock()
	out := make([]tableSnapshot, 0, len(db.provider.tables))
	for name, tbl := range db.provider.tables {
		out = append(out, tableSnapshot{name: name, tbl: tbl})
	}
	return out
}

func claimPageOwner(owners map[uint32]string, pg uint32, owner string) error {
	if prev, dup := owners[pg]; dup {
		return fmt.Errorf("%w: page %d doubly owned by %q and %q", ErrIntegrityViolation, pg, prev, owner)
	}
	owners[pg] = owner
	return nil
}

func claimUserPageOwner(owners map[uint32]string, pg uint32, owner string) error {
	if pg < uint32(storage.FirstUserPageID) {
		return fmt.Errorf("%w: user owner %q claims reserved page %d", ErrIntegrityViolation, owner, pg)
	}
	return claimPageOwner(owners, pg, owner)
}

func verifyDiskHeaderAndCatalog(fm storage.IO, cat *catalog.Catalog) (uint32, error) {
	pageCount, err := fm.PageCount()
	if err != nil {
		return 0, fmt.Errorf("%w: stat file pages: %w", ErrIntegrityViolation, err)
	}
	if pageCount < storage.ReservedPageCount {
		return uint32(pageCount), fmt.Errorf("%w: file page count %d < reserved %d",
			ErrIntegrityViolation, pageCount, storage.ReservedPageCount)
	}

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	if err := fm.ReadPage(0, buf[:]); err != nil {
		return uint32(pageCount), fmt.Errorf("%w: read header0: %w", ErrIntegrityViolation, err)
	}
	var hdr storage.Header0
	if err := hdr.Decode(buf[:]); err != nil {
		return uint32(pageCount), fmt.Errorf("%w: decode header0: %w", ErrIntegrityViolation, err)
	}

	for pid := catalog.SysTablesPageID; pid <= catalog.SysEnumsPageID; pid++ {
		if err := verifyRawCatalogChain(fm, pid, uint32(pageCount), buf[:]); err != nil {
			return uint32(pageCount), err
		}
	}
	if cat != nil {
		for _, ovID := range cat.OverflowPageIDs() {
			if ovID < uint32(storage.FirstUserPageID) || ovID >= uint32(pageCount) {
				return uint32(pageCount), fmt.Errorf("%w: catalog overflow page %d out of bounds (pages=%d)",
					ErrIntegrityViolation, ovID, pageCount)
			}
			if err := fm.ReadPage(page.ID(ovID), buf[:]); err != nil {
				return uint32(
						pageCount,
					), fmt.Errorf(
						"%w: read catalog overflow page %d: %w",
						ErrIntegrityViolation,
						ovID,
						err,
					)
			}
			sp, err := page.WrapSlottedPageValue(buf[:])
			if err != nil {
				return uint32(
						pageCount,
					), fmt.Errorf(
						"%w: catalog overflow page %d: %w",
						ErrIntegrityViolation,
						ovID,
						err,
					)
			}
			if err := sp.VerifyChecksum(); err != nil {
				return uint32(
						pageCount,
					), fmt.Errorf(
						"%w: catalog overflow page %d checksum: %w",
						ErrIntegrityViolation,
						ovID,
						err,
					)
			}
		}
	}
	return uint32(pageCount), nil
}

func verifyRawCatalogChain(fm storage.IO, start, filePageCount uint32, buf []byte) error {
	seen := make(map[uint32]struct{}, 4)
	cur := start
	for cur != 0 {
		if cur >= filePageCount {
			return fmt.Errorf("%w: catalog page %d >= file page count %d", ErrIntegrityViolation, cur, filePageCount)
		}
		if _, dup := seen[cur]; dup {
			return fmt.Errorf("%w: catalog page chain cycle at page %d", ErrIntegrityViolation, cur)
		}
		seen[cur] = struct{}{}
		if err := fm.ReadPage(page.ID(cur), buf); err != nil {
			return fmt.Errorf("%w: read catalog page %d: %w", ErrIntegrityViolation, cur, err)
		}
		sp, err := page.WrapSlottedPageValue(buf)
		if err != nil {
			return fmt.Errorf("%w: catalog page %d: %w", ErrIntegrityViolation, cur, err)
		}
		if err := sp.VerifyChecksum(); err != nil {
			return fmt.Errorf("%w: catalog page %d checksum: %w", ErrIntegrityViolation, cur, err)
		}
		cur = uint32(sp.NextPageID())
	}
	return nil
}

func (db *Database) verifyFreeAndOrphanPages(
	owners map[uint32]string,
	filePageCount uint32,
) (map[uint32]struct{}, map[uint32]struct{}, error) {
	freeSet := make(map[uint32]struct{})
	db.pageMu.Lock()
	memFree := append([]uint32(nil), db.freePages...)
	var diskFreeHead page.ID
	if db.header != nil {
		diskFreeHead = db.header.FreeListHead
	}
	db.pageMu.Unlock()

	for _, pg := range memFree {
		if pg < uint32(storage.FirstUserPageID) {
			return nil, nil, fmt.Errorf("%w: freelist contains reserved page %d", ErrIntegrityViolation, pg)
		}
		if owner, live := owners[pg]; live {
			return nil, nil, fmt.Errorf("%w: freelist page %d still owned by %q", ErrIntegrityViolation, pg, owner)
		}
		if _, dup := freeSet[pg]; dup {
			return nil, nil, fmt.Errorf("%w: duplicate freelist page %d", ErrIntegrityViolation, pg)
		}
		freeSet[pg] = struct{}{}
	}

	vio := db.verifyIO()
	if vio != nil && diskFreeHead != 0 {
		buf := page.GetBuffer()
		defer page.PutBuffer(buf)
		diskSeen := make(map[uint32]struct{}, len(memFree)+4)
		cur := diskFreeHead
		for cur != 0 {
			pg := uint32(cur)
			if pg < uint32(storage.FirstUserPageID) || pg >= filePageCount {
				return nil, nil, fmt.Errorf("%w: disk freelist page %d out of bounds", ErrIntegrityViolation, pg)
			}
			if _, dup := diskSeen[pg]; dup {
				return nil, nil, fmt.Errorf("%w: disk freelist cycle at page %d", ErrIntegrityViolation, pg)
			}
			diskSeen[pg] = struct{}{}
			if owner, live := owners[pg]; live {
				return nil, nil, fmt.Errorf(
					"%w: disk freelist page %d still owned by %q",
					ErrIntegrityViolation,
					pg,
					owner,
				)
			}
			if err := vio.ReadPage(cur, buf[:]); err != nil {
				return nil, nil, fmt.Errorf("%w: read freelist page %d: %w", ErrIntegrityViolation, pg, err)
			}
			sp, err := page.WrapSlottedPageValue(buf[:])
			if err != nil {
				return nil, nil, fmt.Errorf("%w: freelist page %d: %w", ErrIntegrityViolation, pg, err)
			}
			if sp.PageType() != page.PageTypeFree {
				return nil, nil, fmt.Errorf(
					"%w: freelist page %d has type %d",
					ErrIntegrityViolation,
					pg,
					sp.PageType(),
				)
			}
			if err := sp.VerifyChecksum(); err != nil {
				return nil, nil, fmt.Errorf("%w: freelist page %d checksum: %w", ErrIntegrityViolation, pg, err)
			}
			freeSet[pg] = struct{}{}
			cur = sp.NextPageID()
		}
	}

	orphanSet := make(map[uint32]struct{})
	if db.orphans != nil {
		for _, pg := range db.orphans.Snapshot() {
			if pg < uint32(storage.FirstUserPageID) {
				return nil, nil, fmt.Errorf("%w: pending orphan is reserved page %d", ErrIntegrityViolation, pg)
			}
			if owner, live := owners[pg]; live {
				return nil, nil, fmt.Errorf(
					"%w: pending orphan page %d still owned by %q",
					ErrIntegrityViolation,
					pg,
					owner,
				)
			}
			if _, isFree := freeSet[pg]; isFree {
				return nil, nil, fmt.Errorf("%w: page %d in both orphans and freelist", ErrIntegrityViolation, pg)
			}
			orphanSet[pg] = struct{}{}
		}
	}
	return freeSet, orphanSet, nil
}

func (db *Database) verifyDiskPageCoverage(
	vio storage.IO,
	filePageCount uint32,
	owners map[uint32]string,
	freeSet map[uint32]struct{},
	orphanSet map[uint32]struct{},
	superseded map[uint32]struct{},
	tables []tableSnapshot,
) (int, error) {
	dirty := make(map[uint32]struct{})
	if db.pool != nil {
		for _, id := range db.pool.DirtyPageIDs() {
			dirty[uint32(id)] = struct{}{}
		}
	}
	for _, entry := range tables {
		entry.tbl.ReadLock()
		for _, idx := range entry.tbl.Indexes() {
			if tr := entry.tbl.IndexTree(idx.Name); tr != nil {
				for _, pid := range tr.CheckpointDirtyPageIDs() {
					dirty[pid] = struct{}{}
				}
			}
		}
		entry.tbl.ReadUnlock()
	}

	buf := page.GetBuffer()
	defer page.PutBuffer(buf)

	unaccounted := 0
	for pg := uint32(storage.FirstUserPageID); pg < filePageCount; pg++ {
		_, owned := owners[pg]
		_, freed := freeSet[pg]
		_, orphaned := orphanSet[pg]
		_, staleOv := superseded[pg]
		if !owned && !freed && !orphaned && !staleOv {
			unaccounted++
			return unaccounted, fmt.Errorf("%w: unaccounted physical page %d on disk", ErrIntegrityViolation, pg)
		}
		if _, isDirty := dirty[pg]; isDirty {
			continue
		}
		if err := vio.ReadPage(page.ID(pg), buf[:]); err != nil {
			return unaccounted, fmt.Errorf("%w: read physical page %d: %w", ErrIntegrityViolation, pg, err)
		}
		if isAllZeroPage(buf[:page.PageSize]) {
			continue
		}
		sp, err := page.WrapSlottedPageValue(buf[:])
		if err != nil {
			return unaccounted, fmt.Errorf("%w: physical page %d layout: %w", ErrIntegrityViolation, pg, err)
		}
		if err := sp.VerifyChecksum(); err != nil {
			return unaccounted, fmt.Errorf("%w: physical page %d checksum: %w", ErrIntegrityViolation, pg, err)
		}
	}
	return unaccounted, nil
}

func isAllZeroPage(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func verifyForeignKeys(cat *catalog.Catalog, tables []tableSnapshot) (int, error) {
	if cat == nil {
		return 0, nil
	}
	byName := make(map[string]*table.Table, len(tables))
	for _, entry := range tables {
		byName[entry.name] = entry.tbl
	}

	checked := 0
	for _, child := range tables {
		catTbl, ok := cat.GetTableByName(child.name)
		if !ok {
			continue
		}
		cols, _ := cat.GetColumnsByTableID(catTbl.TableID)
		for ci, col := range cols {
			if col.ForeignKey == nil {
				continue
			}
			checked++
			parentTbl := byName[col.ForeignKey.RefTable]
			if parentTbl == nil {
				return checked, fmt.Errorf("%w: FK on %s refers to missing table %q",
					ErrIntegrityViolation, child.name, col.ForeignKey.RefTable)
			}
			refKeys, refMeta, err := collectParentColumnKeys(parentTbl, col.ForeignKey.RefColumn)
			if err != nil {
				return checked, fmt.Errorf("%w: collect FK parent keys %s.%s: %w",
					ErrIntegrityViolation, col.ForeignKey.RefTable, col.ForeignKey.RefColumn, err)
			}
			if err := checkChildForeignKey(child.name, child.tbl, ci, col.ForeignKey, refMeta, refKeys); err != nil {
				return checked, err
			}
		}
	}
	return checked, nil
}

func collectParentColumnKeys(
	parent *table.Table,
	refCol string,
) (map[string]struct{}, index.KeyMeta, error) {
	colIdx := -1
	var meta index.KeyMeta
	for i, cm := range parent.ColumnMeta() {
		if cm.Name == refCol {
			colIdx = i
			meta = cm.KeyMeta()
			break
		}
	}
	if colIdx < 0 {
		return nil, index.KeyMeta{}, fmt.Errorf("missing referenced column %q", refCol)
	}

	keys := make(map[string]struct{})
	iter, err := parent.Scan()
	if err != nil {
		return nil, meta, err
	}
	defer func() { _ = iter.Close() }()

	var buf []byte
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, meta, rerr
		}
		if colIdx >= len(row.Values) || row.Values[colIdx] == nil {
			continue
		}
		enc, ok, err := index.EncodeIndexKeyInto(buf[:0], meta, row.Values[colIdx])
		if err != nil {
			return nil, meta, err
		}
		buf = enc
		if ok {
			keys[string(enc)] = struct{}{}
		}
	}
	return keys, meta, nil
}

func checkChildForeignKey(
	childName string,
	childTbl *table.Table,
	colIdx int,
	fk *catalog.ForeignKey,
	refMeta index.KeyMeta,
	refKeys map[string]struct{},
) error {
	iter, err := childTbl.Scan()
	if err != nil {
		return fmt.Errorf("%w: scan child %q for FK: %w", ErrIntegrityViolation, childName, err)
	}
	defer func() { _ = iter.Close() }()

	var buf []byte
	for {
		row, rerr := iter.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("%w: iterate child %q for FK: %w", ErrIntegrityViolation, childName, rerr)
		}
		if colIdx >= len(row.Values) || row.Values[colIdx] == nil {
			continue
		}
		enc, ok, err := index.EncodeIndexKeyInto(buf[:0], refMeta, row.Values[colIdx])
		if err != nil {
			return fmt.Errorf("%w: encode FK value in %q: %w", ErrIntegrityViolation, childName, err)
		}
		buf = enc
		if ok {
			if _, exists := refKeys[string(enc)]; !exists {
				return fmt.Errorf("%w: dangling FK in %s.%d -> %s.%s (row %v)",
					ErrIntegrityViolation, childName, colIdx, fk.RefTable, fk.RefColumn, row.RowID)
			}
		}
	}
	return nil
}

// VerifyWALReplayIdempotency copies dbPath and its companion WAL into a scratch
// directory next to dbPath, verifies that replaying the WAL a second time
// produces zero additional page writes and identical database file bytes, then
// opens the copied database and runs VerifyIntegrity.
func VerifyWALReplayIdempotency(dbPath string) error {
	dir, err := os.MkdirTemp(filepath.Dir(dbPath), "verify-wal-idem-*")
	if err != nil {
		return fmt.Errorf("create temp dir for WAL idempotency: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	copyDBPath := filepath.Join(dir, filepath.Base(dbPath))
	if err := copyFileContents(dbPath, copyDBPath); err != nil {
		return fmt.Errorf("copy db file: %w", err)
	}
	srcWALPath := dbPath + ".wal"
	copyWALPath := copyDBPath + ".wal"
	if info, statErr := os.Stat(srcWALPath); statErr == nil && info.Size() > 0 {
		if err := copyFileContents(srcWALPath, copyWALPath); err != nil {
			return fmt.Errorf("copy wal file: %w", err)
		}
		fm, err := storage.OpenFileManager(copyDBPath, os.O_RDWR)
		if err != nil {
			return fmt.Errorf("open copied db for replay: %w", err)
		}
		rec1, err := wal.RecoverWALFile(copyWALPath)
		if err != nil {
			_ = fm.Close()
			return fmt.Errorf("%w: first WAL analysis: %w", ErrIntegrityViolation, err)
		}
		if rec1.FrameCount() > 0 {
			if _, err := rec1.RedoFile(copyWALPath, fm); err != nil {
				_ = fm.Close()
				return fmt.Errorf("%w: first WAL redo: %w", ErrIntegrityViolation, err)
			}
		}
		if err := fm.Sync(); err != nil {
			_ = fm.Close()
			return fmt.Errorf("sync after first redo: %w", err)
		}
		before, err := os.ReadFile(copyDBPath)
		if err != nil {
			_ = fm.Close()
			return fmt.Errorf("read db after first redo: %w", err)
		}

		// Replay the exact same truncated WAL a second time without modifying the DB between passes.
		rec2, err := wal.RecoverWALFile(copyWALPath)
		if err != nil {
			_ = fm.Close()
			return fmt.Errorf("%w: second WAL analysis: %w", ErrIntegrityViolation, err)
		}
		if rec2.FrameCount() > 0 {
			applied2, err := rec2.RedoFile(copyWALPath, fm)
			if err != nil {
				_ = fm.Close()
				return fmt.Errorf("%w: second WAL redo: %w", ErrIntegrityViolation, err)
			}
			if applied2 != 0 {
				_ = fm.Close()
				return fmt.Errorf("%w: second WAL redo applied %d frames, want 0 (not idempotent)",
					ErrIntegrityViolation, applied2)
			}
		}
		if err := fm.Sync(); err != nil {
			_ = fm.Close()
			return fmt.Errorf("sync after second redo: %w", err)
		}
		after, err := os.ReadFile(copyDBPath)
		if err != nil {
			_ = fm.Close()
			return fmt.Errorf("read db after second redo: %w", err)
		}
		if !bytes.Equal(before, after) {
			_ = fm.Close()
			return fmt.Errorf("%w: database bytes changed on second WAL replay", ErrIntegrityViolation)
		}
		_ = fm.Close()
	}

	reopened, err := Open(copyDBPath)
	if err != nil {
		return fmt.Errorf("%w: reopen recovered copy: %w", ErrIntegrityViolation, err)
	}
	if _, verr := reopened.VerifyIntegrity(); verr != nil {
		_ = reopened.Close()
		return verr
	}
	if err := reopened.Close(); err != nil {
		return fmt.Errorf("close recovered copy: %w", err)
	}
	return nil
}

func copyFileContents(src, dst string) error {
	cleanSrc := filepath.Clean(src)
	cleanDst := filepath.Clean(dst)
	data, err := os.ReadFile(cleanSrc)
	if err != nil {
		return err
	}
	return os.WriteFile(cleanDst, data, 0o600) //nolint:gosec // scratch copy within temporary verification dir
}
