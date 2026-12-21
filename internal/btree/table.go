package btree

import (
	"context"
	"slices"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

const internalSavepointPrefix = "__ghala_btree_"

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
			if d > 1 && hdr.cellCount == 0 {
				v.Release()
				return pager.PageView{}, 0, slottedHeader{}, 0, ErrCorruptTree
			}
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
		return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, applyUpsert)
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

	return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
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
	if isRoot && (oldPrev != 0 || oldNext != 0) {
		wLeaf.Release()
		return 0, 0, 0, ErrCorruptTree
	}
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

// Drop frees every page in the B+Tree, including interior nodes, leaves, whole-row overflow chains, and Root.
func (t Table) Drop(ctx context.Context, rw pager.PageReadWriter) error {
	payloadLen, err := validateRootReader(ctx, rw, t.Root)
	if err != nil {
		return err
	}
	return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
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
			if isIndex {
				if _, err := validateIndexLeafFull(pl, hdr); err != nil {
					v.Release()
					return err
				}
			} else {
				if _, err := validateLeafFull(pl, hdr); err != nil {
					v.Release()
					return err
				}
			}
			toasts, err := collectLeafToasts(pl, hdr, isIndex, true, false)
			if err != nil {
				v.Release()
				return err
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
		} else {
			if err := validateInteriorFull(pl, hdr, curr.id, root, totalPages); err != nil {
				v.Release()
				return err
			}
		}
		children, err := collectInteriorChildren(pl, hdr, curr.id, root, totalPages, isIndex)
		if err != nil {
			v.Release()
			return err
		}
		for _, cid := range children {
			stack = append(stack, dropNode{id: cid, depth: curr.depth + 1})
		}
		v.Release()

		if err := rw.FreePage(ctx, curr.id); err != nil {
			return err
		}
	}
	return nil
}
