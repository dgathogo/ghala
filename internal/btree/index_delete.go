package btree

import (
	"context"
	"encoding/binary"
	"slices"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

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

	_, parentSepKey, parentSepRK, _, err := readIndexInteriorCellAt(
		wParent.Payload(), pHdr, sepIdx, wParent.ID(), rootID, totalPages,
	)
	if err != nil {
		return false, 0, indexSep{}, false, err
	}

	var bufL, bufR [page.PageSize]byte
	srcL := bufL[:payloadLen]
	srcR := bufR[:payloadLen]
	copy(srcL, wLeft.Payload())
	copy(srcR, wRight.Payload())

	nL := int(lHdr.cellCount)
	nR := int(rHdr.cellCount)
	if nL > 0 {
		lk, lrk, _, _, _, err := readIndexLeafCellAt(srcL, lHdr, nL-1)
		if err != nil {
			return false, 0, indexSep{}, false, err
		}
		if compareIndexEntry(lk, lrk, parentSepKey, parentSepRK) >= 0 {
			return false, 0, indexSep{}, false, ErrCorruptTree
		}
	}
	if nR > 0 {
		fk, frk, _, _, _, err := readIndexLeafCellAt(srcR, rHdr, 0)
		if err != nil {
			return false, 0, indexSep{}, false, err
		}
		if compareIndexEntry(fk, frk, parentSepKey, parentSepRK) < 0 {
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
			if rHdr.auxID2 == leftID || rHdr.auxID2 == rightID ||
				rHdr.auxID2 == lHdr.auxID1 || rHdr.auxID2 == wParent.ID() ||
				rHdr.auxID2 == rootID {
				return false, 0, indexSep{}, false, ErrCorruptTree
			}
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
			if err != nil || wNext.Kind() != page.KindIndexLeaf ||
				nh.auxID1 != rightID || nh.auxID2 == leftID {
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
