package pager

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ghala.dev/internal/page"
	"ghala.dev/internal/vfs"
)

// Pager coordinates Format v1 database and WAL I/O, SWMR snapshots, and the Clock buffer pool.
type Pager struct {
	fs                  vfs.FS
	dbPath              string
	dbFile              vfs.File
	lockFile            vfs.File
	walFile             vfs.File
	sb                  *page.Superblock
	cipher              *page.Cipher
	encryptionKey       []byte
	pool                *bufferPool
	walIndex            *WALIndex
	usableSize          int
	reservedBytes       uint16
	readOnly            bool
	durability          DurabilityMode
	walGen              uint64
	nowFn               func() time.Time
	autoCkptPages       uint32
	disableAutoCkpt     bool
	maxWALSizeBytes     int64
	resetThresholdBytes int64
	ckptSem             chan struct{}
	writeSem            chan struct{}
	stateMu             sync.RWMutex
	closing             bool
	closed              bool
	brokenErr           error
	diskMeta            page.SuperblockMeta
	activeWriteTx       *WriteTx
	readerHead          *ReadTx
	readerTail          *ReadTx
	readersZeroCh       chan struct{}
	readerDrainCh       chan struct{}
	nextReaderID        uint64
	trackReaderStacks   bool
	nextTxID            uint64
	nextLSN             uint64
	walWriteOffset      int64
	walWriteBuf         []byte
	ckptReadBuf         []byte
	ckptWriteBuf        []byte
	freelistScratch     []page.ID
	availCount          uint32
	pendingCount        uint32
	pendingFree         []pendingFreeBatch
	pendingSet          map[page.ID]uint64
	freeBitmap          freeBitmap
	freeBitmapLoaded    bool

	batchMu           sync.Mutex
	batchLeaderActive bool
	pendingUpdates    []*updateReq

	autoCkptWakeCh chan struct{}
	bgCtx          context.Context
	bgCancel       context.CancelFunc
	bgDone         chan struct{}

	activeReaders        atomic.Int64
	walSizeBytes         atomic.Int64
	inPlaceSlotReuses    atomic.Uint64
	walFramesWritten     atomic.Uint64
	walFramesCommitted   atomic.Uint64
	walFramesReplayed    atomic.Uint64
	backgroundErrors     atomic.Uint64
	checkpointsCompleted atomic.Uint64

	logger               *slog.Logger
	commitTrace          func(CommitTraceInfo)
	nonceWarn80          atomic.Bool
	nonceWarn95          atomic.Bool
	lastBlockedReaderLSN atomic.Uint64
}

func validateOpenOptions(dbPath string, opts Options) error {
	if dbPath == "" {
		return fmt.Errorf("%w: empty dbPath", vfs.ErrInvalidOptions)
	}
	if opts.ReadOnly && opts.NoCreate {
		return fmt.Errorf("%w: ReadOnly and NoCreate cannot both be set", vfs.ErrInvalidOptions)
	}
	if !opts.Durability.Valid() {
		return fmt.Errorf("%w: invalid durability mode %d", vfs.ErrInvalidOptions, opts.Durability)
	}
	if len(opts.EncryptionKey) != 0 && len(opts.EncryptionKey) != 32 {
		return page.ErrInvalidKey
	}
	if len(opts.EncryptionKey) == 0 {
		if opts.ReservedBytes != 0 {
			return page.ErrInvalidReserve
		}
	} else if opts.ReservedBytes != 0 &&
		(opts.ReservedBytes < page.MinEncryptedReserve || opts.ReservedBytes > page.MaxEncryptedReserve) {
		return page.ErrInvalidReserve
	}
	return nil
}

func wrapLockError(dbPath string, err error) error {
	if errors.Is(err, vfs.ErrLocked) {
		return fmt.Errorf("pager: cannot acquire advisory lock on %q (held by another process): %w", dbPath, err)
	}
	return err
}

func parentDir(p string) string {
	if strings.ContainsRune(p, '\\') {
		return filepath.Dir(p)
	}
	return path.Dir(p)
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func traceCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Open opens or creates a Format v1 database at dbPath according to opts.
func Open(ctx context.Context, dbPath string, opts Options) (*Pager, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := validateOpenOptions(dbPath, opts); err != nil {
		return nil, err
	}

	fsys := opts.FS
	if fsys == nil {
		fsys = vfs.NewOSFS()
	}

	var (
		p   *Pager
		err error
	)
	if opts.ReadOnly {
		p, err = openReadOnly(fsys, dbPath, opts)
	} else {
		p, err = openReadWrite(fsys, dbPath, opts)
	}
	if err != nil {
		return nil, err
	}
	replayed := p.walFramesReplayed.Load()
	logCtx := ctx
	if logCtx == nil {
		logCtx = context.Background()
	}
	if replayed > 0 && p.logger != nil && p.logger.Enabled(logCtx, slog.LevelInfo) {
		p.logger.InfoContext(logCtx, "wal recovery complete",
			slog.Uint64("wal_frames_replayed", replayed),
			slog.Int64("wal_size_bytes", p.walSizeBytes.Load()),
		)
	}
	return p, nil
}

func openReadOnly(fsys vfs.FS, dbPath string, opts Options) (*Pager, error) {
	lockFile, err := fsys.Open(dbPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
	if err != nil {
		return nil, wrapLockError(dbPath, err)
	}

	var (
		dbFile  = lockFile
		walFile vfs.File
	)
	cleanup := func() {
		if walFile != nil {
			_ = walFile.Close()
		}
		if dbFile != nil && dbFile != lockFile {
			_ = dbFile.Close()
		}
		if lockFile != nil {
			_ = lockFile.Unlock()
			_ = lockFile.Close()
		}
	}

	// Zero-write read-only recovery: if a committed .vacuum-tmp image exists, read
	// directly from it (with no pre-vacuum WAL replay) while keeping LockShared on dbPath.
	tmpFile, tmpSize, tmpSB, tmpCipher, tmpErr := validateVacuumTempFile(
		fsys, dbPath+VacuumTmpSuffix, opts.EncryptionKey, opts.ReservedBytes, opts.ReservedBytes != 0, true,
	)
	if tmpErr == nil {
		dbFile = tmpFile
		rec := emptyRecoveredWAL(tmpSB, tmpCipher, 0)
		p, perr := newPagerInstance(fsys, dbPath, dbFile, nil, tmpSB, tmpCipher, opts, rec, true)
		if perr != nil {
			cleanup()
			return nil, perr
		}
		p.lockFile = lockFile
		return p, nil
	}
	if !errors.Is(tmpErr, vfs.ErrNotExist) {
		cleanup()
		return nil, tmpErr
	}
	_ = tmpSize

	dbSize, err := dbFile.Size()
	if err != nil {
		cleanup()
		return nil, err
	}
	if dbSize < page.PageSize {
		cleanup()
		return nil, page.ErrCorruptSuperblock
	}

	var page0Buf page.Buffer
	if err := readFullAt(dbFile, page0Buf[:], 0); err != nil {
		cleanup()
		if errors.Is(err, io.EOF) {
			return nil, page.ErrCorruptSuperblock
		}
		return nil, err
	}

	sb, cipher, err := page.DecodeSuperblock(&page0Buf, opts.EncryptionKey, true)
	if err != nil {
		cleanup()
		return nil, err
	}
	if opts.ReservedBytes != 0 && opts.ReservedBytes != sb.ReservedBytesPerPage {
		cleanup()
		return nil, page.ErrInvalidReserve
	}
	if dbSize < int64(sb.Meta.TotalPages)*page.PageSize {
		cleanup()
		return nil, page.ErrCorruptSuperblock
	}

	walPath := dbPath + "-wal"
	var walSize int64
	walFile, err = fsys.Open(walPath, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockNone})
	if err != nil {
		if !errors.Is(err, vfs.ErrNotExist) {
			cleanup()
			return nil, err
		}
		walFile = nil
	} else {
		walSize, err = walFile.Size()
		if err != nil {
			cleanup()
			return nil, err
		}
	}

	rec, err := recoverWAL(walFile, walSize, sb, cipher, true)
	if err != nil {
		cleanup()
		return nil, err
	}

	return newPagerInstance(fsys, dbPath, dbFile, walFile, sb, cipher, opts, rec, true)
}

func openReadWrite(fsys vfs.FS, dbPath string, opts Options) (*Pager, error) {
	walPath := dbPath + "-wal"
	var dbFile, walFile vfs.File
	var createdDB, createdWAL, initializedEmptyDB bool

	cleanup := func() {
		if initializedEmptyDB && dbFile != nil {
			_ = dbFile.Truncate(0)
		}
		if walFile != nil {
			_ = walFile.Close()
			walFile = nil
		}
		if dbFile != nil {
			_ = dbFile.Close()
			dbFile = nil
		}
		if createdWAL {
			_ = fsys.Remove(walPath)
		}
		if createdDB {
			_ = fsys.Remove(dbPath)
		}
	}

	var err error
	dbFile, createdDB, err = openExclusiveCreate(fsys, dbPath, vfs.LockExclusive, !opts.NoCreate)
	if err != nil {
		return nil, wrapLockError(dbPath, err)
	}

	var (
		sb         *page.Superblock
		cipher     *page.Cipher
		fromVacTmp bool
	)
	fromVacTmp, sb, cipher, err = recoverVacuumTmpOnRWOpen(fsys, dbPath, dbFile, opts)
	if err != nil {
		cleanup()
		return nil, err
	}

	if fromVacTmp {
		createdDB = false
		initializedEmptyDB = false
	} else {
		var dbSize int64
		dbSize, err = dbFile.Size()
		if err != nil {
			cleanup()
			return nil, err
		}
		if dbSize == 0 {
			if opts.NoCreate {
				cleanup()
				return nil, page.ErrCorruptSuperblock
			}
			sb, cipher, err = page.NewSuperblock(opts.EncryptionKey, opts.ReservedBytes)
			if err != nil {
				cleanup()
				return nil, err
			}
			var page0Buf page.Buffer
			if err := sb.EncodeFull(&page0Buf, cipher); err != nil {
				cleanup()
				return nil, err
			}
			if !createdDB {
				initializedEmptyDB = true
			}
			if err := writeFullAt(dbFile, page0Buf[:], 0); err != nil {
				cleanup()
				return nil, err
			}
		} else {
			if dbSize < page.PageSize {
				cleanup()
				return nil, page.ErrCorruptSuperblock
			}
			var page0Buf page.Buffer
			if err := readFullAt(dbFile, page0Buf[:], 0); err != nil {
				cleanup()
				if errors.Is(err, io.EOF) {
					return nil, page.ErrCorruptSuperblock
				}
				return nil, err
			}
			sb, cipher, err = page.DecodeSuperblock(&page0Buf, opts.EncryptionKey, false)
			if err != nil {
				cleanup()
				return nil, err
			}
			if opts.ReservedBytes != 0 && opts.ReservedBytes != sb.ReservedBytesPerPage {
				cleanup()
				return nil, page.ErrInvalidReserve
			}
			if dbSize < int64(sb.Meta.TotalPages)*page.PageSize {
				cleanup()
				return nil, page.ErrCorruptSuperblock
			}
		}
	}

	walFile, createdWAL, err = openExclusiveCreate(fsys, walPath, vfs.LockNone, true)
	if err != nil {
		cleanup()
		return nil, err
	}

	walSize, err := walFile.Size()
	if err != nil {
		cleanup()
		return nil, err
	}

	rec, err := recoverWAL(walFile, walSize, sb, cipher, false)
	if err != nil {
		cleanup()
		return nil, err
	}

	// Unconditional rw Open media durability barrier.
	if err := dbFile.Sync(vfs.SyncFull); err != nil {
		cleanup()
		return nil, err
	}
	if err := walFile.Sync(vfs.SyncFull); err != nil {
		cleanup()
		return nil, err
	}
	if err := fsys.SyncDir(parentDir(dbPath)); err != nil {
		cleanup()
		return nil, err
	}

	return newPagerInstance(fsys, dbPath, dbFile, walFile, sb, cipher, opts, rec, false)
}

func openExclusiveCreate(fsys vfs.FS, filePath string, lock vfs.LockMode, allowCreate bool) (vfs.File, bool, error) {
	f, err := fsys.Open(filePath, vfs.OpenOptions{ReadOnly: false, Create: false, Lock: lock})
	if err == nil {
		return f, false, nil
	}
	if !allowCreate || !errors.Is(err, vfs.ErrNotExist) {
		return nil, false, err
	}
	f, err = fsys.Open(filePath, vfs.OpenOptions{ReadOnly: false, Create: true, Exclusive: true, Lock: lock})
	if err == nil {
		return f, true, nil
	}
	if errors.Is(err, vfs.ErrExist) {
		f, err = fsys.Open(filePath, vfs.OpenOptions{ReadOnly: false, Create: false, Lock: lock})
		return f, false, err
	}
	return nil, false, err
}

// OpenReaderAt opens a read-only Pager backed by r with caller-supplied pager Options.
func OpenReaderAt(r io.ReaderAt, size int64, opts Options) (*Pager, error) {
	dbFile, err := vfs.NewReaderAtFile(r, size)
	if err != nil {
		return nil, err
	}
	checkOpts := opts
	checkOpts.ReadOnly = true
	if err := validateOpenOptions("readerat", checkOpts); err != nil {
		_ = dbFile.Close()
		return nil, err
	}
	if size < page.PageSize {
		_ = dbFile.Close()
		return nil, page.ErrCorruptSuperblock
	}

	var page0Buf page.Buffer
	if err := readFullAt(dbFile, page0Buf[:], 0); err != nil {
		_ = dbFile.Close()
		if errors.Is(err, io.EOF) {
			return nil, page.ErrCorruptSuperblock
		}
		return nil, err
	}

	sb, cipher, err := page.DecodeSuperblock(&page0Buf, opts.EncryptionKey, true)
	if err != nil {
		_ = dbFile.Close()
		return nil, err
	}
	if opts.ReservedBytes != 0 && opts.ReservedBytes != sb.ReservedBytesPerPage {
		_ = dbFile.Close()
		return nil, page.ErrInvalidReserve
	}
	if size < int64(sb.Meta.TotalPages)*page.PageSize {
		_ = dbFile.Close()
		return nil, page.ErrCorruptSuperblock
	}

	normOpts := Options{
		ReadOnly:          true,
		EncryptionKey:     opts.EncryptionKey,
		ReservedBytes:     sb.ReservedBytesPerPage,
		CacheSizeBytes:    opts.CacheSizeBytes,
		Logger:            opts.Logger,
		Now:               opts.Now,
		TrackReaderStacks: opts.TrackReaderStacks,
	}
	rec := emptyRecoveredWAL(sb, cipher, 0)
	p, err := newPagerInstance(nil, "", dbFile, nil, sb, cipher, normOpts, rec, true)
	if err != nil {
		_ = dbFile.Close()
		return nil, err
	}
	return p, nil
}

func newPagerInstance(
	fsys vfs.FS,
	dbPath string,
	dbFile vfs.File,
	walFile vfs.File,
	sb *page.Superblock,
	cipher *page.Cipher,
	opts Options,
	rec recoveredWAL,
	readOnly bool,
) (*Pager, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	autoCkptPages := opts.AutoCheckpointPages
	if autoCkptPages == 0 {
		autoCkptPages = DefaultAutoCheckpointPages
	}
	resetThresholdBytes := int64(WALHeaderSize) +
		int64(autoCkptPages)*int64(WALFrameHeaderSize+page.PageSize)

	_, latestMeta := rec.walIndex.LatestSnapshot()
	p := &Pager{
		fs:                  fsys,
		dbPath:              dbPath,
		dbFile:              dbFile,
		walFile:             walFile,
		sb:                  sb,
		cipher:              cipher,
		encryptionKey:       bytes.Clone(opts.EncryptionKey),
		walIndex:            rec.walIndex,
		usableSize:          sb.UsableSize(),
		reservedBytes:       sb.ReservedBytesPerPage,
		readOnly:            readOnly,
		durability:          opts.Durability,
		walGen:              sb.Meta.WALGeneration,
		nowFn:               nowFn,
		logger:              opts.Logger,
		commitTrace:         opts.CommitTrace,
		trackReaderStacks:   opts.TrackReaderStacks,
		autoCkptPages:       autoCkptPages,
		disableAutoCkpt:     readOnly || opts.DisableAutoCheckpoint,
		maxWALSizeBytes:     opts.MaxWALSizeBytes,
		resetThresholdBytes: resetThresholdBytes,
		ckptSem:             make(chan struct{}, 1),
		writeSem:            make(chan struct{}, 1),
		diskMeta:            sb.Meta,
		nextTxID:            rec.nextTxID,
		nextLSN:             rec.nextLSN,
		walWriteOffset:      rec.walWriteOffset,
		availCount:          latestMeta.FreeListTotalPages,
		pendingSet:          make(map[page.ID]uint64),
	}
	p.walSizeBytes.Store(rec.walSizeBytes)
	p.walFramesReplayed.Store(rec.replayedFrames)

	pool, err := newBufferPool(
		opts.CacheSizeBytes,
		p.usableSize,
		p.loadPageFromStorage,
		p.loadPageFromWAL,
		p.spillActiveTxPage,
	)
	if err != nil {
		return nil, err
	}
	p.pool = pool

	if !p.disableAutoCkpt {
		p.autoCkptWakeCh = make(chan struct{}, 1)
		p.bgCtx, p.bgCancel = context.WithCancel(context.Background())
		p.bgDone = make(chan struct{})
		go p.autoCheckpointLoop()
		p.maybeWakeAutoCheckpoint()
	}
	return p, nil
}

func (p *Pager) loadPageFromStorage(
	ctx context.Context,
	id page.ID,
	inWAL bool,
	walLSN uint64,
	walOffset int64,
	dst *page.Buffer,
) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	if inWAL {
		if err := readFullAt(p.walFile, dst[:], walOffset+WALFrameHeaderSize); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, ErrCorruptWAL
			}
			return 0, err
		}
		if err := page.OpenPage(dst, dst, id, p.sb.DBSalt, p.usableSize, p.cipher); err != nil {
			return 0, err
		}
		return walLSN, nil
	}

	dbOff := int64(id) * page.PageSize
	if err := readFullAt(p.dbFile, dst[:], dbOff); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, page.ErrCorruptPage
		}
		return 0, err
	}
	if err := page.OpenPage(dst, dst, id, p.sb.DBSalt, p.usableSize, p.cipher); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(dst[8:16]), nil
}

func (p *Pager) loadPageFromWAL(
	ctx context.Context,
	id page.ID,
	_ uint64,
	walOffset int64,
	dst *page.Buffer,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := readFullAt(p.walFile, dst[:], walOffset+WALFrameHeaderSize); err != nil {
		if errors.Is(err, io.EOF) {
			return ErrCorruptWAL
		}
		return err
	}
	return page.OpenPage(dst, dst, id, p.sb.DBSalt, p.usableSize, p.cipher)
}

func (p *Pager) spillActiveTxPage(ctx context.Context, txID uint64, id page.ID, buf *page.Buffer) (uint64, error) {
	p.stateMu.RLock()
	tx := p.activeWriteTx
	broken := p.brokenErr
	p.stateMu.RUnlock()
	if broken != nil {
		return 0, broken
	}
	if tx == nil || tx.id != txID {
		return 0, ErrTxClosed
	}
	return tx.spillPage(ctx, id, buf)
}

func (p *Pager) getBrokenErr() error {
	p.stateMu.RLock()
	err := p.brokenErr
	p.stateMu.RUnlock()
	return err
}

func (p *Pager) fenceBroken(err error) {
	p.stateMu.Lock()
	if p.brokenErr == nil {
		p.brokenErr = err
	}
	p.stateMu.Unlock()
}

func (p *Pager) updateWALSizeMax(newSize int64) {
	for {
		cur := p.walSizeBytes.Load()
		if newSize <= cur {
			return
		}
		if p.walSizeBytes.CompareAndSwap(cur, newSize) {
			return
		}
	}
}

// ReadOnly reports whether the pager was opened in read-only mode.
func (p *Pager) ReadOnly() bool {
	return p.readOnly
}

// UsableSize returns the usable byte capacity per non-superblock page.
func (p *Pager) UsableSize() int {
	return p.usableSize
}

// ReservedBytesPerPage returns the reserved trailing byte count per page.
func (p *Pager) ReservedBytesPerPage() uint16 {
	return p.reservedBytes
}

// Stats returns a snapshot of buffer pool, WAL, and reader telemetry.
func (p *Pager) Stats() Stats {
	p.stateMu.RLock()
	activeReaders := p.activeReaders.Load()
	availCount := p.availCount
	pendingCount := p.pendingCount
	encWrites := p.cipher.EncryptedWrites()
	var oldestLSN uint64
	var oldestStartedAt time.Time
	hasOldest := p.readerHead != nil
	if hasOldest {
		oldestLSN = p.readerHead.snapshotLSN
		oldestStartedAt = p.readerHead.startedAt
	}
	p.stateMu.RUnlock()

	var oldestAge time.Duration
	if hasOldest && activeReaders > 0 {
		now := p.nowFn()
		if age := now.Sub(oldestStartedAt); age > 0 {
			oldestAge = age
		}
	}

	return Stats{
		CacheHits:            p.pool.totalHits(),
		CacheMisses:          p.pool.misses.Load(),
		CacheEvictions:       p.pool.evictions.Load(),
		DirtySpills:          p.pool.dirtySpills.Load(),
		InPlaceSlotReuses:    p.inPlaceSlotReuses.Load(),
		WALFramesWritten:     p.walFramesWritten.Load(),
		WALFramesCommitted:   p.walFramesCommitted.Load(),
		WALFramesReplayed:    p.walFramesReplayed.Load(),
		BackgroundErrors:     p.backgroundErrors.Load(),
		EncryptedPageWrites:  encWrites,
		WALSizeBytes:         p.walSizeBytes.Load(),
		ActiveReaders:        activeReaders,
		PinnedFrames:         p.pool.pinnedFrames.Load(),
		OldestReaderLSN:      oldestLSN,
		OldestReaderAge:      oldestAge,
		CheckpointsCompleted: p.checkpointsCompleted.Load(),
		FreePagesAvailable:   availCount,
		FreePagesPending:     pendingCount,
	}
}

type rawActiveReader struct {
	info ActiveReaderInfo
	pcs  []uintptr
}

// ActiveReadersSnapshot returns diagnostic details for every currently open ReadTx
// in oldest-to-newest order, or nil if closed or no readers are active.
func (p *Pager) ActiveReadersSnapshot() []ActiveReaderInfo {
	if p == nil {
		return nil
	}
	now := p.nowFn()
	p.stateMu.RLock()
	if p.closed || p.closing || p.readerHead == nil {
		p.stateMu.RUnlock()
		return nil
	}
	latestCommitted, _ := p.walIndex.LatestSnapshot()
	walNeedsReset := p.walSizeBytes.Load() > WALHeaderSize
	var raw []rawActiveReader
	for cur := p.readerHead; cur != nil; cur = cur.nextReader {
		age := max(now.Sub(cur.startedAt), 0)
		raw = append(raw, rawActiveReader{
			info: ActiveReaderInfo{
				ReaderID:                 cur.id,
				SnapshotLSN:              cur.snapshotLSN,
				Age:                      age,
				BlockingCheckpointStage1: cur.snapshotLSN < latestCommitted,
				BlockingWALReset:         walNeedsReset,
			},
			pcs: cur.stackPCs,
		})
	}
	p.stateMu.RUnlock()

	out := make([]ActiveReaderInfo, len(raw))
	for i := range raw {
		out[i] = raw[i].info
		if len(raw[i].pcs) > 0 {
			out[i].Stack = formatStackFrames(raw[i].pcs)
		}
	}
	return out
}

func formatStackFrames(pcs []uintptr) string {
	frames := runtime.CallersFrames(pcs)
	var b strings.Builder
	for {
		fr, more := frames.Next()
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s\n\t%s:%d", fr.Function, fr.File, fr.Line)
		if !more {
			break
		}
	}
	return b.String()
}

// BeginRead starts a snapshot read transaction.
// It normally completes without blocking, but waits briefly if ReplaceFromVacuumTemp
// is draining active readers to swap the database file.
func (p *Pager) BeginRead() (*ReadTx, error) {
	return p.BeginReadContext(context.Background())
}

// BeginReadContext starts a snapshot read transaction, honoring ctx if it must
// wait while ReplaceFromVacuumTemp drains active readers.
func (p *Pager) BeginReadContext(ctx context.Context) (*ReadTx, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	var stackPCs []uintptr
	if p.trackReaderStacks {
		var buf [32]uintptr
		if n := runtime.Callers(2, buf[:]); n > 0 {
			stackPCs = make([]uintptr, n)
			copy(stackPCs, buf[:n])
		}
	}
	for {
		p.stateMu.Lock()
		if p.closed || p.closing {
			p.stateMu.Unlock()
			return nil, ErrClosed
		}
		if p.brokenErr != nil {
			err := p.brokenErr
			p.stateMu.Unlock()
			return nil, err
		}
		if p.readerDrainCh != nil {
			drainCh := p.readerDrainCh
			p.stateMu.Unlock()
			if ctx != nil {
				select {
				case <-drainCh:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			} else {
				<-drainCh
			}
			continue
		}
		break
	}
	startedAt := p.nowFn()
	snapLSN, meta := p.walIndex.LatestSnapshot()
	if p.readerTail != nil && startedAt.Before(p.readerTail.startedAt) {
		startedAt = p.readerTail.startedAt
	}
	p.nextReaderID++
	tx := &ReadTx{
		pager:       p,
		id:          p.nextReaderID,
		snapshotLSN: snapLSN,
		meta:        meta,
		startedAt:   startedAt,
		stackPCs:    stackPCs,
	}
	tx.pins.init(p.pool)
	if p.readerTail != nil {
		tx.prevReader = p.readerTail
		p.readerTail.nextReader = tx
		p.readerTail = tx
	} else {
		p.readerHead = tx
		p.readerTail = tx
		p.readersZeroCh = make(chan struct{})
	}
	p.activeReaders.Add(1)
	p.stateMu.Unlock()
	return tx, nil
}

func (p *Pager) unlinkReader(tx *ReadTx) {
	tx.pins.releaseAll()
	p.stateMu.Lock()
	if tx.prevReader != nil {
		tx.prevReader.nextReader = tx.nextReader
	} else if p.readerHead == tx {
		p.readerHead = tx.nextReader
	}
	if tx.nextReader != nil {
		tx.nextReader.prevReader = tx.prevReader
	} else if p.readerTail == tx {
		p.readerTail = tx.prevReader
	}
	tx.prevReader = nil
	tx.nextReader = nil
	p.activeReaders.Add(-1)
	if p.readerHead == nil {
		if p.readersZeroCh != nil {
			close(p.readersZeroCh)
			p.readersZeroCh = nil
		}
		if p.lastBlockedReaderLSN.Load() != 0 {
			p.lastBlockedReaderLSN.Store(0)
		}
	}
	p.promotePendingFreeLocked()
	p.stateMu.Unlock()
	p.maybeWakeAutoCheckpoint()
}

// View runs fn inside a managed read-only snapshot transaction.
func (p *Pager) View(ctx context.Context, fn func(tx *ReadTx) error) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("%w: nil View callback", vfs.ErrInvalidOptions)
	}
	tx, err := p.BeginReadContext(ctx)
	if err != nil {
		return err
	}
	tx.managed = true
	defer tx.closeManaged()
	return fn(tx)
}

// BeginWrite acquires writer serialization and starts a read-write transaction.
func (p *Pager) BeginWrite(ctx context.Context) (*WriteTx, error) {
	return p.beginWriteInternal(ctx, false)
}

// TryBeginWrite attempts to acquire writer serialization without blocking,
// returning ErrBusy immediately if any writer or checkpoint holds the write gate.
func (p *Pager) TryBeginWrite(ctx context.Context) (*WriteTx, error) {
	return p.beginWriteInternal(ctx, true)
}

func (p *Pager) beginWriteInternal(ctx context.Context, noWait bool) (*WriteTx, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	p.stateMu.RLock()
	closed := p.closed || p.closing
	readOnly := p.readOnly
	broken := p.brokenErr
	p.stateMu.RUnlock()

	if closed {
		return nil, ErrClosed
	}
	if readOnly {
		return nil, ErrReadOnly
	}
	if broken != nil {
		return nil, broken
	}

	for {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if err := p.acquireWriteSem(ctx, ctx, noWait); err != nil {
			return nil, err
		}
		if p.maxWALSizeBytes > 0 && p.walSizeBytes.Load() >= p.maxWALSizeBytes {
			<-p.writeSem
			if noWait {
				p.logWALSizeLimitExceeded()
				return nil, ErrWALSizeLimitExceeded
			}
			if err := p.enforceMaxWALSize(ctx); err != nil {
				return nil, err
			}
			continue
		}

		p.stateMu.Lock()
		if p.closed || p.closing {
			p.stateMu.Unlock()
			<-p.writeSem
			return nil, ErrClosed
		}
		if p.brokenErr != nil {
			err := p.brokenErr
			p.stateMu.Unlock()
			<-p.writeSem
			return nil, err
		}
		if p.nextTxID == math.MaxUint64 {
			p.stateMu.Unlock()
			<-p.writeSem
			return nil, ErrCounterExhausted
		}
		if p.maxWALSizeBytes > 0 && p.walSizeBytes.Load() >= p.maxWALSizeBytes {
			p.stateMu.Unlock()
			<-p.writeSem
			continue
		}

		tx := p.startWriteTxLocked(false)
		p.stateMu.Unlock()
		if p.commitTrace != nil {
			tx.startTime = p.nowFn()
		}
		return tx, nil
	}
}

func (p *Pager) startWriteTxLocked(managed bool) *WriteTx {
	p.promotePendingFreeLocked()
	txID := p.nextTxID
	p.nextTxID++
	baseSnapLSN, baseMeta := p.walIndex.LatestSnapshot()

	p.walWriteBuf = p.walWriteBuf[:0]
	tx := &WriteTx{
		pager:             p,
		id:                txID,
		managed:           managed,
		state:             txActive,
		baseSnapshotLSN:   baseSnapLSN,
		startMeta:         baseMeta,
		meta:              baseMeta,
		preTxTotalPages:   baseMeta.TotalPages,
		startLSN:          p.nextLSN,
		nextLSN:           p.nextLSN,
		walStartOffset:    p.walWriteOffset,
		walWriteOffset:    p.walWriteOffset,
		walBufStart:       p.walWriteOffset,
		txSlots:           make(map[page.ID][]int),
		curGen:            1,
		firstDirtyGen:     make(map[page.ID]uint64),
		freedPreTx:        make(map[page.ID]struct{}),
		freedCurrent:      make(map[page.ID]struct{}),
		freedNew:          make(map[page.ID]struct{}),
		allocatedFromBase: make(map[page.ID]struct{}),
	}
	tx.pins.init(p.pool)
	p.activeWriteTx = tx
	return tx
}

// Close flushes pending durability barriers if applicable and closes underlying files.
func (p *Pager) Close() error {
	p.stateMu.Lock()
	if p.closed {
		p.stateMu.Unlock()
		return nil
	}
	if p.closing {
		p.stateMu.Unlock()
		return ErrClosed
	}
	if p.activeReaders.Load() > 0 || p.activeWriteTx != nil {
		p.stateMu.Unlock()
		return ErrTxActive
	}
	p.closing = true
	bgCancel := p.bgCancel
	bgDone := p.bgDone
	p.stateMu.Unlock()

	if bgCancel != nil {
		bgCancel()
	}
	if bgDone != nil {
		<-bgDone
	}

	p.ckptSem <- struct{}{}
	p.writeSem <- struct{}{}

	p.stateMu.Lock()
	broken := p.brokenErr != nil
	clear(p.encryptionKey)
	p.stateMu.Unlock()

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if !p.readOnly && !broken && p.walFile != nil {
		recordErr(p.walFile.Sync(vfs.SyncFull))
	}
	if p.walFile != nil {
		recordErr(p.walFile.Close())
	}
	if p.lockFile != nil {
		if p.dbFile != nil {
			recordErr(p.dbFile.Close())
		}
		recordErr(p.lockFile.Unlock())
		recordErr(p.lockFile.Close())
	} else if p.dbFile != nil {
		recordErr(p.dbFile.Unlock())
		recordErr(p.dbFile.Close())
	}

	p.stateMu.Lock()
	p.closed = true
	p.stateMu.Unlock()

	<-p.writeSem
	<-p.ckptSem
	return firstErr
}
