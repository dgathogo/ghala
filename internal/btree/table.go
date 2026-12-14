package btree

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

var btreeSavepointSeq atomic.Uint64

func withInternalSavepoint(ctx context.Context, rw pager.PageReadWriter, fn func() error) error {
	spName := "__ghala_btree_" + strconv.FormatUint(btreeSavepointSeq.Add(1), 10)
	if err := rw.Savepoint(ctx, spName); err != nil {
		return err
	}
	if err := fn(); err != nil {
		if rbErr := rw.RollbackTo(context.WithoutCancel(ctx), spName); rbErr != nil {
			return errors.Join(err, rbErr)
		}
		if relErr := rw.ReleaseSavepoint(spName); relErr != nil {
			return errors.Join(err, relErr)
		}
		return err
	}
	return rw.ReleaseSavepoint(spName)
}

// Table represents a clustered int64-keyed B+Tree rooted at Root.
// Root stays constant across splits and collapses.
type Table struct {
	Root          page.ID
	MaxValueBytes uint32
}

type pathEntry struct {
	pageID    page.ID
	childIdx  int
	cellCount int
}

// CreateTable allocates and initializes an empty Table B+Tree root leaf page.
func CreateTable(ctx context.Context, rw pager.PageReadWriter) (Table, error) {
	if err := ctx.Err(); err != nil {
		return Table{}, err
	}
	if rw == nil {
		return Table{}, ErrInvalidArgument
	}
	if _, err := validateUsableSize(rw.UsableSize()); err != nil {
		return Table{}, err
	}
	w, err := rw.AllocPage(ctx, page.KindTableLeaf)
	if err != nil {
		return Table{}, err
	}
	rootID := w.ID()
	if err := initLeafPage(w, 0, 0); err != nil {
		w.Release()
		return Table{}, err
	}
	w.Release()
	return Table{Root: rootID}, nil
}

func validateRootReader(ctx context.Context, r pager.PageReader, root page.ID) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r == nil || root == page.SuperblockPageID || uint32(root) >= r.TotalPages() {
		return 0, ErrInvalidArgument
	}
	return validateUsableSize(r.UsableSize())
}

func descendToLeaf(
	ctx context.Context,
	r pager.PageReader,
	root page.ID,
	payloadLen int,
	key int64,
	path *[MaxTreeDepth]pathEntry,
) (view pager.PageView, leafID page.ID, hdr slottedHeader, depth int, err error) {
	totalPages := r.TotalPages()
	currID := root
	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return pager.PageView{}, 0, slottedHeader{}, 0, err
		}
		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return pager.PageView{}, 0, slottedHeader{}, 0, wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != page.KindTableLeaf && kind != page.KindTableInterior {
			v.Release()
			return pager.PageView{}, 0, slottedHeader{}, 0, ErrCorruptTree
		}
		hdr, err = readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return pager.PageView{}, 0, slottedHeader{}, 0, err
		}
		if kind == page.KindTableLeaf {
			return v, currID, hdr, d, nil
		}
		if d == MaxTreeDepth {
			v.Release()
			return pager.PageView{}, 0, slottedHeader{}, 0, ErrDepthExceeded
		}
		childIdx, childID, err := searchInterior(v, hdr, key, currID, root, totalPages)
		v.Release()
		if err != nil {
			return pager.PageView{}, 0, slottedHeader{}, 0, err
		}
		if path != nil {
			path[d-1] = pathEntry{
				pageID:    currID,
				childIdx:  childIdx,
				cellCount: int(hdr.cellCount),
			}
		}
		currID = childID
	}
	return pager.PageView{}, 0, slottedHeader{}, 0, ErrDepthExceeded
}

func readCellPayload(
	ctx context.Context,
	r pager.PageReader,
	flags uint8,
	data []byte,
	maxValBytes uint32,
) ([]byte, error) {
	if flags == cellFlagInline {
		out := make([]byte, len(data))
		copy(out, data)
		return out, nil
	}
	ptr, err := record.DecodeToastPointer(data)
	if err != nil {
		return nil, err
	}
	return record.ReadToast(ctx, r, ptr, maxValBytes)
}

// GetInto copies the row payload for key into dst[:0], resolving whole-row overflow if stored out-of-line.
func (t Table) GetInto(ctx context.Context, r pager.PageReader, key int64, dst []byte) ([]byte, bool, error) {
	base := dst[:0]
	payloadLen, err := validateRootReader(ctx, r, t.Root)
	if err != nil {
		return base, false, err
	}
	maxValBytes, err := resolveMaxValueBytes(t.MaxValueBytes)
	if err != nil {
		return base, false, err
	}

	view, _, hdr, _, err := descendToLeaf(ctx, r, t.Root, payloadLen, key, nil)
	if err != nil {
		return base, false, err
	}
	if _, err := ensureTableLeafVerified(view, hdr); err != nil {
		view.Release()
		return base, false, err
	}
	idx, found, err := searchLeaf(view.Payload(), hdr, key)
	if err != nil || !found {
		view.Release()
		return base, false, err
	}
	_, flags, data, _, err := readLeafCellAt(view.Payload(), hdr, idx)
	if err != nil {
		view.Release()
		return base, false, err
	}
	if flags == cellFlagInline {
		out := append(base, data...)
		view.Release()
		return out, true, nil
	}
	ptr, err := record.DecodeToastPointer(data)
	view.Release()
	if err != nil {
		return base, false, err
	}
	out, err := record.ReadToast(ctx, r, ptr, maxValBytes)
	if err != nil {
		return base, false, err
	}
	return out, true, nil
}

// Has reports whether key exists in the table without copying the cell payload or reading TOAST overflow chains.
func (t Table) Has(ctx context.Context, r pager.PageReader, key int64) (bool, error) {
	payloadLen, err := validateRootReader(ctx, r, t.Root)
	if err != nil {
		return false, err
	}
	view, _, hdr, _, err := descendToLeaf(ctx, r, t.Root, payloadLen, key, nil)
	if err != nil {
		return false, err
	}
	if _, err := ensureTableLeafVerified(view, hdr); err != nil {
		view.Release()
		return false, err
	}
	_, found, err := searchLeaf(view.Payload(), hdr, key)
	view.Release()
	return found, err
}

// Insert stores key -> row, returning ErrDuplicateKey if key already exists.
func (t Table) Insert(ctx context.Context, rw pager.PageReadWriter, key int64, row []byte) error {
	return t.upsert(ctx, rw, key, row, false)
}

// Put inserts or replaces key -> row, freeing any superseded whole-row overflow chain.
func (t Table) Put(ctx context.Context, rw pager.PageReadWriter, key int64, row []byte) error {
	return t.upsert(ctx, rw, key, row, true)
}

func (t Table) upsert(
	ctx context.Context,
	rw pager.PageReadWriter,
	key int64,
	row []byte,
	allowReplace bool,
) error {
	payloadLen, err := validateRootReader(ctx, rw, t.Root)
	if err != nil {
		return err
	}
	effectiveMax, err := resolveMaxValueBytes(t.MaxValueBytes)
	if err != nil {
		return err
	}
	if uint64(len(row)) > uint64(effectiveMax) {
		return ErrValueTooLarge
	}

	var path [MaxTreeDepth]pathEntry
	view, leafID, hdr, depth, err := descendToLeaf(ctx, rw, t.Root, payloadLen, key, &path)
	if err != nil {
		return err
	}
	if _, err := ensureTableLeafVerified(view, hdr); err != nil {
		view.Release()
		return err
	}

	idx, found, err := searchLeaf(view.Payload(), hdr, key)
	if err != nil {
		view.Release()
		return err
	}
	if found && !allowReplace {
		view.Release()
		return ErrDuplicateKey
	}

	var (
		oldPtr      record.ToastPointer
		hasOldToast bool
	)
	if found {
		_, oldFlags, oldData, _, err := readLeafCellAt(view.Payload(), hdr, idx)
		if err != nil {
			view.Release()
			return err
		}
		if oldFlags == cellFlagOverflow {
			oldPtr, err = record.DecodeToastPointer(oldData)
			if err != nil {
				view.Release()
				return err
			}
			hasOldToast = true
		}
	}
	view.Release()

	applyUpsert := func() error {
		newFlags := cellFlagInline
		cellData := row
		var ptrBuf [record.ToastPointerSize]byte
		if len(row) > MaxInlineCellSize {
			newToastPtr, err := record.WriteToast(ctx, rw, row, effectiveMax)
			if err != nil {
				return err
			}
			encPtr, err := record.EncodeToastPointer(ptrBuf[:0], newToastPtr)
			if err != nil {
				return err
			}
			newFlags = cellFlagOverflow
			cellData = encPtr
		}

		w, err := rw.WritePage(ctx, leafID)
		if err != nil {
			return wrapPageErr(err)
		}
		hdr, err = readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, leafID, rw.TotalPages())
		if err != nil || w.Kind() != page.KindTableLeaf {
			w.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if err := ensureTableLeafVerifiedWrite(w, hdr); err != nil {
			w.Release()
			return err
		}

		var done bool
		if found {
			done, err = leafReplaceInPlace(w, hdr, idx, key, newFlags, cellData)
		} else {
			done, err = leafInsertInPlace(w, hdr, idx, key, newFlags, cellData)
		}
		w.Release()
		if err != nil {
			return err
		}

		if !done {
			if err := t.splitAndPropagate(
				ctx, rw, payloadLen, path[:depth-1], leafID, idx, found, key, newFlags, cellData,
			); err != nil {
				return err
			}
		}

		if hasOldToast {
			if err := record.FreeToast(ctx, rw, oldPtr); err != nil {
				return err
			}
		}
		return nil
	}

	if len(row) > MaxInlineCellSize || hasOldToast {
		return withInternalSavepoint(ctx, rw, applyUpsert)
	}

	// Fast path for inline rows without old TOAST: try in-place first, and only take
	// an internal savepoint if the operation requires a multi-page split.
	w, err := rw.WritePage(ctx, leafID)
	if err != nil {
		return wrapPageErr(err)
	}
	hdr, err = readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, leafID, rw.TotalPages())
	if err != nil || w.Kind() != page.KindTableLeaf {
		w.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return err
	}
	if err := ensureTableLeafVerifiedWrite(w, hdr); err != nil {
		w.Release()
		return err
	}
	var done bool
	if found {
		done, err = leafReplaceInPlace(w, hdr, idx, key, cellFlagInline, row)
	} else {
		done, err = leafInsertInPlace(w, hdr, idx, key, cellFlagInline, row)
	}
	w.Release()
	if err != nil || done {
		return err
	}

	return withInternalSavepoint(ctx, rw, func() error {
		return t.splitAndPropagate(
			ctx, rw, payloadLen, path[:depth-1], leafID, idx, found, key, cellFlagInline, row,
		)
	})
}

func (t Table) splitAndPropagate(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	ancestors []pathEntry,
	leafID page.ID,
	slotIdx int,
	replace bool,
	key int64,
	flags uint8,
	data []byte,
) error {
	maxIntCells := payloadLen / (slotSize + interiorCellSize)
	fullAncestors := 0
	for _, step := range slices.Backward(ancestors) {
		if step.cellCount < maxIntCells {
			break
		}
		fullAncestors++
	}
	splitsRoot := fullAncestors == len(ancestors)

	// Count pages to allocate up front so OOM/disk-full leaves zero mutated pages.
	allocNeed := 1 + fullAncestors // 1 for leaf split + 1 per full non-root interior
	if splitsRoot {
		allocNeed++ // root splits into two child pages while Root ID stays unchanged
	}

	var newPages [MaxTreeDepth + 2]page.ID
	allocated := 0
	freeAllocated := func(cause error) error {
		cleanCtx := context.WithoutCancel(ctx)
		for i := range allocated {
			_ = rw.FreePage(cleanCtx, newPages[i])
		}
		return cause
	}

	for i := range allocNeed {
		kind := page.KindTableInterior
		if i == 0 || (splitsRoot && len(ancestors) == 0 && i == 1) {
			kind = page.KindTableLeaf
		}
		nw, err := rw.AllocPage(ctx, kind)
		if err != nil {
			return freeAllocated(err)
		}
		newPages[i] = nw.ID()
		nw.Release()
		allocated++
	}

	allocCursor := 0
	nextAlloc := func() page.ID {
		id := newPages[allocCursor]
		allocCursor++
		return id
	}

	// Step 1: Split leafID.
	promotedSep, leftID, rightID, err := splitLeafNode(
		ctx, rw, payloadLen, leafID, leafID == t.Root,
		nextAlloc, slotIdx, replace, key, flags, data,
	)
	if err != nil {
		return freeAllocated(err)
	}

	// If leaf was root, rewrite Root in place as a 1-key TableInterior.
	if len(ancestors) == 0 {
		rwPage, err := rw.WritePage(ctx, t.Root)
		if err != nil {
			return wrapPageErr(err)
		}
		if err := initInteriorPage(rwPage, rightID); err != nil {
			rwPage.Release()
			return err
		}
		var keys [1]int64
		var children [2]page.ID
		keys[0] = promotedSep
		children[0] = leftID
		children[1] = rightID
		err = writeInteriorCellsFromSlices(rwPage, keys[:], children[:])
		rwPage.Release()
		return err
	}

	// Step 2: Propagate split up interior ancestors.
	for i, step := range slices.Backward(ancestors) {
		isRoot := i == 0
		if step.cellCount < maxIntCells {
			return insertIntoInterior(
				ctx,
				rw,
				payloadLen,
				step.pageID,
				t.Root,
				step.childIdx,
				leftID,
				promotedSep,
				rightID,
			)
		}
		var newLeft, newRight page.ID
		var newSep int64
		newSep, newLeft, newRight, err = splitInteriorNode(
			ctx, rw, payloadLen, step.pageID, t.Root, isRoot, nextAlloc,
			step.childIdx, leftID, promotedSep, rightID,
		)
		if err != nil {
			return err
		}
		leftID = newLeft
		rightID = newRight
		promotedSep = newSep

		if isRoot {
			rwPage, err := rw.WritePage(ctx, t.Root)
			if err != nil {
				return wrapPageErr(err)
			}
			if err := initInteriorPage(rwPage, rightID); err != nil {
				rwPage.Release()
				return err
			}
			keys := [1]int64{promotedSep}
			children := [2]page.ID{leftID, rightID}
			err = writeInteriorCellsFromSlices(rwPage, keys[:], children[:])
			rwPage.Release()
			return err
		}
	}
	return nil
}

func splitLeafNode(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	leafID page.ID,
	isRoot bool,
	nextAlloc func() page.ID,
	slotIdx int,
	replace bool,
	key int64,
	flags uint8,
	data []byte,
) (promotedSep int64, leftID, rightID page.ID, err error) {
	wLeaf, err := rw.WritePage(ctx, leafID)
	if err != nil {
		return 0, 0, 0, wrapPageErr(err)
	}
	hdr, err := readSlottedHeader(wLeaf.Kind(), wLeaf.Flags(), wLeaf.TypeHeader(), payloadLen, leafID, rw.TotalPages())
	if err != nil || wLeaf.Kind() != page.KindTableLeaf {
		wLeaf.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return 0, 0, 0, err
	}
	if _, err := validateLeafFull(wLeaf.Payload(), hdr); err != nil {
		wLeaf.Release()
		return 0, 0, 0, err
	}

	var srcBuf [page.PageSize]byte
	src := srcBuf[:payloadLen]
	copy(src, wLeaf.Payload())

	oldPrev := hdr.auxID1
	oldNext := hdr.auxID2
	nOld := int(hdr.cellCount)

	var refsBuf [maxLeafCellsPerPage + 2]leafCellSrc
	nTotal := 0
	totalUsed := 0
	newCellSz := leafCellHeaderSize + len(data)

	for i := range nOld {
		if i == slotIdx {
			refsBuf[nTotal] = leafCellSrc{isNew: true, size: uint16(newCellSz)}
			totalUsed += slotSize + newCellSz
			nTotal++
			if replace {
				continue
			}
		}
		_, _, _, sz, err := readLeafCellAt(src, hdr, i)
		if err != nil {
			wLeaf.Release()
			return 0, 0, 0, err
		}
		refsBuf[nTotal] = leafCellSrc{isNew: false, idx: int16(i), size: uint16(sz)}
		totalUsed += slotSize + sz
		nTotal++
	}
	if !replace && slotIdx == nOld {
		refsBuf[nTotal] = leafCellSrc{isNew: true, size: uint16(newCellSz)}
		totalUsed += slotSize + newCellSz
		nTotal++
	}

	refs := refsBuf[:nTotal]
	if nTotal < 2 {
		wLeaf.Release()
		return 0, 0, 0, ErrCorruptTree
	}

	bestSplit := 1
	if oldNext == 0 && !replace && slotIdx == nOld {
		bestSplit = nTotal - 1
	} else {
		// Pick split index minimizing max(leftBytes, rightBytes).
		bestMax := totalUsed
		leftUsed := 0
		for i := range nTotal - 1 {
			leftUsed += slotSize + int(refs[i].size)
			rightUsed := totalUsed - leftUsed
			m := max(leftUsed, rightUsed)
			if m < bestMax {
				bestMax = m
				bestSplit = i + 1
			}
		}
	}

	if refs[bestSplit].isNew {
		promotedSep = key
	} else {
		k, _, _, _, err := readLeafCellAt(src, hdr, int(refs[bestSplit].idx))
		if err != nil {
			wLeaf.Release()
			return 0, 0, 0, err
		}
		promotedSep = k
	}

	var (
		wLeft, wRight, wNext pager.WritablePage
		nh                   slottedHeader
		hasNext              bool
	)

	if isRoot {
		wLeaf.Release()
		leftID = nextAlloc()
		rightID = nextAlloc()
		wLeft, err = rw.WritePage(ctx, leftID)
		if err != nil {
			return 0, 0, 0, wrapPageErr(err)
		}
		if err := initLeafPage(wLeft, 0, rightID); err != nil {
			wLeft.Release()
			return 0, 0, 0, err
		}
	} else {
		leftID = leafID
		wLeft = wLeaf
		rightID = nextAlloc()
		if oldNext != 0 {
			wNext, err = rw.WritePage(ctx, oldNext)
			if err != nil {
				wLeft.Release()
				return 0, 0, 0, wrapPageErr(err)
			}
			hasNext = true
			nh, err = readSlottedHeader(
				wNext.Kind(),
				wNext.Flags(),
				wNext.TypeHeader(),
				payloadLen,
				oldNext,
				rw.TotalPages(),
			)
			if err != nil || wNext.Kind() != page.KindTableLeaf || nh.auxID1 != leafID {
				wNext.Release()
				wLeft.Release()
				if err == nil {
					err = ErrCorruptTree
				}
				return 0, 0, 0, err
			}
			if _, err := validateLeafFull(wNext.Payload(), nh); err != nil {
				wNext.Release()
				wLeft.Release()
				return 0, 0, 0, err
			}
		}
	}

	wRight, err = rw.WritePage(ctx, rightID)
	if err != nil {
		wLeft.Release()
		if hasNext {
			wNext.Release()
		}
		return 0, 0, 0, wrapPageErr(err)
	}
	if err := initLeafPage(wRight, leftID, oldNext); err != nil {
		wLeft.Release()
		wRight.Release()
		if hasNext {
			wNext.Release()
		}
		return 0, 0, 0, err
	}

	if err := writeLeafCellsFromSources(
		wLeft, oldPrev, rightID, src, hdr, nil, slottedHeader{}, refs[:bestSplit], key, flags, data,
	); err != nil {
		wLeft.Release()
		wRight.Release()
		if hasNext {
			wNext.Release()
		}
		return 0, 0, 0, err
	}
	if err := writeLeafCellsFromSources(
		wRight, leftID, oldNext, src, hdr, nil, slottedHeader{}, refs[bestSplit:], key, flags, data,
	); err != nil {
		wLeft.Release()
		wRight.Release()
		if hasNext {
			wNext.Release()
		}
		return 0, 0, 0, err
	}

	if hasNext {
		nh.auxID1 = rightID
		writeSlottedHeader(wNext.TypeHeader(), nh)
		wNext.Release()
	}

	wLeft.Release()
	wRight.Release()
	return promotedSep, leftID, rightID, nil
}

func buildExpandedInterior(
	pl []byte,
	hdr slottedHeader,
	pageID, rootID page.ID,
	totalPages uint32,
	childIdx int,
	inLeftChild page.ID,
	inSep int64,
	inRightChild page.ID,
	keys []int64,
	children []page.ID,
) (int, error) {
	n := int(hdr.cellCount)
	if n+1 > len(keys) || n+2 > len(children) || childIdx < 0 || childIdx > n {
		return 0, ErrCorruptTree
	}
	for i := range childIdx {
		lc, sk, err := readInteriorCellAt(pl, hdr, i, pageID, rootID, totalPages)
		if err != nil {
			return 0, err
		}
		children[i] = lc
		keys[i] = sk
	}
	children[childIdx] = inLeftChild
	keys[childIdx] = inSep
	children[childIdx+1] = inRightChild
	for i := childIdx; i < n; i++ {
		lc, sk, err := readInteriorCellAt(pl, hdr, i, pageID, rootID, totalPages)
		if err != nil {
			return 0, err
		}
		dst := i + 1
		keys[dst] = sk
		if i > childIdx {
			children[dst] = lc
		}
	}
	if childIdx < n {
		children[n+1] = hdr.auxID1
	}
	return n + 1, nil
}

func insertIntoInterior(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	pageID, rootID page.ID,
	childIdx int,
	leftChild page.ID,
	sepKey int64,
	rightChild page.ID,
) error {
	w, err := rw.WritePage(ctx, pageID)
	if err != nil {
		return wrapPageErr(err)
	}
	defer w.Release()

	hdr, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, pageID, rw.TotalPages())
	if err != nil || w.Kind() != page.KindTableInterior {
		if err == nil {
			err = ErrCorruptTree
		}
		return err
	}
	if err := validateInteriorFull(w.Payload(), hdr, pageID, rootID, rw.TotalPages()); err != nil {
		return err
	}

	var keys [maxInteriorCellsPerPage + 2]int64
	var children [maxInteriorCellsPerPage + 3]page.ID
	totalKeys, err := buildExpandedInterior(
		w.Payload(), hdr, pageID, rootID, rw.TotalPages(),
		childIdx, leftChild, sepKey, rightChild, keys[:], children[:],
	)
	if err != nil {
		return err
	}
	return writeInteriorCellsFromSlices(w, keys[:totalKeys], children[:totalKeys+1])
}

func splitInteriorNode(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	pageID, rootID page.ID,
	isRoot bool,
	nextAlloc func() page.ID,
	childIdx int,
	inLeftChild page.ID,
	inSep int64,
	inRightChild page.ID,
) (promotedSep int64, leftID, rightID page.ID, err error) {
	w, err := rw.WritePage(ctx, pageID)
	if err != nil {
		return 0, 0, 0, wrapPageErr(err)
	}
	hdr, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, pageID, rw.TotalPages())
	if err != nil || w.Kind() != page.KindTableInterior {
		w.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return 0, 0, 0, err
	}
	if err := validateInteriorFull(w.Payload(), hdr, pageID, rootID, rw.TotalPages()); err != nil {
		w.Release()
		return 0, 0, 0, err
	}

	var keys [maxInteriorCellsPerPage + 2]int64
	var children [maxInteriorCellsPerPage + 3]page.ID
	totalKeys, err := buildExpandedInterior(
		w.Payload(), hdr, pageID, rootID, rw.TotalPages(),
		childIdx, inLeftChild, inSep, inRightChild, keys[:], children[:],
	)
	if err != nil {
		w.Release()
		return 0, 0, 0, err
	}
	mid := totalKeys / 2
	promotedSep = keys[mid]

	var wLeft, wRight pager.WritablePage
	if isRoot {
		w.Release()
		leftID = nextAlloc()
		rightID = nextAlloc()
		wLeft, err = rw.WritePage(ctx, leftID)
		if err != nil {
			return 0, 0, 0, wrapPageErr(err)
		}
		if err := initInteriorPage(wLeft, children[mid]); err != nil {
			wLeft.Release()
			return 0, 0, 0, err
		}
	} else {
		leftID = pageID
		wLeft = w
		rightID = nextAlloc()
	}

	wRight, err = rw.WritePage(ctx, rightID)
	if err != nil {
		wLeft.Release()
		return 0, 0, 0, wrapPageErr(err)
	}
	if err := initInteriorPage(wRight, children[totalKeys]); err != nil {
		wLeft.Release()
		wRight.Release()
		return 0, 0, 0, err
	}

	if err := writeInteriorCellsFromSlices(wLeft, keys[:mid], children[:mid+1]); err != nil {
		wLeft.Release()
		wRight.Release()
		return 0, 0, 0, err
	}
	if err := writeInteriorCellsFromSlices(wRight, keys[mid+1:totalKeys], children[mid+1:totalKeys+1]); err != nil {
		wLeft.Release()
		wRight.Release()
		return 0, 0, 0, err
	}

	wLeft.Release()
	wRight.Release()
	return promotedSep, leftID, rightID, nil
}

// Delete removes key, freeing any whole-row overflow chain and rebalancing/merging nodes.
func (t Table) Delete(ctx context.Context, rw pager.PageReadWriter, key int64) (bool, error) {
	payloadLen, err := validateRootReader(ctx, rw, t.Root)
	if err != nil {
		return false, err
	}

	var path [MaxTreeDepth]pathEntry
	view, leafID, hdr, depth, err := descendToLeaf(ctx, rw, t.Root, payloadLen, key, &path)
	if err != nil {
		return false, err
	}

	usedBefore, err := ensureTableLeafVerified(view, hdr)
	if err != nil {
		view.Release()
		return false, err
	}

	idx, found, err := searchLeaf(view.Payload(), hdr, key)
	if err != nil || !found {
		view.Release()
		return false, err
	}

	_, oldFlags, oldData, oldCellSize, err := readLeafCellAt(view.Payload(), hdr, idx)
	if err != nil {
		view.Release()
		return false, err
	}
	var oldPtr record.ToastPointer
	hasOldToast := false
	if oldFlags == cellFlagOverflow {
		oldPtr, err = record.DecodeToastPointer(oldData)
		if err != nil {
			view.Release()
			return false, err
		}
		hasOldToast = true
	}
	view.Release()

	usedAfter := usedBefore - (slotSize + oldCellSize)
	mustRebalance := leafID != t.Root && (hdr.cellCount <= 1 || usedAfter < minFillBytes(payloadLen))
	eagerMerge, eagerPreferLeft := false, false
	if !mustRebalance && leafID != t.Root && usedAfter < eagerMergeTriggerBytes(payloadLen) {
		eagerMerge, eagerPreferLeft, err = t.canEagerMergeLeaf(
			ctx, rw, payloadLen, path[:depth-1], usedAfter,
		)
		if err != nil {
			return false, err
		}
	}

	applyDelete := func() error {
		wLeaf, err := rw.WritePage(ctx, leafID)
		if err != nil {
			return wrapPageErr(err)
		}
		hdr, err = readSlottedHeader(
			wLeaf.Kind(),
			wLeaf.Flags(),
			wLeaf.TypeHeader(),
			payloadLen,
			leafID,
			rw.TotalPages(),
		)
		if err != nil || wLeaf.Kind() != page.KindTableLeaf {
			wLeaf.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if err := ensureTableLeafVerifiedWrite(wLeaf, hdr); err != nil {
			wLeaf.Release()
			return err
		}
		hdr, err = leafDeleteAt(wLeaf, hdr, idx)
		used := leafUsedBytes(len(wLeaf.Payload()), hdr)
		wLeaf.Release()
		if err != nil {
			return err
		}

		if leafID != t.Root {
			if hdr.cellCount == 0 || used < minFillBytes(payloadLen) {
				if err := t.rebalanceAfterDelete(
					ctx, rw, payloadLen, path[:depth-1], leafID, false, false,
				); err != nil {
					return err
				}
			} else if eagerMerge && used < eagerMergeTriggerBytes(payloadLen) {
				if err := t.rebalanceAfterDelete(
					ctx, rw, payloadLen, path[:depth-1], leafID, true, eagerPreferLeft,
				); err != nil {
					return err
				}
			}
		}

		if hasOldToast {
			if err := record.FreeToast(ctx, rw, oldPtr); err != nil {
				return err
			}
		}
		return nil
	}

	if hasOldToast || mustRebalance || eagerMerge {
		if err := withInternalSavepoint(ctx, rw, applyDelete); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := applyDelete(); err != nil {
		return false, err
	}
	return true, nil
}

func (t Table) canEagerMergeLeaf(
	ctx context.Context,
	rw pager.PageReader,
	payloadLen int,
	ancestors []pathEntry,
	curUsed int,
) (canMerge, preferLeft bool, err error) {
	if len(ancestors) == 0 {
		return false, false, nil
	}
	step := ancestors[len(ancestors)-1]
	parentID := step.pageID
	childIdx := step.childIdx
	totalPages := rw.TotalPages()

	vParent, err := rw.ReadPage(ctx, parentID)
	if err != nil {
		return false, false, wrapPageErr(err)
	}
	pHdr, err := readSlottedHeader(
		vParent.Kind(), vParent.Flags(), vParent.TypeHeader(), payloadLen, parentID, totalPages,
	)
	if err != nil || vParent.Kind() != page.KindTableInterior {
		vParent.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, false, err
	}
	if err := ensureTableInteriorVerified(vParent, pHdr, parentID, t.Root, totalPages); err != nil {
		vParent.Release()
		return false, false, err
	}
	if pHdr.cellCount == 0 {
		vParent.Release()
		return false, false, ErrCorruptTree
	}

	var cands [2]struct {
		id     page.ID
		isLeft bool
	}
	nCand := 0
	if childIdx < int(pHdr.cellCount) {
		var rightSibID page.ID
		if childIdx+1 < int(pHdr.cellCount) {
			rightSibID, _, err = readInteriorCellAt(vParent.Payload(), pHdr, childIdx+1, parentID, t.Root, totalPages)
			if err != nil {
				vParent.Release()
				return false, false, err
			}
		} else {
			rightSibID = pHdr.auxID1
		}
		cands[nCand] = struct {
			id     page.ID
			isLeft bool
		}{id: rightSibID, isLeft: false}
		nCand++
	}
	if childIdx > 0 {
		leftSibID, _, err := readInteriorCellAt(vParent.Payload(), pHdr, childIdx-1, parentID, t.Root, totalPages)
		if err != nil {
			vParent.Release()
			return false, false, err
		}
		cands[nCand] = struct {
			id     page.ID
			isLeft bool
		}{id: leftSibID, isLeft: true}
		nCand++
	}
	vParent.Release()

	target := eagerMergeTargetBytes(payloadLen)
	for _, cand := range cands[:nCand] {
		vSib, err := rw.ReadPage(ctx, cand.id)
		if err != nil {
			return false, false, wrapPageErr(err)
		}
		sHdr, err := readSlottedHeader(
			vSib.Kind(), vSib.Flags(), vSib.TypeHeader(), payloadLen, cand.id, totalPages,
		)
		if err != nil || vSib.Kind() != page.KindTableLeaf {
			vSib.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, false, err
		}
		sibUsed, err := ensureTableLeafVerified(vSib, sHdr)
		vSib.Release()
		if err != nil {
			return false, false, err
		}
		if curUsed+sibUsed <= target {
			return true, cand.isLeft, nil
		}
	}
	return false, false, nil
}

func (t Table) rebalanceAfterDelete(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	ancestors []pathEntry,
	curID page.ID,
	mergeOnly, preferLeft bool,
) error {
	minFill := minFillBytes(payloadLen)
	totalPages := rw.TotalPages()

	for _, step := range slices.Backward(ancestors) {
		parentID := step.pageID
		childIdx := step.childIdx

		wParent, err := rw.WritePage(ctx, parentID)
		if err != nil {
			return wrapPageErr(err)
		}
		pHdr, err := readSlottedHeader(
			wParent.Kind(),
			wParent.Flags(),
			wParent.TypeHeader(),
			payloadLen,
			parentID,
			totalPages,
		)
		if err != nil || wParent.Kind() != page.KindTableInterior {
			wParent.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if err := validateInteriorFull(wParent.Payload(), pHdr, parentID, t.Root, totalPages); err != nil {
			wParent.Release()
			return err
		}
		if pHdr.cellCount == 0 {
			wParent.Release()
			return ErrCorruptTree
		}

		// Pick sibling (prefer right unless eager merge selected left, else left).
		curIsLeft := childIdx < int(pHdr.cellCount) && (!preferLeft || childIdx == 0)
		var sibID page.ID
		var sepIdx int
		if curIsLeft {
			sepIdx = childIdx
			if childIdx+1 < int(pHdr.cellCount) {
				sibID, _, err = readInteriorCellAt(wParent.Payload(), pHdr, childIdx+1, parentID, t.Root, totalPages)
				if err != nil {
					wParent.Release()
					return err
				}
			} else {
				sibID = pHdr.auxID1
			}
		} else {
			sepIdx = childIdx - 1
			sibID, _, err = readInteriorCellAt(wParent.Payload(), pHdr, sepIdx, parentID, t.Root, totalPages)
			if err != nil {
				wParent.Release()
				return err
			}
		}

		var leftID, rightID page.ID
		if curIsLeft {
			leftID, rightID = curID, sibID
		} else {
			leftID, rightID = sibID, curID
		}

		wLeft, err := rw.WritePage(ctx, leftID)
		if err != nil {
			wParent.Release()
			return wrapPageErr(err)
		}
		wRight, err := rw.WritePage(ctx, rightID)
		if err != nil {
			wLeft.Release()
			wParent.Release()
			return wrapPageErr(err)
		}

		leftKind := wLeft.Kind()
		if leftKind != wRight.Kind() || (leftKind != page.KindTableLeaf && leftKind != page.KindTableInterior) {
			wRight.Release()
			wLeft.Release()
			wParent.Release()
			return ErrCorruptTree
		}

		var merged bool
		var freedPage page.ID
		if leftKind == page.KindTableLeaf {
			merged, freedPage, err = rebalanceLeaves(
				ctx, rw, payloadLen, t.Root, wParent, pHdr, sepIdx, wLeft, wRight, mergeOnly,
			)
		} else {
			merged, freedPage, err = rebalanceInteriors(
				payloadLen, t.Root, totalPages, wParent, pHdr, sepIdx, wLeft, wRight,
			)
		}
		mergeOnly = false
		preferLeft = false

		if err != nil {
			wRight.Release()
			wLeft.Release()
			wParent.Release()
			return err
		}

		wRight.Release()
		wLeft.Release()

		if !merged {
			wParent.Release()
			return nil
		}

		// Re-read updated parent header after merge.
		pHdr, err = readSlottedHeader(
			wParent.Kind(),
			wParent.Flags(),
			wParent.TypeHeader(),
			payloadLen,
			parentID,
			totalPages,
		)
		if err != nil {
			wParent.Release()
			return err
		}

		if parentID == t.Root {
			if pHdr.cellCount == 0 {
				onlyChild := pHdr.auxID1
				return collapseSingleChildRoot(ctx, rw, wParent, freedPage, onlyChild)
			}
			wParent.Release()
			return rw.FreePage(ctx, freedPage)
		}

		parentUsed := int(pHdr.cellCount) * (slotSize + interiorCellSize)
		wParent.Release()
		if err := rw.FreePage(ctx, freedPage); err != nil {
			return err
		}
		if parentUsed >= minFill {
			return nil
		}
		curID = parentID
	}
	return nil
}

func rebalanceLeaves(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	rootID page.ID,
	wParent pager.WritablePage,
	pHdr slottedHeader,
	sepIdx int,
	wLeft, wRight pager.WritablePage,
	mergeOnly bool,
) (merged bool, freedPage page.ID, err error) {
	totalPages := rw.TotalPages()
	leftID, rightID := wLeft.ID(), wRight.ID()

	lHdr, err := readSlottedHeader(
		page.KindTableLeaf,
		wLeft.Flags(),
		wLeft.TypeHeader(),
		payloadLen,
		leftID,
		totalPages,
	)
	if err != nil {
		return false, 0, err
	}
	rHdr, err := readSlottedHeader(
		page.KindTableLeaf,
		wRight.Flags(),
		wRight.TypeHeader(),
		payloadLen,
		rightID,
		totalPages,
	)
	if err != nil {
		return false, 0, err
	}
	lUsed, err := validateLeafFull(wLeft.Payload(), lHdr)
	if err != nil {
		return false, 0, err
	}
	rUsed, err := validateLeafFull(wRight.Payload(), rHdr)
	if err != nil {
		return false, 0, err
	}
	if lHdr.auxID2 != rightID || rHdr.auxID1 != leftID {
		return false, 0, ErrCorruptTree
	}

	var bufL, bufR [page.PageSize]byte
	srcL := bufL[:payloadLen]
	srcR := bufR[:payloadLen]
	copy(srcL, wLeft.Payload())
	copy(srcR, wRight.Payload())

	nL := int(lHdr.cellCount)
	nR := int(rHdr.cellCount)
	if nL > 0 && nR > 0 {
		lastLeftKey, _, _, _, err := readLeafCellAt(srcL, lHdr, nL-1)
		if err != nil {
			return false, 0, err
		}
		firstRightKey, _, _, _, err := readLeafCellAt(srcR, rHdr, 0)
		if err != nil {
			return false, 0, err
		}
		if lastLeftKey >= firstRightKey {
			return false, 0, ErrCorruptTree
		}
	}
	var refsBuf [maxLeafCellsPerPage*2 + 2]leafCellSrc
	nTotal := 0
	for i := range nL {
		_, _, _, sz, _ := readLeafCellAt(srcL, lHdr, i)
		refsBuf[nTotal] = leafCellSrc{idx: int16(i), size: uint16(sz)}
		nTotal++
	}
	for i := range nR {
		_, _, _, sz, _ := readLeafCellAt(srcR, rHdr, i)
		refsBuf[nTotal] = leafCellSrc{idx: int16(-i - 1), size: uint16(sz)}
		nTotal++
	}
	refs := refsBuf[:nTotal]

	// Merge if combined cells fit (or fit within eager target when mergeOnly).
	mergeLimit := payloadLen
	if mergeOnly {
		mergeLimit = eagerMergeTargetBytes(payloadLen)
	}
	if lUsed+rUsed <= mergeLimit {
		var (
			wNext   pager.WritablePage
			nh      slottedHeader
			hasNext bool
		)
		if rHdr.auxID2 != 0 {
			wNext, err = rw.WritePage(ctx, rHdr.auxID2)
			if err != nil {
				return false, 0, wrapPageErr(err)
			}
			hasNext = true
			nh, err = readSlottedHeader(
				wNext.Kind(),
				wNext.Flags(),
				wNext.TypeHeader(),
				payloadLen,
				rHdr.auxID2,
				totalPages,
			)
			if err != nil || wNext.Kind() != page.KindTableLeaf || nh.auxID1 != rightID {
				wNext.Release()
				if err == nil {
					err = ErrCorruptTree
				}
				return false, 0, err
			}
			if _, err := validateLeafFull(wNext.Payload(), nh); err != nil {
				wNext.Release()
				return false, 0, err
			}
		}

		if err := writeLeafCellsFromSources(
			wLeft, lHdr.auxID1, rHdr.auxID2, srcL, lHdr, srcR, rHdr, refs, 0, 0, nil,
		); err != nil {
			if hasNext {
				wNext.Release()
			}
			return false, 0, err
		}
		if hasNext {
			nh.auxID1 = leftID
			writeSlottedHeader(wNext.TypeHeader(), nh)
			wNext.Release()
		}

		if err := removeInteriorSeparator(wParent, pHdr, rootID, sepIdx, leftID, totalPages); err != nil {
			return false, 0, err
		}
		return true, rightID, nil
	}

	if mergeOnly {
		return false, 0, nil
	}
	// Preserve high fill factor on the left sibling when deleting from a non-empty rightmost tail leaf.
	if rHdr.auxID2 == 0 && nR > 0 && lUsed >= minFillBytes(payloadLen) {
		return false, 0, nil
	}

	// Borrow: pick split point minimizing max(leftBytes, rightBytes) so both sides fit.
	totalUsed := lUsed + rUsed
	bestSplit := -1
	bestMax := totalUsed + 1
	acc := 0
	for i := range nTotal - 1 {
		acc += slotSize + int(refs[i].size)
		rightAcc := totalUsed - acc
		if acc <= payloadLen && rightAcc <= payloadLen {
			m := max(acc, rightAcc)
			if m < bestMax {
				bestMax = m
				bestSplit = i + 1
			}
		}
	}
	if bestSplit < 1 {
		return false, 0, ErrCorruptTree
	}

	if err := writeLeafCellsFromSources(
		wLeft, lHdr.auxID1, rightID, srcL, lHdr, srcR, rHdr, refs[:bestSplit], 0, 0, nil,
	); err != nil {
		return false, 0, err
	}
	if err := writeLeafCellsFromSources(
		wRight, leftID, rHdr.auxID2, srcL, lHdr, srcR, rHdr, refs[bestSplit:], 0, 0, nil,
	); err != nil {
		return false, 0, err
	}

	newRHdr, _ := readSlottedHeader(page.KindTableLeaf, 0, wRight.TypeHeader(), payloadLen, rightID, totalPages)
	newSep, _, _, _, err := readLeafCellAt(wRight.Payload(), newRHdr, 0)
	if err != nil {
		return false, 0, err
	}
	updateInteriorSeparatorKey(wParent.Payload(), sepIdx, newSep)
	return false, 0, nil
}

func rebalanceInteriors(
	payloadLen int,
	rootID page.ID,
	totalPages uint32,
	wParent pager.WritablePage,
	pHdr slottedHeader,
	sepIdx int,
	wLeft, wRight pager.WritablePage,
) (merged bool, freedPage page.ID, err error) {
	leftID, rightID := wLeft.ID(), wRight.ID()
	parentID := wParent.ID()

	lHdr, err := readSlottedHeader(
		page.KindTableInterior,
		wLeft.Flags(),
		wLeft.TypeHeader(),
		payloadLen,
		leftID,
		totalPages,
	)
	if err != nil {
		return false, 0, err
	}
	rHdr, err := readSlottedHeader(
		page.KindTableInterior,
		wRight.Flags(),
		wRight.TypeHeader(),
		payloadLen,
		rightID,
		totalPages,
	)
	if err != nil {
		return false, 0, err
	}
	if err := validateInteriorFull(wLeft.Payload(), lHdr, leftID, rootID, totalPages); err != nil {
		return false, 0, err
	}
	if err := validateInteriorFull(wRight.Payload(), rHdr, rightID, rootID, totalPages); err != nil {
		return false, 0, err
	}

	_, parentSep, err := readInteriorCellAt(wParent.Payload(), pHdr, sepIdx, parentID, rootID, totalPages)
	if err != nil {
		return false, 0, err
	}

	nL := int(lHdr.cellCount)
	nR := int(rHdr.cellCount)
	if nL > 0 {
		_, lLastSep, err := readInteriorCellAt(wLeft.Payload(), lHdr, nL-1, leftID, rootID, totalPages)
		if err != nil {
			return false, 0, err
		}
		if lLastSep >= parentSep {
			return false, 0, ErrCorruptTree
		}
	}
	if nR > 0 {
		_, rFirstSep, err := readInteriorCellAt(wRight.Payload(), rHdr, 0, rightID, rootID, totalPages)
		if err != nil {
			return false, 0, err
		}
		if parentSep >= rFirstSep {
			return false, 0, ErrCorruptTree
		}
	}
	totalKeys := nL + 1 + nR
	var keys [maxInteriorCellsPerPage*2 + 2]int64
	var children [maxInteriorCellsPerPage*2 + 3]page.ID

	lPl := wLeft.Payload()
	for i := range nL {
		lc, sk, err := readInteriorCellAt(lPl, lHdr, i, leftID, rootID, totalPages)
		if err != nil {
			return false, 0, err
		}
		children[i] = lc
		keys[i] = sk
	}
	children[nL] = lHdr.auxID1
	keys[nL] = parentSep

	rPl := wRight.Payload()
	for i := range nR {
		lc, sk, err := readInteriorCellAt(rPl, rHdr, i, rightID, rootID, totalPages)
		if err != nil {
			return false, 0, err
		}
		children[nL+1+i] = lc
		keys[nL+1+i] = sk
	}
	children[totalKeys] = rHdr.auxID1

	if totalKeys*(slotSize+interiorCellSize) <= payloadLen {
		if err := writeInteriorCellsFromSlices(wLeft, keys[:totalKeys], children[:totalKeys+1]); err != nil {
			return false, 0, err
		}
		if err := removeInteriorSeparator(wParent, pHdr, rootID, sepIdx, leftID, totalPages); err != nil {
			return false, 0, err
		}
		return true, rightID, nil
	}

	mid := totalKeys / 2
	if err := writeInteriorCellsFromSlices(wLeft, keys[:mid], children[:mid+1]); err != nil {
		return false, 0, err
	}
	if err := writeInteriorCellsFromSlices(wRight, keys[mid+1:totalKeys], children[mid+1:totalKeys+1]); err != nil {
		return false, 0, err
	}
	updateInteriorSeparatorKey(wParent.Payload(), sepIdx, keys[mid])
	return false, 0, nil
}

func updateInteriorSeparatorKey(pl []byte, sepIdx int, newSep int64) {
	off := int(binary.LittleEndian.Uint16(pl[sepIdx*slotSize : sepIdx*slotSize+2]))
	binary.LittleEndian.PutUint64(pl[off+4:off+12], uint64(newSep))
}

func removeInteriorSeparator(
	wParent pager.WritablePage,
	pHdr slottedHeader,
	rootID page.ID,
	sepIdx int,
	mergedLeftID page.ID,
	totalPages uint32,
) error {
	pl := wParent.Payload()
	n := int(pHdr.cellCount)
	var keys [maxInteriorCellsPerPage + 1]int64
	var children [maxInteriorCellsPerPage + 2]page.ID

	outIdx := 0
	for i := range n {
		lc, sk, err := readInteriorCellAt(pl, pHdr, i, wParent.ID(), rootID, totalPages)
		if err != nil {
			return err
		}
		if i == sepIdx {
			continue
		}
		if i == sepIdx+1 {
			lc = mergedLeftID
		}
		children[outIdx] = lc
		keys[outIdx] = sk
		outIdx++
	}
	if sepIdx+1 == n {
		children[outIdx] = mergedLeftID
	} else {
		children[outIdx] = pHdr.auxID1
	}

	return writeInteriorCellsFromSlices(wParent, keys[:outIdx], children[:outIdx+1])
}

// Drop frees every page in the B+Tree, including interior nodes, leaves, whole-row overflow chains, and Root.
func (t Table) Drop(ctx context.Context, rw pager.PageReadWriter) error {
	payloadLen, err := validateRootReader(ctx, rw, t.Root)
	if err != nil {
		return err
	}
	return withInternalSavepoint(ctx, rw, func() error {
		return dropBTree(ctx, rw, t.Root, payloadLen, false)
	})
}

func collapseSingleChildRoot(
	ctx context.Context,
	rw pager.PageReadWriter,
	wRoot pager.WritablePage,
	freedPage, onlyChild page.ID,
) error {
	vChild, err := rw.ReadPage(ctx, onlyChild)
	if err != nil {
		wRoot.Release()
		return wrapPageErr(err)
	}
	if err := wRoot.SetKind(vChild.Kind()); err != nil {
		vChild.Release()
		wRoot.Release()
		return err
	}
	wRoot.SetFlags(vChild.Flags())
	copy(wRoot.TypeHeader(), vChild.TypeHeader())
	copy(wRoot.Payload(), vChild.Payload())
	vChild.Release()
	wRoot.Release()
	if err := rw.FreePage(ctx, freedPage); err != nil {
		return err
	}
	return rw.FreePage(ctx, onlyChild)
}

func dropBTree(
	ctx context.Context,
	rw pager.PageReadWriter,
	root page.ID,
	payloadLen int,
	isIndex bool,
) error {
	totalPages := rw.TotalPages()
	leafKind := page.KindTableLeaf
	intKind := page.KindTableInterior
	if isIndex {
		leafKind = page.KindIndexLeaf
		intKind = page.KindIndexInterior
	}

	type dropNode struct {
		id    page.ID
		depth int
	}
	stack := make([]dropNode, 1, 32)
	stack[0] = dropNode{id: root, depth: 1}
	visited := make(map[page.ID]struct{}, 32)

	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		curr := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if _, seen := visited[curr.id]; seen {
			return ErrCorruptTree
		}
		visited[curr.id] = struct{}{}

		v, err := rw.ReadPage(ctx, curr.id)
		if err != nil {
			return wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != leafKind && kind != intKind {
			v.Release()
			return ErrCorruptTree
		}
		hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, curr.id, totalPages)
		if err != nil {
			v.Release()
			return err
		}

		if kind == leafKind {
			pl := v.Payload()
			var toasts []record.ToastPointer
			if isIndex {
				if _, err := validateIndexLeafFull(pl, hdr); err != nil {
					v.Release()
					return err
				}
				for i := range int(hdr.cellCount) {
					_, _, flags, inc, _, err := readIndexLeafCellAt(pl, hdr, i)
					if err != nil {
						v.Release()
						return err
					}
					if flags&indexFlagOverflow != 0 {
						ptr, err := record.DecodeToastPointer(inc)
						if err != nil {
							v.Release()
							return err
						}
						toasts = append(toasts, ptr)
					}
				}
			} else {
				if _, err := validateLeafFull(pl, hdr); err != nil {
					v.Release()
					return err
				}
				for i := range int(hdr.cellCount) {
					_, flags, data, _, err := readLeafCellAt(pl, hdr, i)
					if err != nil {
						v.Release()
						return err
					}
					if flags == cellFlagOverflow {
						ptr, err := record.DecodeToastPointer(data)
						if err != nil {
							v.Release()
							return err
						}
						toasts = append(toasts, ptr)
					}
				}
			}
			v.Release()

			for _, ptr := range toasts {
				if err := record.FreeToast(ctx, rw, ptr); err != nil {
					return err
				}
			}
			if err := rw.FreePage(ctx, curr.id); err != nil {
				return err
			}
			continue
		}

		if curr.depth >= MaxTreeDepth {
			v.Release()
			return ErrDepthExceeded
		}
		pl := v.Payload()
		if isIndex {
			if _, err := validateIndexInteriorFull(pl, hdr, curr.id, root, totalPages); err != nil {
				v.Release()
				return err
			}
			for i := range int(hdr.cellCount) {
				cid, _, _, _, err := readIndexInteriorCellAt(pl, hdr, i, curr.id, root, totalPages)
				if err != nil {
					v.Release()
					return err
				}
				stack = append(stack, dropNode{id: cid, depth: curr.depth + 1})
			}
		} else {
			if err := validateInteriorFull(pl, hdr, curr.id, root, totalPages); err != nil {
				v.Release()
				return err
			}
			for i := range int(hdr.cellCount) {
				cid, _, err := readInteriorCellAt(pl, hdr, i, curr.id, root, totalPages)
				if err != nil {
					v.Release()
					return err
				}
				stack = append(stack, dropNode{id: cid, depth: curr.depth + 1})
			}
		}
		stack = append(stack, dropNode{id: hdr.auxID1, depth: curr.depth + 1})
		v.Release()

		if err := rw.FreePage(ctx, curr.id); err != nil {
			return err
		}
	}
	return nil
}

// OpenCursor opens a bidirectional cursor over t.
func (t Table) OpenCursor(ctx context.Context, r pager.PageReader) (*TableCursor, error) {
	payloadLen, err := validateRootReader(ctx, r, t.Root)
	if err != nil {
		return nil, err
	}
	maxValBytes, err := resolveMaxValueBytes(t.MaxValueBytes)
	if err != nil {
		return nil, err
	}
	return &TableCursor{
		table:       t,
		r:           r,
		payloadLen:  payloadLen,
		maxValBytes: maxValBytes,
	}, nil
}

// TableCursor provides bidirectional iteration over a Table B+Tree snapshot.
type TableCursor struct {
	table       Table
	r           pager.PageReader
	payloadLen  int
	maxValBytes uint32

	hasPin   bool
	leafView pager.PageView
	leafHdr  slottedHeader
	slotIdx  int
	curKey   int64
	valid    bool
	closed   bool
}

func (c *TableCursor) releaseLeaf() {
	if c.hasPin {
		c.leafView.Release()
		c.hasPin = false
	}
	c.valid = false
}

func (c *TableCursor) positionAtLeaf(view pager.PageView, hdr slottedHeader, idx int) (bool, error) {
	key, _, _, _, err := readLeafCellAt(view.Payload(), hdr, idx)
	if err != nil {
		view.Release()
		return false, err
	}
	c.leafView = view
	c.hasPin = true
	c.leafHdr = hdr
	c.slotIdx = idx
	c.curKey = key
	c.valid = true
	return true, nil
}

func (c *TableCursor) descendExtreme(ctx context.Context, leftmost bool) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	totalPages := c.r.TotalPages()
	currID := c.table.Root
	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		v, err := c.r.ReadPage(ctx, currID)
		if err != nil {
			return false, wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != page.KindTableLeaf && kind != page.KindTableInterior {
			v.Release()
			return false, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), c.payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return false, err
		}
		if kind == page.KindTableLeaf {
			if _, err := ensureTableLeafVerified(v, hdr); err != nil {
				v.Release()
				return false, err
			}
			if hdr.cellCount == 0 {
				v.Release()
				if currID == c.table.Root {
					return false, nil
				}
				return false, ErrCorruptTree
			}
			idx := 0
			if !leftmost {
				idx = int(hdr.cellCount) - 1
			}
			return c.positionAtLeaf(v, hdr, idx)
		}
		if d == MaxTreeDepth {
			v.Release()
			return false, ErrDepthExceeded
		}
		if err := ensureTableInteriorVerified(v, hdr, currID, c.table.Root, totalPages); err != nil {
			v.Release()
			return false, err
		}
		var nextID page.ID
		if leftmost && hdr.cellCount > 0 {
			nextID, _, err = readInteriorCellAt(v.Payload(), hdr, 0, currID, c.table.Root, totalPages)
			if err != nil {
				v.Release()
				return false, err
			}
		} else {
			nextID = hdr.auxID1
		}
		v.Release()
		currID = nextID
	}
	return false, ErrDepthExceeded
}

// First positions the cursor at the smallest key in the table.
func (c *TableCursor) First(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, true)
}

// Last positions the cursor at the largest key in the table.
func (c *TableCursor) Last(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, false)
}

// Seek positions the cursor at the first entry with key >= target.
func (c *TableCursor) Seek(ctx context.Context, key int64) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	view, leafID, hdr, _, err := descendToLeaf(ctx, c.r, c.table.Root, c.payloadLen, key, nil)
	if err != nil {
		return false, err
	}
	if _, err := ensureTableLeafVerified(view, hdr); err != nil {
		view.Release()
		return false, err
	}
	if hdr.cellCount == 0 {
		view.Release()
		if leafID == c.table.Root {
			return false, nil
		}
		return false, ErrCorruptTree
	}

	idx, _, err := searchLeaf(view.Payload(), hdr, key)
	if err != nil {
		view.Release()
		return false, err
	}
	if idx < int(hdr.cellCount) {
		return c.positionAtLeaf(view, hdr, idx)
	}

	nextID := hdr.auxID2
	lastKey, _, _, _, err := readLeafCellAt(view.Payload(), hdr, int(hdr.cellCount)-1)
	view.Release()
	if err != nil {
		return false, err
	}
	if nextID == 0 {
		return false, nil
	}

	totalPages := c.r.TotalPages()
	nv, err := c.r.ReadPage(ctx, nextID)
	if err != nil {
		return false, wrapPageErr(err)
	}
	nh, err := readSlottedHeader(nv.Kind(), nv.Flags(), nv.TypeHeader(), c.payloadLen, nextID, totalPages)
	if err != nil || nv.Kind() != page.KindTableLeaf || nh.cellCount == 0 || nh.auxID1 != leafID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureTableLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	firstKey, _, _, _, err := readLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || firstKey <= lastKey || firstKey < key {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Next advances the cursor to the next entry in ascending key order.
func (c *TableCursor) Next(ctx context.Context) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		c.releaseLeaf()
		return false, err
	}
	if !c.valid {
		return false, nil
	}

	prevKey := c.curKey
	if c.slotIdx+1 < int(c.leafHdr.cellCount) {
		nextIdx := c.slotIdx + 1
		k, _, _, _, err := readLeafCellAt(c.leafView.Payload(), c.leafHdr, nextIdx)
		if err != nil || k <= prevKey {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = nextIdx
		c.curKey = k
		return true, nil
	}

	currID := c.leafView.ID()
	nextID := c.leafHdr.auxID2
	c.releaseLeaf()
	if nextID == 0 {
		return false, nil
	}

	totalPages := c.r.TotalPages()
	nv, err := c.r.ReadPage(ctx, nextID)
	if err != nil {
		return false, wrapPageErr(err)
	}
	nh, err := readSlottedHeader(nv.Kind(), nv.Flags(), nv.TypeHeader(), c.payloadLen, nextID, totalPages)
	if err != nil || nv.Kind() != page.KindTableLeaf || nh.cellCount == 0 || nh.auxID1 != currID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureTableLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	k, _, _, _, err := readLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || k <= prevKey {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Prev moves the cursor to the previous entry in descending key order.
func (c *TableCursor) Prev(ctx context.Context) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		c.releaseLeaf()
		return false, err
	}
	if !c.valid {
		return false, nil
	}

	nextKey := c.curKey
	if c.slotIdx > 0 {
		prevIdx := c.slotIdx - 1
		k, _, _, _, err := readLeafCellAt(c.leafView.Payload(), c.leafHdr, prevIdx)
		if err != nil || k >= nextKey {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = prevIdx
		c.curKey = k
		return true, nil
	}

	currID := c.leafView.ID()
	prevID := c.leafHdr.auxID1
	c.releaseLeaf()
	if prevID == 0 {
		return false, nil
	}

	totalPages := c.r.TotalPages()
	pv, err := c.r.ReadPage(ctx, prevID)
	if err != nil {
		return false, wrapPageErr(err)
	}
	ph, err := readSlottedHeader(pv.Kind(), pv.Flags(), pv.TypeHeader(), c.payloadLen, prevID, totalPages)
	if err != nil || pv.Kind() != page.KindTableLeaf || ph.cellCount == 0 || ph.auxID2 != currID {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureTableLeafVerified(pv, ph); err != nil {
		pv.Release()
		return false, err
	}
	lastIdx := int(ph.cellCount) - 1
	k, _, _, _, err := readLeafCellAt(pv.Payload(), ph, lastIdx)
	if err != nil || k >= nextKey {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(pv, ph, lastIdx)
}

// Key returns the current key when Valid() is true.
func (c *TableCursor) Key() int64 {
	if !c.Valid() {
		return 0
	}
	return c.curKey
}

// Value returns the current row payload when Valid() is true.
func (c *TableCursor) Value(ctx context.Context) ([]byte, error) {
	if c == nil || c.closed {
		return nil, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.valid {
		return nil, ErrInvalidArgument
	}
	_, flags, data, _, err := readLeafCellAt(c.leafView.Payload(), c.leafHdr, c.slotIdx)
	if err != nil {
		return nil, err
	}
	return readCellPayload(ctx, c.r, flags, data, c.maxValBytes)
}

// Valid reports whether the cursor is positioned on an entry.
func (c *TableCursor) Valid() bool {
	return c != nil && c.valid && !c.closed
}

// Close releases any held page pins idempotently.
func (c *TableCursor) Close() error {
	if c == nil || c.closed {
		return nil
	}
	c.releaseLeaf()
	c.closed = true
	return nil
}

// TableStats holds lightweight physical size estimates for a B+Tree table.
type TableStats struct {
	RowCount  int64
	LeafPages int64
	Depth     int
}

const maxEstStat int64 = 1 << 40

// EstimateStats samples the middle root-to-leaf path in O(depth) page reads to estimate
// table row count, leaf page count, and tree depth without scanning leaves.
func (t Table) EstimateStats(ctx context.Context, r pager.PageReader) (TableStats, error) {
	payloadLen, err := validateRootReader(ctx, r, t.Root)
	if err != nil {
		return TableStats{}, err
	}
	totalPages := r.TotalPages()
	currID := t.Root
	estLeaves := int64(1)

	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return TableStats{}, err
		}
		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return TableStats{}, wrapPageErr(err)
		}
		kind := v.Kind()
		hdr, herr := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, currID, totalPages)
		if herr != nil {
			v.Release()
			return TableStats{}, herr
		}
		switch kind {
		case page.KindTableLeaf:
			v.Release()
			if d == 1 {
				return TableStats{
					RowCount:  int64(hdr.cellCount),
					LeafPages: 1,
					Depth:     1,
				}, nil
			}
			estRows := estLeaves * max(int64(hdr.cellCount), 1)
			return TableStats{
				RowCount:  min(estRows, maxEstStat),
				LeafPages: estLeaves,
				Depth:     d,
			}, nil
		case page.KindTableInterior:
			if d == MaxTreeDepth {
				v.Release()
				return TableStats{}, ErrDepthExceeded
			}
			fanout := int64(hdr.cellCount) + 1
			if fanout > maxEstStat/max(estLeaves, 1) {
				estLeaves = maxEstStat
			} else {
				estLeaves *= fanout
			}
			var childID page.ID
			if hdr.cellCount == 0 {
				if !validChildPageID(hdr.auxID1, currID, t.Root, totalPages) {
					v.Release()
					return TableStats{}, ErrCorruptTree
				}
				childID = hdr.auxID1
			} else {
				var cerr error
				childID, _, cerr = readInteriorCellAt(
					v.Payload(),
					hdr,
					int(hdr.cellCount)/2,
					currID,
					t.Root,
					totalPages,
				)
				if cerr != nil {
					v.Release()
					return TableStats{}, cerr
				}
			}
			v.Release()
			currID = childID
		default:
			v.Release()
			return TableStats{}, ErrCorruptTree
		}
	}
	return TableStats{}, ErrDepthExceeded
}

// CountCells returns the exact number of live cells in t by descending the leftmost
// path and summing slotted leaf cell counts across the sibling leaf chain without
// decoding row payloads or TOAST pages.
func (t Table) CountCells(ctx context.Context, r pager.PageReader) (int64, error) {
	return countTreeCells(ctx, r, t.Root, false)
}

func countTreeCells(ctx context.Context, r pager.PageReader, root page.ID, isIndex bool) (int64, error) {
	payloadLen, err := validateRootReader(ctx, r, root)
	if err != nil {
		return 0, err
	}
	leafKind := page.KindTableLeaf
	intKind := page.KindTableInterior
	if isIndex {
		leafKind = page.KindIndexLeaf
		intKind = page.KindIndexInterior
	}

	totalPages := r.TotalPages()
	currID := root
	var total int64
	var prevID, nextID page.ID

	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return 0, wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != leafKind && kind != intKind {
			v.Release()
			return 0, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return 0, err
		}
		if kind == leafKind {
			if hdr.auxID1 != 0 {
				v.Release()
				return 0, ErrCorruptTree
			}
			if isIndex {
				if _, err := ensureIndexLeafVerified(v, hdr); err != nil {
					v.Release()
					return 0, err
				}
			} else if _, err := ensureTableLeafVerified(v, hdr); err != nil {
				v.Release()
				return 0, err
			}
			if hdr.cellCount == 0 {
				next := hdr.auxID2
				v.Release()
				if currID == root && next == 0 {
					return 0, nil
				}
				return 0, ErrCorruptTree
			}
			total = int64(hdr.cellCount)
			prevID = currID
			nextID = hdr.auxID2
			v.Release()
			break
		}
		if d == MaxTreeDepth {
			v.Release()
			return 0, ErrDepthExceeded
		}
		if isIndex {
			if err := ensureIndexInteriorVerified(v, hdr, currID, root, totalPages); err != nil {
				v.Release()
				return 0, err
			}
		} else if err := ensureTableInteriorVerified(v, hdr, currID, root, totalPages); err != nil {
			v.Release()
			return 0, err
		}
		var childID page.ID
		if hdr.cellCount > 0 {
			if isIndex {
				childID, _, _, _, err = readIndexInteriorCellAt(v.Payload(), hdr, 0, currID, root, totalPages)
			} else {
				childID, _, err = readInteriorCellAt(v.Payload(), hdr, 0, currID, root, totalPages)
			}
			if err != nil {
				v.Release()
				return 0, err
			}
		} else {
			if !validChildPageID(hdr.auxID1, currID, root, totalPages) {
				v.Release()
				return 0, ErrCorruptTree
			}
			childID = hdr.auxID1
		}
		v.Release()
		currID = childID
	}

	visited := uint64(1)
	for nextID != 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if visited >= uint64(totalPages) || nextID == root || nextID == prevID {
			return 0, ErrCorruptTree
		}
		v, err := r.ReadPage(ctx, nextID)
		if err != nil {
			return 0, wrapPageErr(err)
		}
		if v.Kind() != leafKind {
			v.Release()
			return 0, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(leafKind, v.Flags(), v.TypeHeader(), payloadLen, nextID, totalPages)
		if err != nil || hdr.cellCount == 0 || hdr.auxID1 != prevID {
			v.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return 0, err
		}
		if isIndex {
			if _, err := ensureIndexLeafVerified(v, hdr); err != nil {
				v.Release()
				return 0, err
			}
		} else if _, err := ensureTableLeafVerified(v, hdr); err != nil {
			v.Release()
			return 0, err
		}
		total += int64(hdr.cellCount)
		prevID = nextID
		nextID = hdr.auxID2
		visited++
		v.Release()
	}
	return total, nil
}
