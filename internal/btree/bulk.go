package btree

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

const defaultBulkFillFactor = 0.92

// BulkLoadOptions configures TableBulkLoader and IndexBulkLoader.
type BulkLoadOptions struct {
	// Root optionally specifies an existing empty leaf page to populate in place.
	// When 0, a new root page is allocated.
	Root page.ID
	// FillFactor controls leaf and interior target packing in (0, 1.0].
	// Zero defaults to 0.92.
	FillFactor float64
	// MaxValueBytes caps whole-row / INCLUDE payload sizes; zero uses record.DefaultMaxValueBytes.
	MaxValueBytes uint32
}

type bulkBase struct {
	rw          pager.PageReadWriter
	rootID      page.ID
	leafKind    page.Kind
	intKind     page.Kind
	payloadLen  int
	targetFill  int
	maxValBytes uint32
	spName      string

	buf        [page.PageSize]byte
	hdr        slottedHeader
	usedBytes  int
	currLeafID page.ID
	prevLeafID page.ID

	finished bool
	closed   bool
	err      error
}

func newBulkBase(
	ctx context.Context,
	rw pager.PageReadWriter,
	leafKind, intKind page.Kind,
	opts ...BulkLoadOptions,
) (*bulkBase, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rw == nil || len(opts) > 1 {
		return nil, ErrInvalidArgument
	}
	payloadLen, err := validateUsableSize(rw.UsableSize())
	if err != nil {
		return nil, err
	}
	var opt BulkLoadOptions
	if len(opts) == 1 {
		opt = opts[0]
	}
	ff := opt.FillFactor
	if ff == 0 {
		ff = defaultBulkFillFactor
	} else if math.IsNaN(ff) || ff <= 0 || ff > 1.0 {
		return nil, fmt.Errorf("%w: invalid FillFactor %v", ErrInvalidArgument, opt.FillFactor)
	}
	maxValBytes, err := resolveMaxValueBytes(opt.MaxValueBytes)
	if err != nil {
		return nil, err
	}

	targetFill := max(1, min(payloadLen, int(ff*float64(payloadLen))))
	if opt.Root != 0 {
		if opt.Root == page.SuperblockPageID || uint32(opt.Root) >= rw.TotalPages() {
			return nil, ErrInvalidArgument
		}
		v, err := rw.ReadPage(ctx, opt.Root)
		if err != nil {
			return nil, wrapPageErr(err)
		}
		hdr, herr := readSlottedHeader(v.Kind(), v.Flags(), v.TypeHeader(), payloadLen, opt.Root, rw.TotalPages())
		kind := v.Kind()
		v.Release()
		if herr != nil || kind != leafKind || hdr.cellCount != 0 || hdr.auxID1 != 0 || hdr.auxID2 != 0 {
			return nil, ErrInvalidArgument
		}
	}

	spName := "__ghala_btree_" + strconv.FormatUint(btreeSavepointSeq.Add(1), 10)
	if err := rw.Savepoint(ctx, spName); err != nil {
		return nil, err
	}

	rootID := opt.Root
	if rootID == 0 {
		w, err := rw.AllocPage(ctx, leafKind)
		if err != nil {
			_ = rw.RollbackTo(context.WithoutCancel(ctx), spName)
			_ = rw.ReleaseSavepoint(spName)
			return nil, err
		}
		rootID = w.ID()
		if err := initSlottedLeafPage(w, leafKind, 0, 0); err != nil {
			w.Release()
			_ = rw.RollbackTo(context.WithoutCancel(ctx), spName)
			_ = rw.ReleaseSavepoint(spName)
			return nil, err
		}
		w.Release()
	}

	b := &bulkBase{
		rw:          rw,
		rootID:      rootID,
		leafKind:    leafKind,
		intKind:     intKind,
		payloadLen:  payloadLen,
		targetFill:  targetFill,
		maxValBytes: maxValBytes,
		spName:      spName,
		hdr: slottedHeader{
			contentStart: uint16(payloadLen),
		},
	}
	return b, nil
}

func (b *bulkBase) fail(ctx context.Context, err error) error {
	if b.err == nil {
		b.err = err
	}
	if !b.closed {
		cleanCtx := context.WithoutCancel(ctx)
		if rbErr := b.rw.RollbackTo(cleanCtx, b.spName); rbErr != nil {
			b.err = errors.Join(b.err, rbErr)
		}
		if relErr := b.rw.ReleaseSavepoint(b.spName); relErr != nil {
			b.err = errors.Join(b.err, relErr)
		}
		b.closed = true
	}
	return b.err
}

func (b *bulkBase) abort() error {
	if b.finished || b.closed {
		return nil
	}
	cleanCtx := context.Background()
	rbErr := b.rw.RollbackTo(cleanCtx, b.spName)
	relErr := b.rw.ReleaseSavepoint(b.spName)
	b.closed = true
	if b.err == nil {
		b.err = ErrInvalidArgument
	}
	return errors.Join(rbErr, relErr)
}

func (b *bulkBase) checkReady(ctx context.Context) error {
	if b == nil {
		return ErrInvalidArgument
	}
	if b.err != nil {
		return b.err
	}
	if b.closed || b.finished {
		return ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return b.fail(ctx, err)
	}
	return nil
}

func (b *bulkBase) flushLeafToPage(ctx context.Context, pageID, prev, next page.ID) error {
	w, err := b.rw.WritePage(ctx, pageID)
	if err != nil {
		return wrapPageErr(err)
	}
	if err := w.SetKind(b.leafKind); err != nil {
		w.Release()
		return err
	}
	w.SetFlags(0)
	copy(w.Payload(), b.buf[:b.payloadLen])
	hdr := b.hdr
	hdr.auxID1 = prev
	hdr.auxID2 = next
	writeSlottedHeader(w.TypeHeader(), hdr)
	w.Release()
	return nil
}

func (b *bulkBase) resetLeafBuf() {
	clear(b.buf[:b.payloadLen])
	b.hdr = slottedHeader{
		contentStart: uint16(b.payloadLen),
	}
	b.usedBytes = 0
}

// TableBulkLoader builds a Table B+Tree bottom-up from strictly ascending (key, row) entries.
type TableBulkLoader struct {
	base    *bulkBase
	hasPrev bool
	prevKey int64
	firstK  int64
	leaves  []tableLevelNode
}

type tableLevelNode struct {
	id     page.ID
	minKey int64
}

// NewTableBulkLoader starts a bottom-up Table B+Tree bulk load under an internal savepoint.
func NewTableBulkLoader(
	ctx context.Context,
	rw pager.PageReadWriter,
	opts ...BulkLoadOptions,
) (*TableBulkLoader, error) {
	base, err := newBulkBase(ctx, rw, page.KindTableLeaf, page.KindTableInterior, opts...)
	if err != nil {
		return nil, err
	}
	return &TableBulkLoader{base: base}, nil
}

// Add appends (key, row) in strictly ascending key order.
func (b *TableBulkLoader) Add(ctx context.Context, key int64, row []byte) error {
	if b == nil || b.base == nil {
		return ErrInvalidArgument
	}
	if err := b.base.checkReady(ctx); err != nil {
		return err
	}
	if b.hasPrev {
		if key < b.prevKey {
			return b.base.fail(ctx, fmt.Errorf("%w: keys must be strictly ascending", ErrInvalidArgument))
		}
		if key == b.prevKey {
			return b.base.fail(ctx, fmt.Errorf("%w: %w", ErrInvalidArgument, ErrDuplicateKey))
		}
	}
	if uint64(len(row)) > uint64(b.base.maxValBytes) {
		return b.base.fail(ctx, ErrValueTooLarge)
	}

	flags := cellFlagInline
	cellData := row
	var ptrBuf [record.ToastPointerSize]byte
	if len(row) > MaxInlineCellSize {
		ptr, err := record.WriteToastWithLimit(ctx, b.base.rw, row, b.base.maxValBytes)
		if err != nil {
			return b.base.fail(ctx, err)
		}
		encPtr, err := record.EncodeToastPointer(ptrBuf[:0], ptr)
		if err != nil {
			return b.base.fail(ctx, err)
		}
		flags = cellFlagOverflow
		cellData = encPtr
	}

	cellSize := leafCellHeaderSize + len(cellData)
	need := slotSize + cellSize
	if b.base.hdr.cellCount > 0 && b.base.usedBytes+need > b.base.targetFill {
		if b.base.currLeafID == 0 {
			w, err := b.base.rw.AllocPage(ctx, page.KindTableLeaf)
			if err != nil {
				return b.base.fail(ctx, err)
			}
			b.base.currLeafID = w.ID()
			w.Release()
		}
		wNext, err := b.base.rw.AllocPage(ctx, page.KindTableLeaf)
		if err != nil {
			return b.base.fail(ctx, err)
		}
		nextLeafID := wNext.ID()
		wNext.Release()

		if err := b.base.flushLeafToPage(ctx, b.base.currLeafID, b.base.prevLeafID, nextLeafID); err != nil {
			return b.base.fail(ctx, err)
		}
		b.leaves = append(b.leaves, tableLevelNode{id: b.base.currLeafID, minKey: b.firstK})
		b.base.prevLeafID = b.base.currLeafID
		b.base.currLeafID = nextLeafID
		b.base.resetLeafBuf()
	}

	if b.base.hdr.cellCount == 0 {
		b.firstK = key
	}
	idx := int(b.base.hdr.cellCount)
	newContentStart := int(b.base.hdr.contentStart) - cellSize
	writeLeafCellAt(b.base.buf[newContentStart:newContentStart+cellSize], key, flags, cellData)
	binary.LittleEndian.PutUint16(b.base.buf[idx*slotSize:idx*slotSize+2], uint16(newContentStart))
	b.base.hdr.cellCount++
	b.base.hdr.contentStart = uint16(newContentStart)
	b.base.usedBytes += need
	b.prevKey = key
	b.hasPrev = true
	return nil
}

// Finish writes the final leaf and bottom-up interior levels, returning the populated Table.
func (b *TableBulkLoader) Finish(ctx context.Context) (Table, error) {
	if b == nil || b.base == nil {
		return Table{}, ErrInvalidArgument
	}
	if err := b.base.checkReady(ctx); err != nil {
		return Table{}, err
	}

	if len(b.leaves) == 0 {
		if err := b.base.flushLeafToPage(ctx, b.base.rootID, 0, 0); err != nil {
			return Table{}, b.base.fail(ctx, err)
		}
		if err := b.base.rw.ReleaseSavepoint(b.base.spName); err != nil {
			b.base.closed = true
			return Table{}, err
		}
		b.base.finished = true
		b.base.closed = true
		return Table{Root: b.base.rootID, MaxValueBytes: b.base.maxValBytes}, nil
	}

	if err := b.base.flushLeafToPage(ctx, b.base.currLeafID, b.base.prevLeafID, 0); err != nil {
		return Table{}, b.base.fail(ctx, err)
	}
	level := append(b.leaves, tableLevelNode{id: b.base.currLeafID, minKey: b.firstK})

	for depth := 2; len(level) > 1; depth++ {
		if depth > MaxTreeDepth {
			return Table{}, b.base.fail(ctx, ErrDepthExceeded)
		}
		totalKeys := len(level) - 1
		if totalKeys*(slotSize+interiorCellSize) <= b.base.payloadLen {
			if err := writeTableInteriorLevelPage(b.base.rw, ctx, b.base.rootID, level); err != nil {
				return Table{}, b.base.fail(ctx, err)
			}
			break
		}

		maxPerNode := max(2, b.base.targetFill/(slotSize+interiorCellSize)+1)
		var nextLevel []tableLevelNode
		m := len(level)
		for start := 0; start < m; {
			end := min(m, start+maxPerNode)
			if m-end == 1 {
				if end-start >= 3 {
					end--
				} else {
					end = m
				}
			}
			wInt, err := b.base.rw.AllocPage(ctx, page.KindTableInterior)
			if err != nil {
				return Table{}, b.base.fail(ctx, err)
			}
			nid := wInt.ID()
			wInt.Release()
			if err := writeTableInteriorLevelPage(b.base.rw, ctx, nid, level[start:end]); err != nil {
				return Table{}, b.base.fail(ctx, err)
			}
			nextLevel = append(nextLevel, tableLevelNode{id: nid, minKey: level[start].minKey})
			start = end
		}
		level = nextLevel
	}

	if err := b.base.rw.ReleaseSavepoint(b.base.spName); err != nil {
		b.base.closed = true
		return Table{}, err
	}
	b.base.finished = true
	b.base.closed = true
	return Table{Root: b.base.rootID, MaxValueBytes: b.base.maxValBytes}, nil
}

func writeTableInteriorLevelPage(
	rw pager.PageReadWriter,
	ctx context.Context,
	pageID page.ID,
	nodes []tableLevelNode,
) error {
	w, err := rw.WritePage(ctx, pageID)
	if err != nil {
		return wrapPageErr(err)
	}
	defer w.Release()
	if err := initInteriorPage(w, nodes[len(nodes)-1].id); err != nil {
		return err
	}
	keys := make([]int64, len(nodes)-1)
	children := make([]page.ID, len(nodes))
	for i := range len(nodes) - 1 {
		children[i] = nodes[i].id
		keys[i] = nodes[i+1].minKey
	}
	children[len(nodes)-1] = nodes[len(nodes)-1].id
	return writeInteriorCellsFromSlices(w, keys, children)
}

// Abort rolls back all pages written by this bulk loader.
func (b *TableBulkLoader) Abort() error {
	if b == nil || b.base == nil {
		return nil
	}
	return b.base.abort()
}

// Close rolls back the bulk load if Finish has not succeeded; otherwise it is a no-op.
func (b *TableBulkLoader) Close() error {
	return b.Abort()
}

// IndexBulkLoader builds an Index B+Tree bottom-up from strictly ascending entries.
type IndexBulkLoader struct {
	base            *bulkBase
	unique          bool
	hasPrev         bool
	prevKey         []byte
	prevRowKey      int64
	curKeyHasNonNul bool
	firstSep        indexSep
	leaves          []indexLevelNode
}

type indexLevelNode struct {
	id     page.ID
	minSep indexSep
}

// NewIndexBulkLoader starts a bottom-up Index B+Tree bulk load under an internal savepoint.
func NewIndexBulkLoader(
	ctx context.Context,
	rw pager.PageReadWriter,
	unique bool,
	opts ...BulkLoadOptions,
) (*IndexBulkLoader, error) {
	base, err := newBulkBase(ctx, rw, page.KindIndexLeaf, page.KindIndexInterior, opts...)
	if err != nil {
		return nil, err
	}
	return &IndexBulkLoader{base: base, unique: unique}, nil
}

// Add appends (key, hasNull, rowKey, include) in strictly ascending (key, rowKey) order.
func (b *IndexBulkLoader) Add(
	ctx context.Context,
	key []byte,
	hasNull bool,
	rowKey int64,
	include []byte,
) error {
	if b == nil || b.base == nil {
		return ErrInvalidArgument
	}
	if err := b.base.checkReady(ctx); err != nil {
		return err
	}
	if err := validateIndexKey(key); err != nil {
		return b.base.fail(ctx, err)
	}
	if uint64(len(include)) > uint64(b.base.maxValBytes) {
		return b.base.fail(ctx, ErrValueTooLarge)
	}

	if b.hasPrev {
		c := compareIndexEntry(key, rowKey, b.prevKey, b.prevRowKey)
		if c < 0 {
			return b.base.fail(ctx, fmt.Errorf("%w: keys must be strictly ascending", ErrInvalidArgument))
		}
		if c == 0 {
			return b.base.fail(ctx, fmt.Errorf("%w: %w", ErrInvalidArgument, ErrDuplicateKey))
		}
		if bytes.Equal(key, b.prevKey) {
			if b.unique && !hasNull && b.curKeyHasNonNul {
				return b.base.fail(ctx, fmt.Errorf("%w: %w", ErrInvalidArgument, ErrDuplicateKey))
			}
			if !hasNull {
				b.curKeyHasNonNul = true
			}
		} else {
			b.curKeyHasNonNul = !hasNull
		}
	} else {
		b.curKeyHasNonNul = !hasNull
	}

	flags := uint8(0)
	if hasNull {
		flags |= indexFlagHasNull
	}
	cellInc := include
	var ptrBuf [record.ToastPointerSize]byte
	if len(include) > 0 && indexLeafCellHeaderSize+len(key)+len(include) > MaxInlineCellSize {
		ptr, err := record.WriteToastWithLimit(ctx, b.base.rw, include, b.base.maxValBytes)
		if err != nil {
			return b.base.fail(ctx, err)
		}
		encPtr, err := record.EncodeToastPointer(ptrBuf[:0], ptr)
		if err != nil {
			return b.base.fail(ctx, err)
		}
		flags |= indexFlagOverflow
		cellInc = encPtr
	}

	cellSize := indexLeafCellHeaderSize + len(key) + len(cellInc)
	need := slotSize + cellSize
	if b.base.hdr.cellCount > 0 && b.base.usedBytes+need > b.base.targetFill {
		if b.base.currLeafID == 0 {
			w, err := b.base.rw.AllocPage(ctx, page.KindIndexLeaf)
			if err != nil {
				return b.base.fail(ctx, err)
			}
			b.base.currLeafID = w.ID()
			w.Release()
		}
		wNext, err := b.base.rw.AllocPage(ctx, page.KindIndexLeaf)
		if err != nil {
			return b.base.fail(ctx, err)
		}
		nextLeafID := wNext.ID()
		wNext.Release()

		if err := b.base.flushLeafToPage(ctx, b.base.currLeafID, b.base.prevLeafID, nextLeafID); err != nil {
			return b.base.fail(ctx, err)
		}
		b.leaves = append(b.leaves, indexLevelNode{id: b.base.currLeafID, minSep: b.firstSep})
		b.base.prevLeafID = b.base.currLeafID
		b.base.currLeafID = nextLeafID
		b.base.resetLeafBuf()
	}

	if b.base.hdr.cellCount == 0 {
		b.firstSep = indexSep{key: slices.Clone(key), rowKey: rowKey}
	}
	idx := int(b.base.hdr.cellCount)
	newContentStart := int(b.base.hdr.contentStart) - cellSize
	writeIndexLeafCellAt(b.base.buf[newContentStart:newContentStart+cellSize], key, rowKey, flags, cellInc)
	binary.LittleEndian.PutUint16(b.base.buf[idx*slotSize:idx*slotSize+2], uint16(newContentStart))
	b.base.hdr.cellCount++
	b.base.hdr.contentStart = uint16(newContentStart)
	b.base.usedBytes += need

	b.prevKey = append(b.prevKey[:0], key...)
	b.prevRowKey = rowKey
	b.hasPrev = true
	return nil
}

// Finish writes the final leaf and bottom-up interior levels, returning the populated Index.
func (b *IndexBulkLoader) Finish(ctx context.Context) (Index, error) {
	if b == nil || b.base == nil {
		return Index{}, ErrInvalidArgument
	}
	if err := b.base.checkReady(ctx); err != nil {
		return Index{}, err
	}

	if len(b.leaves) == 0 {
		if err := b.base.flushLeafToPage(ctx, b.base.rootID, 0, 0); err != nil {
			return Index{}, b.base.fail(ctx, err)
		}
		if err := b.base.rw.ReleaseSavepoint(b.base.spName); err != nil {
			b.base.closed = true
			return Index{}, err
		}
		b.base.finished = true
		b.base.closed = true
		return Index{Root: b.base.rootID, Unique: b.unique, MaxValueBytes: b.base.maxValBytes}, nil
	}

	if err := b.base.flushLeafToPage(ctx, b.base.currLeafID, b.base.prevLeafID, 0); err != nil {
		return Index{}, b.base.fail(ctx, err)
	}
	level := append(b.leaves, indexLevelNode{id: b.base.currLeafID, minSep: b.firstSep})

	for depth := 2; len(level) > 1; depth++ {
		if depth > MaxTreeDepth {
			return Index{}, b.base.fail(ctx, ErrDepthExceeded)
		}
		totalBytes := 0
		for i := 1; i < len(level); i++ {
			totalBytes += slotSize + indexInteriorCellHeaderSize + len(level[i].minSep.key)
		}
		if totalBytes <= b.base.payloadLen {
			if err := writeIndexInteriorLevelPage(b.base.rw, ctx, b.base.rootID, level); err != nil {
				return Index{}, b.base.fail(ctx, err)
			}
			break
		}

		var nextLevel []indexLevelNode
		m := len(level)
		for start := 0; start < m; {
			end := start + 2
			groupBytes := slotSize + indexInteriorCellHeaderSize + len(level[start+1].minSep.key)
			for end < m {
				add := slotSize + indexInteriorCellHeaderSize + len(level[end].minSep.key)
				if groupBytes+add > b.base.targetFill {
					break
				}
				groupBytes += add
				end++
			}
			if m-end == 1 {
				if end-start >= 3 {
					end--
				} else {
					end = m
				}
			}

			wInt, err := b.base.rw.AllocPage(ctx, page.KindIndexInterior)
			if err != nil {
				return Index{}, b.base.fail(ctx, err)
			}
			nid := wInt.ID()
			wInt.Release()
			if err := writeIndexInteriorLevelPage(b.base.rw, ctx, nid, level[start:end]); err != nil {
				return Index{}, b.base.fail(ctx, err)
			}
			nextLevel = append(nextLevel, indexLevelNode{id: nid, minSep: level[start].minSep})
			start = end
		}
		level = nextLevel
	}

	if err := b.base.rw.ReleaseSavepoint(b.base.spName); err != nil {
		b.base.closed = true
		return Index{}, err
	}
	b.base.finished = true
	b.base.closed = true
	return Index{Root: b.base.rootID, Unique: b.unique, MaxValueBytes: b.base.maxValBytes}, nil
}

func writeIndexInteriorLevelPage(
	rw pager.PageReadWriter,
	ctx context.Context,
	pageID page.ID,
	nodes []indexLevelNode,
) error {
	w, err := rw.WritePage(ctx, pageID)
	if err != nil {
		return wrapPageErr(err)
	}
	defer w.Release()
	if err := initSlottedInteriorPage(w, page.KindIndexInterior, nodes[len(nodes)-1].id); err != nil {
		return err
	}
	seps := make([]indexSep, len(nodes)-1)
	children := make([]page.ID, len(nodes))
	for i := range len(nodes) - 1 {
		children[i] = nodes[i].id
		seps[i] = nodes[i+1].minSep
	}
	children[len(nodes)-1] = nodes[len(nodes)-1].id
	return writeIndexInteriorCellsFromSlices(w, seps, children)
}

// Abort rolls back all pages written by this bulk loader.
func (b *IndexBulkLoader) Abort() error {
	if b == nil || b.base == nil {
		return nil
	}
	return b.base.abort()
}

// Close rolls back the bulk load if Finish has not succeeded; otherwise it is a no-op.
func (b *IndexBulkLoader) Close() error {
	return b.Abort()
}
