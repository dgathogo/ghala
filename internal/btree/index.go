package btree

import (
	"bytes"
	"context"
	"encoding/binary"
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

// Delete removes (key, rowKey) from idx, freeing any INCLUDE overflow chain and rebalancing.
func (idx Index) Delete(
	ctx context.Context,
	rw pager.PageReadWriter,
	key []byte,
	_ bool,
	rowKey int64,
) (bool, error) {
	payloadLen, err := validateRootReader(ctx, rw, idx.Root)
	if err != nil {
		return false, err
	}
	if err := validateIndexKey(key); err != nil {
		return false, err
	}

	var path [MaxTreeDepth]pathEntry
	view, leafID, hdr, depth, err := descendIndexToLeaf(ctx, rw, idx.Root, payloadLen, key, rowKey, &path)
	if err != nil {
		return false, err
	}

	usedBefore, err := ensureIndexLeafVerified(view, hdr)
	if err != nil {
		view.Release()
		return false, err
	}

	slotIdx, found, err := searchIndexLeaf(view.Payload(), hdr, key, rowKey)
	if err != nil || !found {
		view.Release()
		return false, err
	}

	_, _, oldFlags, oldInc, oldCellSize, err := readIndexLeafCellAt(view.Payload(), hdr, slotIdx)
	if err != nil {
		view.Release()
		return false, err
	}
	var oldPtr record.ToastPointer
	hasOldToast := false
	if oldFlags&indexFlagOverflow != 0 {
		oldPtr, err = record.DecodeToastPointer(oldInc)
		if err != nil {
			view.Release()
			return false, err
		}
		hasOldToast = true
	}
	view.Release()

	usedAfter := usedBefore - (slotSize + oldCellSize)
	mustRebalance := leafID != idx.Root && (hdr.cellCount <= 1 || usedAfter < minFillBytes(payloadLen))
	eagerMerge, eagerPreferLeft := false, false
	if !mustRebalance && leafID != idx.Root && usedAfter < eagerMergeTriggerBytes(payloadLen) {
		eagerMerge, eagerPreferLeft, err = idx.canEagerMergeLeaf(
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
		if err != nil || wLeaf.Kind() != page.KindIndexLeaf {
			wLeaf.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if err := ensureIndexLeafVerifiedWrite(wLeaf, hdr); err != nil {
			wLeaf.Release()
			return err
		}
		hdr, err = indexLeafDeleteAt(wLeaf, hdr, slotIdx)
		used := leafUsedBytes(len(wLeaf.Payload()), hdr)
		wLeaf.Release()
		if err != nil {
			return err
		}

		if leafID != idx.Root {
			if hdr.cellCount == 0 || used < minFillBytes(payloadLen) {
				if err := idx.rebalanceAfterDelete(
					ctx, rw, payloadLen, path[:depth-1], leafID, false, false,
				); err != nil {
					return err
				}
			} else if eagerMerge && used < eagerMergeTriggerBytes(payloadLen) {
				if err := idx.rebalanceAfterDelete(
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
		if err := pager.WithInternalSavepoint(ctx, rw, internalSavepointPrefix, applyDelete); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := applyDelete(); err != nil {
		return false, err
	}
	return true, nil
}

func (idx Index) canEagerMergeLeaf(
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
	if err != nil || vParent.Kind() != page.KindIndexInterior {
		vParent.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, false, err
	}
	if err := ensureIndexInteriorVerified(vParent, pHdr, parentID, idx.Root, totalPages); err != nil {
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
			rightSibID, _, _, _, err = readIndexInteriorCellAt(
				vParent.Payload(), pHdr, childIdx+1, parentID, idx.Root, totalPages,
			)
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
		leftSibID, _, _, _, err := readIndexInteriorCellAt(
			vParent.Payload(), pHdr, childIdx-1, parentID, idx.Root, totalPages,
		)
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
		if err != nil || vSib.Kind() != page.KindIndexLeaf {
			vSib.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, false, err
		}
		sibUsed, err := ensureIndexLeafVerified(vSib, sHdr)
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

func (idx Index) rebalanceAfterDelete(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	ancestors []pathEntry,
	curID page.ID,
	mergeOnly, preferLeft bool,
) error {
	minFill := minFillBytes(payloadLen)
	totalPages := rw.TotalPages()

	for i, step := range slices.Backward(ancestors) {
		parentID := step.pageID
		childIdx := step.childIdx

		wParent, err := rw.WritePage(ctx, parentID)
		if err != nil {
			return wrapPageErr(err)
		}
		pHdr, err := readSlottedHeader(
			wParent.Kind(), wParent.Flags(), wParent.TypeHeader(), payloadLen, parentID, totalPages,
		)
		if err != nil || wParent.Kind() != page.KindIndexInterior {
			wParent.Release()
			if err == nil {
				err = ErrCorruptTree
			}
			return err
		}
		if _, err := validateIndexInteriorFull(wParent.Payload(), pHdr, parentID, idx.Root, totalPages); err != nil {
			wParent.Release()
			return err
		}
		if pHdr.cellCount == 0 {
			wParent.Release()
			return ErrCorruptTree
		}

		curIsLeft := childIdx < int(pHdr.cellCount) && (!preferLeft || childIdx == 0)
		var sibID page.ID
		var sepIdx int
		if curIsLeft {
			sepIdx = childIdx
			if childIdx+1 < int(pHdr.cellCount) {
				sibID, _, _, _, err = readIndexInteriorCellAt(
					wParent.Payload(),
					pHdr,
					childIdx+1,
					parentID,
					idx.Root,
					totalPages,
				)
				if err != nil {
					wParent.Release()
					return err
				}
			} else {
				sibID = pHdr.auxID1
			}
		} else {
			sepIdx = childIdx - 1
			sibID, _, _, _, err = readIndexInteriorCellAt(
				wParent.Payload(),
				pHdr,
				sepIdx,
				parentID,
				idx.Root,
				totalPages,
			)
			if err != nil {
				wParent.Release()
				return err
			}
		}

		leftID, rightID := sibID, curID
		if curIsLeft {
			leftID, rightID = curID, sibID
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
		if leftKind != wRight.Kind() || (leftKind != page.KindIndexLeaf && leftKind != page.KindIndexInterior) {
			wRight.Release()
			wLeft.Release()
			wParent.Release()
			return ErrCorruptTree
		}

		var (
			merged    bool
			freedPage page.ID
			newSep    indexSep
			hasNewSep bool
		)
		if leftKind == page.KindIndexLeaf {
			merged, freedPage, newSep, hasNewSep, err = rebalanceIndexLeaves(
				ctx, rw, payloadLen, idx.Root, wParent, pHdr, sepIdx, wLeft, wRight, mergeOnly,
			)
		} else {
			merged, freedPage, newSep, hasNewSep, err = rebalanceIndexInteriors(
				payloadLen, idx.Root, totalPages, wParent, pHdr, sepIdx, wLeft, wRight,
			)
		}
		mergeOnly = false
		preferLeft = false
		wRight.Release()
		wLeft.Release()
		if err != nil {
			wParent.Release()
			return err
		}

		if !merged {
			if !hasNewSep {
				wParent.Release()
				return nil
			}
			replacedInPlace, err := replaceIndexInteriorSeparatorInPlace(
				wParent, pHdr, idx.Root, sepIdx, newSep, totalPages,
			)
			wParent.Release()
			if err != nil {
				return err
			}
			if replacedInPlace {
				return nil
			}
			// Longer separator overflowed wParent: split wParent and propagate upward.
			isRoot := i == 0
			if isRoot && len(ancestors) >= MaxTreeDepth-1 {
				return ErrDepthExceeded
			}
			promSep, pLeft, pRight, err := splitOrReplaceIndexInteriorNode(
				ctx, rw, payloadLen, parentID, idx.Root, isRoot, true, sepIdx, 0, newSep, 0,
			)
			if err != nil {
				return err
			}
			if isRoot {
				return writeSingleSepIndexRoot(ctx, rw, idx.Root, pLeft, promSep, pRight)
			}
			return propagateIndexInteriorSplit(ctx, rw, payloadLen, idx.Root, ancestors[:i], pLeft, promSep, pRight)
		}

		pHdr, err = readSlottedHeader(
			wParent.Kind(), wParent.Flags(), wParent.TypeHeader(), payloadLen, parentID, totalPages,
		)
		if err != nil {
			wParent.Release()
			return err
		}

		if parentID == idx.Root {
			if pHdr.cellCount == 0 {
				onlyChild := pHdr.auxID1
				return collapseSingleChildRoot(ctx, rw, wParent, freedPage, onlyChild)
			}
			wParent.Release()
			return rw.FreePage(ctx, freedPage)
		}

		parentUsed, err := validateIndexInteriorFull(wParent.Payload(), pHdr, parentID, idx.Root, totalPages)
		wParent.Release()
		if err != nil {
			return err
		}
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

func rebalanceIndexLeaves(
	ctx context.Context,
	rw pager.PageReadWriter,
	payloadLen int,
	rootID page.ID,
	wParent pager.WritablePage,
	pHdr slottedHeader,
	sepIdx int,
	wLeft, wRight pager.WritablePage,
	mergeOnly bool,
) (merged bool, freedPage page.ID, newSep indexSep, hasNewSep bool, err error) {
	totalPages := rw.TotalPages()
	leftID, rightID := wLeft.ID(), wRight.ID()

	lHdr, err := readSlottedHeader(
		page.KindIndexLeaf,
		wLeft.Flags(),
		wLeft.TypeHeader(),
		payloadLen,
		leftID,
		totalPages,
	)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	rHdr, err := readSlottedHeader(
		page.KindIndexLeaf,
		wRight.Flags(),
		wRight.TypeHeader(),
		payloadLen,
		rightID,
		totalPages,
	)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	lUsed, err := validateIndexLeafFull(wLeft.Payload(), lHdr)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	rUsed, err := validateIndexLeafFull(wRight.Payload(), rHdr)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	if lHdr.auxID2 != rightID || rHdr.auxID1 != leftID {
		return false, 0, indexSep{}, false, ErrCorruptTree
	}

	var bufL, bufR [page.PageSize]byte
	srcL := bufL[:payloadLen]
	srcR := bufR[:payloadLen]
	copy(srcL, wLeft.Payload())
	copy(srcR, wRight.Payload())

	nL := int(lHdr.cellCount)
	nR := int(rHdr.cellCount)
	if nL > 0 && nR > 0 {
		lk, lrk, _, _, _, err := readIndexLeafCellAt(srcL, lHdr, nL-1)
		if err != nil {
			return false, 0, indexSep{}, false, err
		}
		fk, frk, _, _, _, err := readIndexLeafCellAt(srcR, rHdr, 0)
		if err != nil {
			return false, 0, indexSep{}, false, err
		}
		if compareIndexEntry(lk, lrk, fk, frk) >= 0 {
			return false, 0, indexSep{}, false, ErrCorruptTree
		}
	}

	var refsBuf [maxIndexLeafCellsPerPage*2 + 2]leafCellSrc
	nTotal := 0
	for i := range nL {
		_, _, _, _, sz, _ := readIndexLeafCellAt(srcL, lHdr, i)
		refsBuf[nTotal] = leafCellSrc{idx: int16(i), size: uint16(sz)}
		nTotal++
	}
	for i := range nR {
		_, _, _, _, sz, _ := readIndexLeafCellAt(srcR, rHdr, i)
		refsBuf[nTotal] = leafCellSrc{idx: int16(-i - 1), size: uint16(sz)}
		nTotal++
	}
	refs := refsBuf[:nTotal]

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
				return false, 0, indexSep{}, false, wrapPageErr(err)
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
			if err != nil || wNext.Kind() != page.KindIndexLeaf || nh.auxID1 != rightID {
				wNext.Release()
				if err == nil {
					err = ErrCorruptTree
				}
				return false, 0, indexSep{}, false, err
			}
			if _, err := validateIndexLeafFull(wNext.Payload(), nh); err != nil {
				wNext.Release()
				return false, 0, indexSep{}, false, err
			}
		}

		if err := writeIndexLeafCellsFromSources(
			wLeft, lHdr.auxID1, rHdr.auxID2, srcL, lHdr, srcR, rHdr, refs, nil, 0, 0, nil,
		); err != nil {
			if hasNext {
				wNext.Release()
			}
			return false, 0, indexSep{}, false, err
		}
		if hasNext {
			nh.auxID1 = leftID
			writeSlottedHeader(wNext.TypeHeader(), nh)
			wNext.Release()
		}
		if err := removeIndexInteriorSeparator(wParent, pHdr, rootID, sepIdx, leftID, totalPages); err != nil {
			return false, 0, indexSep{}, false, err
		}
		return true, rightID, indexSep{}, false, nil
	}

	if mergeOnly {
		return false, 0, indexSep{}, false, nil
	}
	if rHdr.auxID2 == 0 && nR > 0 && lUsed >= minFillBytes(payloadLen) {
		return false, 0, indexSep{}, false, nil
	}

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
		return false, 0, indexSep{}, false, ErrCorruptTree
	}

	if err := writeIndexLeafCellsFromSources(
		wLeft, lHdr.auxID1, rightID, srcL, lHdr, srcR, rHdr, refs[:bestSplit], nil, 0, 0, nil,
	); err != nil {
		return false, 0, indexSep{}, false, err
	}
	if err := writeIndexLeafCellsFromSources(
		wRight, leftID, rHdr.auxID2, srcL, lHdr, srcR, rHdr, refs[bestSplit:], nil, 0, 0, nil,
	); err != nil {
		return false, 0, indexSep{}, false, err
	}

	newRHdr, _ := readSlottedHeader(page.KindIndexLeaf, 0, wRight.TypeHeader(), payloadLen, rightID, totalPages)
	fk, frk, _, _, _, err := readIndexLeafCellAt(wRight.Payload(), newRHdr, 0)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	return false, 0, indexSep{key: slices.Clone(fk), rowKey: frk}, true, nil
}

func rebalanceIndexInteriors(
	payloadLen int,
	rootID page.ID,
	totalPages uint32,
	wParent pager.WritablePage,
	pHdr slottedHeader,
	sepIdx int,
	wLeft, wRight pager.WritablePage,
) (merged bool, freedPage page.ID, newSep indexSep, hasNewSep bool, err error) {
	leftID, rightID := wLeft.ID(), wRight.ID()
	parentID := wParent.ID()

	lHdr, err := readSlottedHeader(
		page.KindIndexInterior,
		wLeft.Flags(),
		wLeft.TypeHeader(),
		payloadLen,
		leftID,
		totalPages,
	)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	rHdr, err := readSlottedHeader(
		page.KindIndexInterior,
		wRight.Flags(),
		wRight.TypeHeader(),
		payloadLen,
		rightID,
		totalPages,
	)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	if _, err := validateIndexInteriorFull(wLeft.Payload(), lHdr, leftID, rootID, totalPages); err != nil {
		return false, 0, indexSep{}, false, err
	}
	if _, err := validateIndexInteriorFull(wRight.Payload(), rHdr, rightID, rootID, totalPages); err != nil {
		return false, 0, indexSep{}, false, err
	}

	_, pKey, pRowKey, _, err := readIndexInteriorCellAt(wParent.Payload(), pHdr, sepIdx, parentID, rootID, totalPages)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}
	parentSep := indexSep{key: slices.Clone(pKey), rowKey: pRowKey}

	nL := int(lHdr.cellCount)
	nR := int(rHdr.cellCount)
	if nL > maxIndexInteriorCellsPerPage || nR > maxIndexInteriorCellsPerPage {
		return false, 0, indexSep{}, false, ErrCorruptTree
	}
	totalKeys := nL + 1 + nR
	if totalKeys > maxIndexInteriorCellsPerPage*2+2 {
		return false, 0, indexSep{}, false, ErrCorruptTree
	}

	var bufL, bufR [page.PageSize]byte
	copy(bufL[:payloadLen], wLeft.Payload())
	copy(bufR[:payloadLen], wRight.Payload())
	lPl := bufL[:payloadLen]
	rPl := bufR[:payloadLen]

	var sepsBuf [maxIndexInteriorCellsPerPage*2 + 2]indexSep
	var childrenBuf [maxIndexInteriorCellsPerPage*2 + 3]page.ID
	seps := sepsBuf[:totalKeys]
	children := childrenBuf[:totalKeys+1]

	for i := range nL {
		lc, sk, srk, _, err := readIndexInteriorCellAt(lPl, lHdr, i, leftID, rootID, totalPages)
		if err != nil {
			return false, 0, indexSep{}, false, err
		}
		if i == nL-1 && compareIndexEntry(sk, srk, parentSep.key, parentSep.rowKey) >= 0 {
			return false, 0, indexSep{}, false, ErrCorruptTree
		}
		children[i] = lc
		seps[i] = indexSep{key: sk, rowKey: srk}
	}
	children[nL] = lHdr.auxID1
	seps[nL] = parentSep

	for i := range nR {
		lc, sk, srk, _, err := readIndexInteriorCellAt(rPl, rHdr, i, rightID, rootID, totalPages)
		if err != nil {
			return false, 0, indexSep{}, false, err
		}
		if i == 0 && compareIndexEntry(parentSep.key, parentSep.rowKey, sk, srk) >= 0 {
			return false, 0, indexSep{}, false, ErrCorruptTree
		}
		children[nL+1+i] = lc
		seps[nL+1+i] = indexSep{key: sk, rowKey: srk}
	}
	children[totalKeys] = rHdr.auxID1

	totalBytes := 0
	for i := range totalKeys {
		totalBytes += slotSize + indexInteriorCellHeaderSize + len(seps[i].key)
	}
	if totalBytes <= payloadLen {
		if err := writeIndexInteriorCellsFromSlices(wLeft, seps[:totalKeys], children[:totalKeys+1]); err != nil {
			return false, 0, indexSep{}, false, err
		}
		if err := removeIndexInteriorSeparator(wParent, pHdr, rootID, sepIdx, leftID, totalPages); err != nil {
			return false, 0, indexSep{}, false, err
		}
		return true, rightID, indexSep{}, false, nil
	}

	bestMid := -1
	bestMax := totalBytes + 1
	leftBytes := 0
	var promSrc indexSep
	for i := 1; i <= totalKeys-2; i++ {
		leftBytes += slotSize + indexInteriorCellHeaderSize + len(seps[i-1].key)
		promBytes := slotSize + indexInteriorCellHeaderSize + len(seps[i].key)
		rightBytes := totalBytes - leftBytes - promBytes
		if leftBytes <= payloadLen && rightBytes <= payloadLen {
			m := max(leftBytes, rightBytes)
			if m < bestMax {
				bestMax = m
				bestMid = i
				promSrc = seps[i]
			}
		}
	}
	if bestMid < 1 || bestMid >= totalKeys-1 {
		return false, 0, indexSep{}, false, ErrCorruptTree
	}

	if err := writeIndexInteriorCellsFromSlices(wLeft, seps[:bestMid], children[:bestMid+1]); err != nil {
		return false, 0, indexSep{}, false, err
	}
	if err := writeIndexInteriorCellsFromSlices(
		wRight,
		seps[bestMid+1:totalKeys],
		children[bestMid+1:totalKeys+1],
	); err != nil {
		return false, 0, indexSep{}, false, err
	}
	prom := indexSep{key: slices.Clone(promSrc.key), rowKey: promSrc.rowKey}
	return false, 0, prom, true, nil
}

func replaceIndexInteriorSeparatorInPlace(
	wParent pager.WritablePage,
	pHdr slottedHeader,
	rootID page.ID,
	sepIdx int,
	newSep indexSep,
	totalPages uint32,
) (bool, error) {
	pl := wParent.Payload()
	parentID := wParent.ID()
	lc, _, _, oldSize, err := readIndexInteriorCellAt(pl, pHdr, sepIdx, parentID, rootID, totalPages)
	if err != nil {
		return false, err
	}
	newSize := indexInteriorCellHeaderSize + len(newSep.key)
	if newSize <= oldSize {
		off := int(binary.LittleEndian.Uint16(pl[sepIdx*slotSize : sepIdx*slotSize+2]))
		writeIndexInteriorCellAt(pl[off:off+newSize], lc, newSep.key, newSep.rowKey)
		clear(pl[off+newSize : off+oldSize])
		pHdr.fragFree += uint16(oldSize - newSize)
		writeSlottedHeader(wParent.TypeHeader(), pHdr)
		return true, nil
	}

	extra := newSize - oldSize
	totalFree := int(pHdr.contentStart) - int(pHdr.cellCount)*slotSize + int(pHdr.fragFree)
	if extra > totalFree {
		return false, nil
	}

	var buf [page.PageSize]byte
	copy(buf[:len(pl)], pl)
	var seps [maxIndexInteriorCellsPerPage + 1]indexSep
	var children [maxIndexInteriorCellsPerPage + 2]page.ID
	totalKeys, err := buildExpandedIndexInterior(
		buf[:len(pl)], pHdr, parentID, rootID, totalPages, true,
		sepIdx, 0, newSep, 0, seps[:], children[:],
	)
	if err != nil {
		return false, err
	}
	if err := writeIndexInteriorCellsFromSlices(wParent, seps[:totalKeys], children[:totalKeys+1]); err != nil {
		return false, err
	}
	return true, nil
}

func removeIndexInteriorSeparator(
	wParent pager.WritablePage,
	pHdr slottedHeader,
	rootID page.ID,
	sepIdx int,
	mergedLeftID page.ID,
	totalPages uint32,
) error {
	pl := wParent.Payload()
	var buf [page.PageSize]byte
	src := buf[:len(pl)]
	copy(src, pl)

	n := int(pHdr.cellCount)
	var seps [maxIndexInteriorCellsPerPage + 1]indexSep
	var children [maxIndexInteriorCellsPerPage + 2]page.ID

	outIdx := 0
	for i := range n {
		lc, sk, srk, _, err := readIndexInteriorCellAt(src, pHdr, i, wParent.ID(), rootID, totalPages)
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
		seps[outIdx] = indexSep{key: sk, rowKey: srk}
		outIdx++
	}
	if sepIdx+1 == n {
		children[outIdx] = mergedLeftID
	} else {
		children[outIdx] = pHdr.auxID1
	}

	return writeIndexInteriorCellsFromSlices(wParent, seps[:outIdx], children[:outIdx+1])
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

// OpenCursor opens a bidirectional cursor over idx.
func (idx Index) OpenCursor(ctx context.Context, r pager.PageReader) (*IndexCursor, error) {
	payloadLen, err := validateRootReader(ctx, r, idx.Root)
	if err != nil {
		return nil, err
	}
	maxValBytes, err := resolveMaxValueBytes(idx.MaxValueBytes)
	if err != nil {
		return nil, err
	}
	return &IndexCursor{
		index:       idx,
		r:           r,
		payloadLen:  payloadLen,
		maxValBytes: maxValBytes,
	}, nil
}

// IndexCursor provides bidirectional iteration over an Index B+Tree snapshot.
type IndexCursor struct {
	index       Index
	r           pager.PageReader
	payloadLen  int
	maxValBytes uint32

	hasPin    bool
	leafView  pager.PageView
	leafHdr   slottedHeader
	slotIdx   int
	curKey    []byte
	curRowKey int64
	curFlags  uint8
	valid     bool
	closed    bool
}

func (c *IndexCursor) releaseLeaf() {
	if c.hasPin {
		c.leafView.Release()
		c.hasPin = false
	}
	c.valid = false
}

func (c *IndexCursor) positionAtLeaf(view pager.PageView, hdr slottedHeader, idx int) (bool, error) {
	key, rk, flags, _, _, err := readIndexLeafCellAt(view.Payload(), hdr, idx)
	if err != nil {
		view.Release()
		return false, err
	}
	c.leafView = view
	c.hasPin = true
	c.leafHdr = hdr
	c.slotIdx = idx
	c.curKey = append(c.curKey[:0], key...)
	c.curRowKey = rk
	c.curFlags = flags
	c.valid = true
	return true, nil
}

func (c *IndexCursor) descendExtreme(ctx context.Context, leftmost bool) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	totalPages := c.r.TotalPages()
	currID := c.index.Root
	for d := 1; d <= MaxTreeDepth; d++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		v, err := c.r.ReadPage(ctx, currID)
		if err != nil {
			return false, wrapPageErr(err)
		}
		kind := v.Kind()
		if kind != page.KindIndexLeaf && kind != page.KindIndexInterior {
			v.Release()
			return false, ErrCorruptTree
		}
		hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), c.payloadLen, currID, totalPages)
		if err != nil {
			v.Release()
			return false, err
		}
		if kind == page.KindIndexLeaf {
			if _, err := ensureIndexLeafVerified(v, hdr); err != nil {
				v.Release()
				return false, err
			}
			if hdr.cellCount == 0 {
				v.Release()
				if currID == c.index.Root {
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
		if err := ensureIndexInteriorVerified(v, hdr, currID, c.index.Root, totalPages); err != nil {
			v.Release()
			return false, err
		}
		var nextID page.ID
		if leftmost && hdr.cellCount > 0 {
			nextID, _, _, _, err = readIndexInteriorCellAt(v.Payload(), hdr, 0, currID, c.index.Root, totalPages)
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

// First positions the cursor at the smallest (Key, RowKey) entry in the index.
func (c *IndexCursor) First(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, true)
}

// Last positions the cursor at the largest (Key, RowKey) entry in the index.
func (c *IndexCursor) Last(ctx context.Context) (bool, error) {
	return c.descendExtreme(ctx, false)
}

// Seek positions the cursor at the first entry with entry.Key >= key.
func (c *IndexCursor) Seek(ctx context.Context, key []byte) (bool, error) {
	return c.SeekLower(ctx, key, math.MinInt64)
}

// SeekLower positions the cursor at the first entry with (entry.Key, entry.RowKey) >= (key, rowKey).
func (c *IndexCursor) SeekLower(ctx context.Context, key []byte, rowKey int64) (bool, error) {
	if c == nil || c.closed {
		return false, ErrCursorClosed
	}
	if c.r == nil {
		return false, ErrInvalidArgument
	}
	c.releaseLeaf()

	view, leafID, hdr, _, err := descendIndexToLeaf(ctx, c.r, c.index.Root, c.payloadLen, key, rowKey, nil)
	if err != nil {
		return false, err
	}
	if _, err := ensureIndexLeafVerified(view, hdr); err != nil {
		view.Release()
		return false, err
	}
	if hdr.cellCount == 0 {
		view.Release()
		if leafID == c.index.Root {
			return false, nil
		}
		return false, ErrCorruptTree
	}

	idx, _, err := searchIndexLeaf(view.Payload(), hdr, key, rowKey)
	if err != nil {
		view.Release()
		return false, err
	}
	if idx < int(hdr.cellCount) {
		return c.positionAtLeaf(view, hdr, idx)
	}

	nextID := hdr.auxID2
	lk, lrk, _, _, _, err := readIndexLeafCellAt(view.Payload(), hdr, int(hdr.cellCount)-1)
	var lastKey []byte
	if err == nil {
		lastKey = append([]byte(nil), lk...)
	}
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
	if err != nil || nv.Kind() != page.KindIndexLeaf || nh.cellCount == 0 || nh.auxID1 != leafID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureIndexLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	fk, frk, _, _, _, err := readIndexLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || compareIndexEntry(fk, frk, lastKey, lrk) <= 0 || compareIndexEntry(fk, frk, key, rowKey) < 0 {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Next advances the cursor to the next entry in ascending (Key, RowKey) order.
func (c *IndexCursor) Next(ctx context.Context) (bool, error) {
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

	if c.slotIdx+1 < int(c.leafHdr.cellCount) {
		nextIdx := c.slotIdx + 1
		k, rk, flags, _, _, err := readIndexLeafCellAt(c.leafView.Payload(), c.leafHdr, nextIdx)
		if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) <= 0 {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = nextIdx
		c.curKey = append(c.curKey[:0], k...)
		c.curRowKey = rk
		c.curFlags = flags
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
	if err != nil || nv.Kind() != page.KindIndexLeaf || nh.cellCount == 0 || nh.auxID1 != currID {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureIndexLeafVerified(nv, nh); err != nil {
		nv.Release()
		return false, err
	}
	k, rk, _, _, _, err := readIndexLeafCellAt(nv.Payload(), nh, 0)
	if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) <= 0 {
		nv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(nv, nh, 0)
}

// Prev moves the cursor to the previous entry in descending (Key, RowKey) order.
func (c *IndexCursor) Prev(ctx context.Context) (bool, error) {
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

	if c.slotIdx > 0 {
		prevIdx := c.slotIdx - 1
		k, rk, flags, _, _, err := readIndexLeafCellAt(c.leafView.Payload(), c.leafHdr, prevIdx)
		if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) >= 0 {
			c.releaseLeaf()
			if err == nil {
				err = ErrCorruptTree
			}
			return false, err
		}
		c.slotIdx = prevIdx
		c.curKey = append(c.curKey[:0], k...)
		c.curRowKey = rk
		c.curFlags = flags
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
	if err != nil || pv.Kind() != page.KindIndexLeaf || ph.cellCount == 0 || ph.auxID2 != currID {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	if _, err := ensureIndexLeafVerified(pv, ph); err != nil {
		pv.Release()
		return false, err
	}
	lastIdx := int(ph.cellCount) - 1
	k, rk, _, _, _, err := readIndexLeafCellAt(pv.Payload(), ph, lastIdx)
	if err != nil || compareIndexEntry(k, rk, c.curKey, c.curRowKey) >= 0 {
		pv.Release()
		if err == nil {
			err = ErrCorruptTree
		}
		return false, err
	}
	return c.positionAtLeaf(pv, ph, lastIdx)
}

// Key returns an independent copy of the current key when Valid() is true.
func (c *IndexCursor) Key() []byte {
	if !c.Valid() {
		return nil
	}
	out := make([]byte, len(c.curKey))
	copy(out, c.curKey)
	return out
}

// RowKey returns the current clustered row key when Valid() is true.
func (c *IndexCursor) RowKey() int64 {
	if !c.Valid() {
		return 0
	}
	return c.curRowKey
}

// HasNull reports whether the current index entry had any NULL key column when Valid() is true.
func (c *IndexCursor) HasNull() bool {
	return c.Valid() && c.curFlags&indexFlagHasNull != 0
}

// Include returns the current covering INCLUDE payload when Valid() is true.
func (c *IndexCursor) Include(ctx context.Context) ([]byte, error) {
	if c == nil || c.closed {
		return nil, ErrCursorClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.valid {
		return nil, ErrInvalidArgument
	}
	_, _, flags, incData, _, err := readIndexLeafCellAt(c.leafView.Payload(), c.leafHdr, c.slotIdx)
	if err != nil {
		return nil, err
	}
	var toastFlag uint8
	if flags&indexFlagOverflow != 0 {
		toastFlag = cellFlagOverflow
	}
	return readCellPayload(ctx, c.r, toastFlag, incData, c.maxValBytes)
}

// Valid reports whether the cursor is positioned on an entry.
func (c *IndexCursor) Valid() bool {
	return c != nil && c.valid && !c.closed
}

// Close releases any held page pins idempotently.
func (c *IndexCursor) Close() error {
	if c == nil || c.closed {
		return nil
	}
	c.releaseLeaf()
	c.closed = true
	return nil
}

// CountCells returns the exact number of entries stored in idx by summing
// slotted leaf cell counts across the sibling leaf chain without decoding keys.
func (idx Index) CountCells(ctx context.Context, r pager.PageReader) (int64, error) {
	return countTreeCells(ctx, r, idx.Root, true)
}
