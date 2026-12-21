package btree

import (
	"context"
	"encoding/binary"
	"slices"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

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

	_, parentSep, err := readInteriorCellAt(wParent.Payload(), pHdr, sepIdx, wParent.ID(), rootID, totalPages)
	if err != nil {
		return false, 0, err
	}

	var bufL, bufR [page.PageSize]byte
	srcL := bufL[:payloadLen]
	srcR := bufR[:payloadLen]
	copy(srcL, wLeft.Payload())
	copy(srcR, wRight.Payload())

	nL := int(lHdr.cellCount)
	nR := int(rHdr.cellCount)
	if nL > 0 {
		lastLeftKey, _, _, _, err := readLeafCellAt(srcL, lHdr, nL-1)
		if err != nil {
			return false, 0, err
		}
		if lastLeftKey >= parentSep {
			return false, 0, ErrCorruptTree
		}
	}
	if nR > 0 {
		firstRightKey, _, _, _, err := readLeafCellAt(srcR, rHdr, 0)
		if err != nil {
			return false, 0, err
		}
		if firstRightKey < parentSep {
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
			if rHdr.auxID2 == leftID || rHdr.auxID2 == rightID ||
				rHdr.auxID2 == lHdr.auxID1 || rHdr.auxID2 == wParent.ID() ||
				rHdr.auxID2 == rootID {
				return false, 0, ErrCorruptTree
			}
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
			if err != nil || wNext.Kind() != page.KindTableLeaf ||
				nh.auxID1 != rightID || nh.auxID2 == leftID {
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
