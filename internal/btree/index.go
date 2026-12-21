package btree

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// Index represents a secondary, unique, or covering (INCLUDE) B+Tree rooted at Root.
// Root stays constant across splits and collapses.
type Index struct {
	Root          page.ID
	Unique        bool
	MaxValueBytes uint32
}

// CreateIndex allocates and initializes an empty Index B+Tree root leaf page.
func CreateIndex(ctx context.Context, rw pager.PageReadWriter, unique bool) (Index, error) {
	if err := ctx.Err(); err != nil {
		return Index{}, err
	}
	if rw == nil {
		return Index{}, ErrInvalidArgument
	}
	if _, err := validateUsableSize(rw.UsableSize()); err != nil {
		return Index{}, err
	}
	w, err := rw.AllocPage(ctx, page.KindIndexLeaf)
	if err != nil {
		return Index{}, err
	}
	rootID := w.ID()
	if err := initSlottedLeafPage(w, page.KindIndexLeaf, 0, 0); err != nil {
		w.Release()
		return Index{}, err
	}
	w.Release()
	return Index{Root: rootID, Unique: unique}, nil
}

func validateIndexKey(key []byte) error {
	if len(key) > record.MaxIndexKeyBytes {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, record.ErrIndexKeyTooLarge)
	}
	return nil
}

func descendIndexToLeaf(
	ctx context.Context,
	r pager.PageReader,
	root page.ID,
	payloadLen int,
	key []byte,
	rowKey int64,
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
		if kind != page.KindIndexLeaf && kind != page.KindIndexInterior {
			v.Release()
			return pager.PageView{}, 0, slottedHeader{}, 0, ErrCorruptTree
		}
		hdr, err = readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return pager.PageView{}, 0, slottedHeader{}, 0, err
		}
		if kind == page.KindIndexLeaf {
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
		childIdx, childID, err := searchIndexInterior(v, hdr, key, rowKey, currID, root, totalPages)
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

// checkUniqueNonNullConflict checks whether a non-NULL entry with key already exists,
// starting from (view, leafID, hdr, idx) positioned at the first entry >= (key, math.MinInt64).
// Always releases view.
func checkUniqueNonNullConflict(
	ctx context.Context,
	r pager.PageReader,
	payloadLen int,
	view pager.PageView,
	leafID page.ID,
	hdr slottedHeader,
	idx int,
	key []byte,
) error {
	totalPages := r.TotalPages()
	currView := view
	currID := leafID
	currHdr := hdr
	currIdx := idx

	for {
		if currIdx < int(currHdr.cellCount) {
			k, _, flags, _, _, err := readIndexLeafCellAt(currView.Payload(), currHdr, currIdx)
			if err != nil {
				currView.Release()
				return err
			}
			cmpKey := bytes.Compare(k, key)
			if cmpKey > 0 {
				currView.Release()
				return nil
			}
			if cmpKey == 0 && flags&indexFlagHasNull == 0 {
				currView.Release()
				return ErrDuplicateKey
			}
			currIdx++
			continue
		}

		nextID := currHdr.auxID2
		var prevLastKey []byte
		var prevLastRK int64
		if currHdr.cellCount > 0 {
			lk, lrk, _, _, _, err := readIndexLeafCellAt(currView.Payload(), currHdr, int(currHdr.cellCount)-1)
			if err != nil {
				currView.Release()
				return err
			}
			prevLastKey = append([]byte(nil), lk...)
			prevLastRK = lrk
		}
		currView.Release()
		if nextID == 0 {
			return nil
		}

		nv, err := r.ReadPage(ctx, nextID)
		if err != nil {
			return wrapPageErr(err)
		}
		nh, err := readSlottedHeader(nv.Kind(), nv.Flags(), nv.TypeHeader(), payloadLen, nextID, totalPages)
		if err != nil || nv.Kind() != page.KindIndexLeaf || nh.cellCount == 0 || nh.auxID1 != currID {
			nv.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if _, err := ensureIndexLeafVerified(nv, nh); err != nil {
			nv.Release()
			return err
		}
		fk, frk, _, _, _, err := readIndexLeafCellAt(nv.Payload(), nh, 0)
		if err != nil || (prevLastKey != nil && compareIndexEntry(fk, frk, prevLastKey, prevLastRK) <= 0) {
			nv.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		currView = nv
		currID = nextID
		currHdr = nh
		currIdx = 0
	}
}

// Insert stores (key, rowKey) -> include in idx.
// Unique indexes reject duplicate non-NULL keys with ErrDuplicateKey while allowing
// multiple NULL-containing tuples (hasNull == true) distinguished by rowKey.
func (idx Index) Insert(
	ctx context.Context,
	rw pager.PageReadWriter,
	key []byte,
	hasNull bool,
	rowKey int64,
	include []byte,
) error {
	payloadLen, err := validateRootReader(ctx, rw, idx.Root)
	if err != nil {
		return err
	}
	effectiveMax, err := resolveMaxValueBytes(idx.MaxValueBytes)
	if err != nil {
		return err
	}
	if err := validateIndexKey(key); err != nil {
		return err
	}
	if uint64(len(include)) > uint64(effectiveMax) {
		return ErrValueTooLarge
	}

	var path [MaxTreeDepth]pathEntry
	var (
		view    pager.PageView
		leafID  page.ID
		hdr     slottedHeader
		depth   int
		slotIdx int
		found   bool
	)

	if idx.Unique && !hasNull {
		v0, l0, h0, d0, err := descendIndexToLeaf(ctx, rw, idx.Root, payloadLen, key, math.MinInt64, &path)
		if err != nil {
			return err
		}
		if _, err := ensureIndexLeafVerified(v0, h0); err != nil {
			v0.Release()
			return err
		}
		i0, _, err := searchIndexLeaf(v0.Payload(), h0, key, math.MinInt64)
		if err != nil {
			v0.Release()
			return err
		}
		// Fast reuse if i0 is strictly inside this leaf and the next entry is already > key.
		reuseLeaf := false
		if i0 < int(h0.cellCount) {
			k0, _, _, _, _, err := readIndexLeafCellAt(v0.Payload(), h0, i0)
			if err != nil {
				v0.Release()
				return err
			}
			if bytes.Compare(k0, key) > 0 {
				reuseLeaf = true
			}
		} else if h0.auxID2 == 0 {
			reuseLeaf = true
		}
		if reuseLeaf {
			v0.Release()
			leafID, hdr, depth, slotIdx, found = l0, h0, d0, i0, false
		} else {
			if err := checkUniqueNonNullConflict(ctx, rw, payloadLen, v0, l0, h0, i0, key); err != nil {
				return err
			}
			view, leafID, hdr, depth, err = descendIndexToLeaf(ctx, rw, idx.Root, payloadLen, key, rowKey, &path)
			if err != nil {
				return err
			}
			if _, err := ensureIndexLeafVerified(view, hdr); err != nil {
				view.Release()
				return err
			}
			slotIdx, found, err = searchIndexLeaf(view.Payload(), hdr, key, rowKey)
			view.Release()
			if err != nil {
				return err
			}
		}
	} else {
		view, leafID, hdr, depth, err = descendIndexToLeaf(ctx, rw, idx.Root, payloadLen, key, rowKey, &path)
		if err != nil {
			return err
		}
		if _, err := ensureIndexLeafVerified(view, hdr); err != nil {
			view.Release()
			return err
		}
		slotIdx, found, err = searchIndexLeaf(view.Payload(), hdr, key, rowKey)
		view.Release()
		if err != nil {
			return err
		}
	}

	if found {
		return ErrDuplicateKey
	}

	baseFlags := uint8(0)
	if hasNull {
		baseFlags |= indexFlagHasNull
	}
	needsToast := len(include) > 0 && indexLeafCellHeaderSize+len(key)+len(include) > MaxInlineCellSize

	if !needsToast {
		w, err := rw.WritePage(ctx, leafID)
		if err != nil {
			return wrapPageErr(err)
		}
		hdr, err = readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, leafID, rw.TotalPages())
		if err != nil || w.Kind() != page.KindIndexLeaf {
			w.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if err := ensureIndexLeafVerifiedWrite(w, hdr); err != nil {
			w.Release()
			return err
		}
		done, err := indexLeafInsertInPlace(w, hdr, slotIdx, key, rowKey, baseFlags, include)
		w.Release()
		if err != nil || done {
			return err
		}
		return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
			return idx.splitAndPropagate(
				ctx, rw, payloadLen, path[:depth-1], leafID, slotIdx, key, rowKey, baseFlags, include,
			)
		})
	}

	return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
		var ptrBuf [record.ToastPointerSize]byte
		ptr, err := record.WriteToast(ctx, rw, include, effectiveMax)
		if err != nil {
			return err
		}
		encPtr, err := record.EncodeToastPointer(ptrBuf[:0], ptr)
		if err != nil {
			return err
		}
		cellFlags := baseFlags | indexFlagOverflow

		w, err := rw.WritePage(ctx, leafID)
		if err != nil {
			return wrapPageErr(err)
		}
		hdr, err = readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, leafID, rw.TotalPages())
		if err != nil || w.Kind() != page.KindIndexLeaf {
			w.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if err := ensureIndexLeafVerifiedWrite(w, hdr); err != nil {
			w.Release()
			return err
		}
		done, err := indexLeafInsertInPlace(w, hdr, slotIdx, key, rowKey, cellFlags, encPtr)
		w.Release()
		if err != nil || done {
			return err
		}
		return idx.splitAndPropagate(
			ctx, rw, payloadLen, path[:depth-1], leafID, slotIdx, key, rowKey, cellFlags, encPtr,
		)
	})
}

func (idx Index) splitAndPropagate(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	ancestors []pathEntry,
	leafID page.ID,
	slotIdx int,
	key []byte,
	rowKey int64,
	flags uint8,
	inc []byte,
) error {
	sep, leftID, rightID, err := splitIndexLeafNode(
		ctx, rw, payloadLen, leafID, leafID == idx.Root, slotIdx, key, rowKey, flags, inc,
	)
	if err != nil {
		return err
	}

	if len(ancestors) == 0 {
		return writeSingleSepIndexRoot(ctx, rw, idx.Root, leftID, sep, rightID)
	}

	return propagateIndexInteriorSplit(ctx, rw, payloadLen, idx.Root, ancestors, leftID, sep, rightID)
}

func writeSingleSepIndexRoot(
	ctx context.Context,
	rw pager.PageReadWriter,
	rootID, leftID page.ID,
	sep indexSep,
	rightID page.ID,
) error {
	wRoot, err := rw.WritePage(ctx, rootID)
	if err != nil {
		return wrapPageErr(err)
	}
	if err := initSlottedInteriorPage(wRoot, page.KindIndexInterior, rightID); err != nil {
		wRoot.Release()
		return err
	}
	seps := [1]indexSep{sep}
	children := [2]page.ID{leftID, rightID}
	err = writeIndexInteriorCellsFromSlices(wRoot, seps[:], children[:])
	wRoot.Release()
	return err
}

func propagateIndexInteriorSplit(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	rootID page.ID,
	ancestors []pathEntry,
	leftID page.ID,
	sep indexSep,
	rightID page.ID,
) error {
	for i, step := range slices.Backward(ancestors) {
		isRoot := i == 0
		inserted, err := tryInsertIntoIndexInterior(
			ctx, rw, payloadLen, step.pageID, rootID, step.childIdx, leftID, sep, rightID,
		)
		if err != nil {
			return err
		}
		if inserted {
			return nil
		}

		if isRoot && len(ancestors) >= MaxTreeDepth-1 {
			return ErrDepthExceeded
		}

		newSep, newLeft, newRight, err := splitIndexInteriorNode(
			ctx, rw, payloadLen, step.pageID, rootID, isRoot, step.childIdx, leftID, sep, rightID,
		)
		if err != nil {
			return err
		}
		leftID = newLeft
		rightID = newRight
		sep = newSep

		if isRoot {
			return writeSingleSepIndexRoot(ctx, rw, rootID, leftID, sep, rightID)
		}
	}
	return nil
}

func splitIndexLeafNode(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	leafID page.ID,
	isRoot bool,
	slotIdx int,
	key []byte,
	rowKey int64,
	flags uint8,
	inc []byte,
) (promoted indexSep, leftID, rightID page.ID, err error) {
	wLeaf, err := rw.WritePage(ctx, leafID)
	if err != nil {
		return indexSep{}, 0, 0, wrapPageErr(err)
	}
	hdr, err := readSlottedHeader(wLeaf.Kind(), wLeaf.Flags(), wLeaf.TypeHeader(), payloadLen, leafID, rw.TotalPages())
	if err != nil || wLeaf.Kind() != page.KindIndexLeaf {
		wLeaf.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return indexSep{}, 0, 0, err
	}
	if _, err := validateIndexLeafFull(wLeaf.Payload(), hdr); err != nil {
		wLeaf.Release()
		return indexSep{}, 0, 0, err
	}

	var srcBuf [page.PageSize]byte
	src := srcBuf[:payloadLen]
	copy(src, wLeaf.Payload())

	oldPrev := hdr.auxID1
	oldNext := hdr.auxID2
	if isRoot && (oldPrev != 0 || oldNext != 0) {
		wLeaf.Release()
		return indexSep{}, 0, 0, ErrCorruptTree
	}
	nOld := int(hdr.cellCount)

	var refsBuf [maxIndexLeafCellsPerPage + 2]leafCellSrc
	nTotal := 0
	totalUsed := 0
	newCellSz := indexLeafCellHeaderSize + len(key) + len(inc)

	for i := range nOld {
		if i == slotIdx {
			refsBuf[nTotal] = leafCellSrc{isNew: true, size: uint16(newCellSz)}
			totalUsed += slotSize + newCellSz
			nTotal++
		}
		_, _, _, _, sz, err := readIndexLeafCellAt(src, hdr, i)
		if err != nil {
			wLeaf.Release()
			return indexSep{}, 0, 0, err
		}
		refsBuf[nTotal] = leafCellSrc{isNew: false, idx: int16(i), size: uint16(sz)}
		totalUsed += slotSize + sz
		nTotal++
	}
	if slotIdx == nOld {
		refsBuf[nTotal] = leafCellSrc{isNew: true, size: uint16(newCellSz)}
		totalUsed += slotSize + newCellSz
		nTotal++
	}

	refs := refsBuf[:nTotal]
	if nTotal < 2 {
		wLeaf.Release()
		return indexSep{}, 0, 0, ErrCorruptTree
	}

	bestSplit := 1
	if oldNext == 0 && slotIdx == nOld {
		bestSplit = nTotal - 1
	} else {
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
		promoted = indexSep{key: slices.Clone(key), rowKey: rowKey}
	} else {
		k, rk, _, _, _, err := readIndexLeafCellAt(src, hdr, int(refs[bestSplit].idx))
		if err != nil {
			wLeaf.Release()
			return indexSep{}, 0, 0, err
		}
		promoted = indexSep{key: slices.Clone(k), rowKey: rk}
	}

	var (
		wLeft, wRight, wNext pager.WritablePage
		nh                   slottedHeader
		hasNext              bool
	)

	if isRoot {
		wLeaf.Release()
		wl, err := rw.AllocPage(ctx, page.KindIndexLeaf)
		if err != nil {
			return indexSep{}, 0, 0, err
		}
		leftID = wl.ID()
		wLeft = wl
		wr, err := rw.AllocPage(ctx, page.KindIndexLeaf)
		if err != nil {
			wLeft.Release()
			return indexSep{}, 0, 0, err
		}
		rightID = wr.ID()
		wRight = wr
		if err := initSlottedLeafPage(wLeft, page.KindIndexLeaf, 0, rightID); err != nil {
			wLeft.Release()
			wRight.Release()
			return indexSep{}, 0, 0, err
		}
	} else {
		leftID = leafID
		wLeft = wLeaf
		if oldNext != 0 {
			wNext, err = rw.WritePage(ctx, oldNext)
			if err != nil {
				wLeft.Release()
				return indexSep{}, 0, 0, wrapPageErr(err)
			}
			hasNext = true
			nh, err = readSlottedHeader(
				wNext.Kind(), wNext.Flags(), wNext.TypeHeader(), payloadLen, oldNext, rw.TotalPages(),
			)
			if err != nil || wNext.Kind() != page.KindIndexLeaf || nh.auxID1 != leafID {
				wNext.Release()
				wLeft.Release()
				if err == nil {
					err = ErrCorruptTree
				}
				return indexSep{}, 0, 0, err
			}
			if _, err := validateIndexLeafFull(wNext.Payload(), nh); err != nil {
				wNext.Release()
				wLeft.Release()
				return indexSep{}, 0, 0, err
			}
		}
		wr, err := rw.AllocPage(ctx, page.KindIndexLeaf)
		if err != nil {
			if hasNext {
				wNext.Release()
			}
			wLeft.Release()
			return indexSep{}, 0, 0, err
		}
		rightID = wr.ID()
		wRight = wr
	}

	if err := initSlottedLeafPage(wRight, page.KindIndexLeaf, leftID, oldNext); err != nil {
		wLeft.Release()
		wRight.Release()
		if hasNext {
			wNext.Release()
		}
		return indexSep{}, 0, 0, err
	}

	if err := writeIndexLeafCellsFromSources(
		wLeft, oldPrev, rightID, src, hdr, nil, slottedHeader{}, refs[:bestSplit], key, rowKey, flags, inc,
	); err != nil {
		wLeft.Release()
		wRight.Release()
		if hasNext {
			wNext.Release()
		}
		return indexSep{}, 0, 0, err
	}
	if err := writeIndexLeafCellsFromSources(
		wRight, leftID, oldNext, src, hdr, nil, slottedHeader{}, refs[bestSplit:], key, rowKey, flags, inc,
	); err != nil {
		wLeft.Release()
		wRight.Release()
		if hasNext {
			wNext.Release()
		}
		return indexSep{}, 0, 0, err
	}

	if hasNext {
		nh.auxID1 = rightID
		writeSlottedHeader(wNext.TypeHeader(), nh)
		wNext.Release()
	}

	wLeft.Release()
	wRight.Release()
	return promoted, leftID, rightID, nil
}

func buildExpandedIndexInterior(
	pl []byte,
	hdr slottedHeader,
	pageID, rootID page.ID,
	totalPages uint32,
	replace bool,
	childIdx int,
	inLeftChild page.ID,
	inSep indexSep,
	inRightChild page.ID,
	seps []indexSep,
	children []page.ID,
) (int, error) {
	n := int(hdr.cellCount)
	if replace {
		if childIdx < 0 || childIdx >= n || n > len(seps) || n+1 > len(children) {
			return 0, ErrCorruptTree
		}
		for i := range n {
			lc, sk, srk, _, err := readIndexInteriorCellAt(pl, hdr, i, pageID, rootID, totalPages)
			if err != nil {
				return 0, err
			}
			children[i] = lc
			if i == childIdx {
				seps[i] = inSep
			} else {
				seps[i] = indexSep{key: sk, rowKey: srk}
			}
		}
		children[n] = hdr.auxID1
		return n, nil
	}

	if n+1 > len(seps) || n+2 > len(children) || childIdx < 0 || childIdx > n {
		return 0, ErrCorruptTree
	}
	for i := range childIdx {
		lc, sk, srk, _, err := readIndexInteriorCellAt(pl, hdr, i, pageID, rootID, totalPages)
		if err != nil {
			return 0, err
		}
		children[i] = lc
		seps[i] = indexSep{key: sk, rowKey: srk}
	}
	children[childIdx] = inLeftChild
	seps[childIdx] = inSep
	children[childIdx+1] = inRightChild
	for i := childIdx; i < n; i++ {
		lc, sk, srk, _, err := readIndexInteriorCellAt(pl, hdr, i, pageID, rootID, totalPages)
		if err != nil {
			return 0, err
		}
		dst := i + 1
		seps[dst] = indexSep{key: sk, rowKey: srk}
		if i > childIdx {
			children[dst] = lc
		}
	}
	if childIdx < n {
		children[n+1] = hdr.auxID1
	}
	return n + 1, nil
}

func tryInsertIntoIndexInterior(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	pageID, rootID page.ID,
	childIdx int,
	leftChild page.ID,
	sep indexSep,
	rightChild page.ID,
) (bool, error) {
	w, err := rw.WritePage(ctx, pageID)
	if err != nil {
		return false, wrapPageErr(err)
	}
	defer w.Release()

	totalPages := rw.TotalPages()
	hdr, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, pageID, totalPages)
	if err != nil || w.Kind() != page.KindIndexInterior {
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	used, err := validateIndexInteriorFull(w.Payload(), hdr, pageID, rootID, totalPages)
	if err != nil {
		return false, err
	}

	need := slotSize + indexInteriorCellHeaderSize + len(sep.key)
	if used+need > payloadLen {
		return false, nil
	}

	var buf [page.PageSize]byte
	copy(buf[:payloadLen], w.Payload())
	var seps [maxIndexInteriorCellsPerPage + 2]indexSep
	var children [maxIndexInteriorCellsPerPage + 3]page.ID
	totalKeys, err := buildExpandedIndexInterior(
		buf[:payloadLen], hdr, pageID, rootID, totalPages, false,
		childIdx, leftChild, sep, rightChild, seps[:], children[:],
	)
	if err != nil {
		return false, err
	}
	if err := writeIndexInteriorCellsFromSlices(w, seps[:totalKeys], children[:totalKeys+1]); err != nil {
		return false, err
	}
	return true, nil
}

func splitIndexInteriorNode(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	pageID, rootID page.ID,
	isRoot bool,
	childIdx int,
	inLeftChild page.ID,
	inSep indexSep,
	inRightChild page.ID,
) (promoted indexSep, leftID, rightID page.ID, err error) {
	return splitOrReplaceIndexInteriorNode(
		ctx, rw, payloadLen, pageID, rootID, isRoot, false, childIdx, inLeftChild, inSep, inRightChild,
	)
}

func splitOrReplaceIndexInteriorNode(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	pageID, rootID page.ID,
	isRoot bool,
	replace bool,
	childIdx int,
	inLeftChild page.ID,
	inSep indexSep,
	inRightChild page.ID,
) (promoted indexSep, leftID, rightID page.ID, err error) {
	w, err := rw.WritePage(ctx, pageID)
	if err != nil {
		return indexSep{}, 0, 0, wrapPageErr(err)
	}
	totalPages := rw.TotalPages()
	hdr, err := readSlottedHeader(w.Kind(), w.Flags(), w.TypeHeader(), payloadLen, pageID, totalPages)
	if err != nil || w.Kind() != page.KindIndexInterior {
		w.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return indexSep{}, 0, 0, err
	}
	if _, err := validateIndexInteriorFull(w.Payload(), hdr, pageID, rootID, totalPages); err != nil {
		w.Release()
		return indexSep{}, 0, 0, err
	}

	var buf [page.PageSize]byte
	src := buf[:payloadLen]
	copy(src, w.Payload())

	var seps [maxIndexInteriorCellsPerPage + 2]indexSep
	var children [maxIndexInteriorCellsPerPage + 3]page.ID
	totalKeys, err := buildExpandedIndexInterior(
		src, hdr, pageID, rootID, totalPages, replace,
		childIdx, inLeftChild, inSep, inRightChild, seps[:], children[:],
	)
	if err != nil {
		w.Release()
		return indexSep{}, 0, 0, err
	}
	if totalKeys < 3 {
		w.Release()
		return indexSep{}, 0, 0, ErrCorruptTree
	}

	totalBytes := 0
	for i := range totalKeys {
		totalBytes += slotSize + indexInteriorCellHeaderSize + len(seps[i].key)
	}
	bestMid := 1
	bestMax := totalBytes
	leftBytes := 0
	for i := 1; i <= totalKeys-2; i++ {
		leftBytes += slotSize + indexInteriorCellHeaderSize + len(seps[i-1].key)
		promBytes := slotSize + indexInteriorCellHeaderSize + len(seps[i].key)
		rightBytes := totalBytes - leftBytes - promBytes
		if leftBytes <= payloadLen && rightBytes <= payloadLen {
			m := max(leftBytes, rightBytes)
			if m < bestMax {
				bestMax = m
				bestMid = i
			}
		}
	}
	promoted = indexSep{key: slices.Clone(seps[bestMid].key), rowKey: seps[bestMid].rowKey}

	var wLeft, wRight pager.WritablePage
	if isRoot {
		w.Release()
		wl, err := rw.AllocPage(ctx, page.KindIndexInterior)
		if err != nil {
			return indexSep{}, 0, 0, err
		}
		leftID = wl.ID()
		wLeft = wl
		wr, err := rw.AllocPage(ctx, page.KindIndexInterior)
		if err != nil {
			wLeft.Release()
			return indexSep{}, 0, 0, err
		}
		rightID = wr.ID()
		wRight = wr
		if err := initSlottedInteriorPage(wLeft, page.KindIndexInterior, children[bestMid]); err != nil {
			wLeft.Release()
			wRight.Release()
			return indexSep{}, 0, 0, err
		}
	} else {
		leftID = pageID
		wLeft = w
		wr, err := rw.AllocPage(ctx, page.KindIndexInterior)
		if err != nil {
			wLeft.Release()
			return indexSep{}, 0, 0, err
		}
		rightID = wr.ID()
		wRight = wr
	}

	if err := initSlottedInteriorPage(wRight, page.KindIndexInterior, children[totalKeys]); err != nil {
		wLeft.Release()
		wRight.Release()
		return indexSep{}, 0, 0, err
	}
	if err := writeIndexInteriorCellsFromSlices(wLeft, seps[:bestMid], children[:bestMid+1]); err != nil {
		wLeft.Release()
		wRight.Release()
		return indexSep{}, 0, 0, err
	}
	if err := writeIndexInteriorCellsFromSlices(
		wRight,
		seps[bestMid+1:totalKeys],
		children[bestMid+1:totalKeys+1],
	); err != nil {
		wLeft.Release()
		wRight.Release()
		return indexSep{}, 0, 0, err
	}

	wLeft.Release()
	wRight.Release()
	return promoted, leftID, rightID, nil
}

// LookupUnique resolves a non-NULL key in a unique index.
func (idx Index) LookupUnique(
	ctx context.Context,
	r pager.PageReader,
	key []byte,
) (rowKey int64, include []byte, found bool, err error) {
	if !idx.Unique {
		return 0, nil, false, ErrInvalidArgument
	}
	payloadLen, err := validateRootReader(ctx, r, idx.Root)
	if err != nil {
		return 0, nil, false, err
	}
	maxValBytes, err := resolveMaxValueBytes(idx.MaxValueBytes)
	if err != nil {
		return 0, nil, false, err
	}
	if err := validateIndexKey(key); err != nil {
		return 0, nil, false, err
	}

	view, leafID, hdr, _, err := descendIndexToLeaf(ctx, r, idx.Root, payloadLen, key, math.MinInt64, nil)
	if err != nil {
		return 0, nil, false, err
	}
	if _, err := ensureIndexLeafVerified(view, hdr); err != nil {
		view.Release()
		return 0, nil, false, err
	}
	slotIdx, _, err := searchIndexLeaf(view.Payload(), hdr, key, math.MinInt64)
	if err != nil {
		view.Release()
		return 0, nil, false, err
	}

	totalPages := r.TotalPages()
	currView := view
	currID := leafID
	currHdr := hdr
	currIdx := slotIdx

	for {
		if currIdx < int(currHdr.cellCount) {
			k, rk, flags, incData, _, err := readIndexLeafCellAt(currView.Payload(), currHdr, currIdx)
			if err != nil {
				currView.Release()
				return 0, nil, false, err
			}
			cmpKey := bytes.Compare(k, key)
			if cmpKey > 0 {
				currView.Release()
				return 0, nil, false, nil
			}
			if cmpKey == 0 && flags&indexFlagHasNull == 0 {
				if flags&indexFlagOverflow == 0 {
					out := make([]byte, len(incData))
					copy(out, incData)
					currView.Release()
					return rk, out, true, nil
				}
				ptr, err := record.DecodeToastPointer(incData)
				currView.Release()
				if err != nil {
					return 0, nil, false, err
				}
				out, err := record.ReadToast(ctx, r, ptr, maxValBytes)
				if err != nil {
					return 0, nil, false, err
				}
				return rk, out, true, nil
			}
			currIdx++
			continue
		}

		nextID := currHdr.auxID2
		var prevLastKey []byte
		var prevLastRK int64
		if currHdr.cellCount > 0 {
			lk, lrk, _, _, _, err := readIndexLeafCellAt(currView.Payload(), currHdr, int(currHdr.cellCount)-1)
			if err != nil {
				currView.Release()
				return 0, nil, false, err
			}
			prevLastKey = append([]byte(nil), lk...)
			prevLastRK = lrk
		}
		currView.Release()
		if nextID == 0 {
			return 0, nil, false, nil
		}
		nv, err := r.ReadPage(ctx, nextID)
		if err != nil {
			return 0, nil, false, wrapPageErr(err)
		}
		nh, err := readSlottedHeader(nv.Kind(), nv.Flags(), nv.TypeHeader(), payloadLen, nextID, totalPages)
		if err != nil || nv.Kind() != page.KindIndexLeaf || nh.cellCount == 0 || nh.auxID1 != currID {
			nv.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return 0, nil, false, err
		}
		if _, err := ensureIndexLeafVerified(nv, nh); err != nil {
			nv.Release()
			return 0, nil, false, err
		}
		fk, frk, _, _, _, err := readIndexLeafCellAt(nv.Payload(), nh, 0)
		if err != nil || (prevLastKey != nil && compareIndexEntry(fk, frk, prevLastKey, prevLastRK) <= 0) {
			nv.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return 0, nil, false, err
		}
		currView = nv
		currID = nextID
		currHdr = nh
		currIdx = 0
	}
}

// Drop frees every page in the index B+Tree, including interior nodes, leaves, INCLUDE overflow chains, and Root.
func (idx Index) Drop(ctx context.Context, rw pager.PageReadWriter) error {
	payloadLen, err := validateRootReader(ctx, rw, idx.Root)
	if err != nil {
		return err
	}
	return pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, func() error {
		return dropBTree(ctx, rw, idx.Root, payloadLen, true)
	})
}

// CountCells returns the exact number of entries stored in idx by summing
// slotted leaf cell counts across the sibling leaf chain without decoding keys.
func (idx Index) CountCells(ctx context.Context, r pager.PageReader) (int64, error) {
	return countTreeCells(ctx, r, idx.Root, true)
}
