package btree

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

const (
	slotSize           = 2
	leafCellHeaderSize = 11 // 8 B int64 key + 1 B flags + 2 B payloadLen
	interiorCellSize   = 12 // 4 B leftChild + 8 B int64 sepKey

	indexLeafCellHeaderSize     = 13 // 2 B keyLen + 8 B rowKey + 1 B cellFlags + 2 B includeLen
	indexInteriorCellHeaderSize = 14 // 4 B leftChild + 2 B keyLen + 8 B sepRowKey

	cellFlagInline   uint8 = 0
	cellFlagOverflow uint8 = 1

	indexFlagOverflow uint8 = 1 << 0
	indexFlagHasNull  uint8 = 1 << 1
	indexFlagMask     uint8 = indexFlagOverflow | indexFlagHasNull

	maxLeafCellsPerPage     = (page.PageSize - page.EnvelopeSize) / (slotSize + leafCellHeaderSize)
	maxInteriorCellsPerPage = (page.PageSize - page.EnvelopeSize) / (slotSize + interiorCellSize)

	// Fanout >= 4 at MinUsableSize = 7,936 B (PayloadLen = 7,904 B):
	// Max index interior cell + slot = 2 + 14 + 1,900 = 1,916 B -> floor(7,904 / 1,916) = 4 separators (5 children >= 4).
	// Max index leaf cell + slot = 2 + 13 + 1,900 + 20 = 1,935 B -> floor(7,904 / 1,935) = 4 cells.
	maxIndexLeafCellsPerPage     = (page.PageSize - page.EnvelopeSize) / (slotSize + indexLeafCellHeaderSize)
	maxIndexInteriorCellsPerPage = (page.PageSize - page.EnvelopeSize) / (slotSize + indexInteriorCellHeaderSize)

	tableLeafVerifyTag     uint32 = 1
	tableInteriorVerifyTag uint32 = 2
	indexLeafVerifyTag     uint32 = 3
	indexInteriorVerifyTag uint32 = 4
)

func leafUsedBytes(payloadLen int, hdr slottedHeader) int {
	return int(hdr.cellCount)*slotSize + payloadLen - int(hdr.contentStart) - int(hdr.fragFree)
}

func ensureTableLeafVerified(v pager.PageView, hdr slottedHeader) (int, error) {
	if used, ok := v.Verified(tableLeafVerifyTag); ok {
		return int(used), nil
	}
	used, err := validateLeafFull(v.Payload(), hdr)
	if err != nil {
		return 0, err
	}
	v.MarkVerified(tableLeafVerifyTag, uint32(used))
	return used, nil
}

func ensureTableLeafVerifiedWrite(w pager.WritablePage, hdr slottedHeader) error {
	if _, ok := w.Verified(tableLeafVerifyTag); ok {
		return nil
	}
	_, err := validateLeafFull(w.Payload(), hdr)
	return err
}

func ensureTableInteriorVerified(
	v pager.PageView,
	hdr slottedHeader,
	selfID, rootID page.ID,
	totalPages uint32,
) error {
	if storedRoot, ok := v.Verified(tableInteriorVerifyTag); ok && page.ID(storedRoot) == rootID {
		return nil
	}
	if err := validateInteriorFull(v.Payload(), hdr, selfID, rootID, totalPages); err != nil {
		return err
	}
	v.MarkVerified(tableInteriorVerifyTag, uint32(rootID))
	return nil
}

func ensureIndexLeafVerified(v pager.PageView, hdr slottedHeader) (int, error) {
	if used, ok := v.Verified(indexLeafVerifyTag); ok {
		return int(used), nil
	}
	used, err := validateIndexLeafFull(v.Payload(), hdr)
	if err != nil {
		return 0, err
	}
	v.MarkVerified(indexLeafVerifyTag, uint32(used))
	return used, nil
}

func ensureIndexLeafVerifiedWrite(w pager.WritablePage, hdr slottedHeader) error {
	if _, ok := w.Verified(indexLeafVerifyTag); ok {
		return nil
	}
	_, err := validateIndexLeafFull(w.Payload(), hdr)
	return err
}

func ensureIndexInteriorVerified(
	v pager.PageView,
	hdr slottedHeader,
	selfID, rootID page.ID,
	totalPages uint32,
) error {
	if storedRoot, ok := v.Verified(indexInteriorVerifyTag); ok && page.ID(storedRoot) == rootID {
		return nil
	}
	if _, err := validateIndexInteriorFull(v.Payload(), hdr, selfID, rootID, totalPages); err != nil {
		return err
	}
	v.MarkVerified(indexInteriorVerifyTag, uint32(rootID))
	return nil
}

type slottedHeader struct {
	cellCount    uint16
	contentStart uint16
	fragFree     uint16
	auxID1       page.ID // PrevLeaf (leaf) or RightChild (interior)
	auxID2       page.ID // NextLeaf (leaf) or 0 (interior)
}

func validateUsableSize(usableSize int) (int, error) {
	if usableSize != page.PageSize &&
		(usableSize < record.MinUsableSize || usableSize > page.PageSize-page.MinEncryptedReserve) {
		return 0, fmt.Errorf("%w: invalid usable size %d", ErrInvalidArgument, usableSize)
	}
	return usableSize - page.EnvelopeSize, nil
}

func minFillBytes(payloadLen int) int {
	return (payloadLen * 2) / 5
}

func eagerMergeTriggerBytes(payloadLen int) int {
	return payloadLen / 2
}

func eagerMergeTargetBytes(payloadLen int) int {
	return (payloadLen * 85) / 100
}

func validChildPageID(id, selfID, rootID page.ID, totalPages uint32) bool {
	return id >= 1 && uint32(id) < totalPages && id != selfID && id != rootID
}

func readSlottedHeader(
	kind page.Kind,
	flags uint8,
	th []byte,
	payloadLen int,
	selfID page.ID,
	totalPages uint32,
) (slottedHeader, error) {
	if flags != 0 || len(th) != page.TypeHeaderSize {
		return slottedHeader{}, ErrCorruptTree
	}
	cellCount := binary.LittleEndian.Uint16(th[0:2])
	contentStart := binary.LittleEndian.Uint16(th[2:4])
	fragFree := binary.LittleEndian.Uint16(th[4:6])
	reserved := binary.LittleEndian.Uint16(th[6:8])
	if reserved != 0 {
		return slottedHeader{}, ErrCorruptTree
	}
	if int(contentStart) > payloadLen || int(cellCount)*slotSize > int(contentStart) {
		return slottedHeader{}, ErrCorruptTree
	}
	if int(fragFree) > payloadLen-int(contentStart) {
		return slottedHeader{}, ErrCorruptTree
	}

	aux1 := page.ID(binary.LittleEndian.Uint32(th[8:12]))
	aux2 := page.ID(binary.LittleEndian.Uint32(th[12:16]))

	switch kind {
	case page.KindTableLeaf, page.KindIndexLeaf:
		minCell := slotSize + leafCellHeaderSize
		if kind == page.KindIndexLeaf {
			minCell = slotSize + indexLeafCellHeaderSize
		}
		if int(cellCount) > payloadLen/minCell {
			return slottedHeader{}, ErrCorruptTree
		}
		if aux1 != 0 && (uint32(aux1) >= totalPages || aux1 == selfID) {
			return slottedHeader{}, ErrCorruptTree
		}
		if aux2 != 0 && (uint32(aux2) >= totalPages || aux2 == selfID) {
			return slottedHeader{}, ErrCorruptTree
		}
		if aux1 != 0 && aux1 == aux2 {
			return slottedHeader{}, ErrCorruptTree
		}
	case page.KindTableInterior, page.KindIndexInterior:
		minCell := slotSize + interiorCellSize
		if kind == page.KindIndexInterior {
			minCell = slotSize + indexInteriorCellHeaderSize
		}
		if int(cellCount) > payloadLen/minCell {
			return slottedHeader{}, ErrCorruptTree
		}
		if aux2 != 0 {
			return slottedHeader{}, ErrCorruptTree
		}
		if aux1 == page.SuperblockPageID || uint32(aux1) >= totalPages || aux1 == selfID {
			return slottedHeader{}, ErrCorruptTree
		}
	default:
		return slottedHeader{}, ErrCorruptTree
	}

	return slottedHeader{
		cellCount:    cellCount,
		contentStart: contentStart,
		fragFree:     fragFree,
		auxID1:       aux1,
		auxID2:       aux2,
	}, nil
}

func writeSlottedHeader(th []byte, hdr slottedHeader) {
	binary.LittleEndian.PutUint16(th[0:2], hdr.cellCount)
	binary.LittleEndian.PutUint16(th[2:4], hdr.contentStart)
	binary.LittleEndian.PutUint16(th[4:6], hdr.fragFree)
	binary.LittleEndian.PutUint16(th[6:8], 0)
	binary.LittleEndian.PutUint32(th[8:12], uint32(hdr.auxID1))
	binary.LittleEndian.PutUint32(th[12:16], uint32(hdr.auxID2))
}

func initSlottedLeafPage(w pager.WritablePage, kind page.Kind, prev, next page.ID) error {
	if err := w.SetKind(kind); err != nil {
		return err
	}
	w.SetFlags(0)
	pl := w.Payload()
	clear(pl)
	writeSlottedHeader(w.TypeHeader(), slottedHeader{
		cellCount:    0,
		contentStart: uint16(len(pl)),
		fragFree:     0,
		auxID1:       prev,
		auxID2:       next,
	})
	return nil
}

func initSlottedInteriorPage(w pager.WritablePage, kind page.Kind, rightChild page.ID) error {
	if err := w.SetKind(kind); err != nil {
		return err
	}
	w.SetFlags(0)
	pl := w.Payload()
	clear(pl)
	writeSlottedHeader(w.TypeHeader(), slottedHeader{
		cellCount:    0,
		contentStart: uint16(len(pl)),
		fragFree:     0,
		auxID1:       rightChild,
		auxID2:       0,
	})
	return nil
}

func initLeafPage(w pager.WritablePage, prev, next page.ID) error {
	return initSlottedLeafPage(w, page.KindTableLeaf, prev, next)
}

func initInteriorPage(w pager.WritablePage, rightChild page.ID) error {
	return initSlottedInteriorPage(w, page.KindTableInterior, rightChild)
}

func readLeafCellAt(
	pl []byte,
	hdr slottedHeader,
	idx int,
) (key int64, flags uint8, data []byte, cellSize int, err error) {
	if idx < 0 || idx >= int(hdr.cellCount) {
		return 0, 0, nil, 0, ErrCorruptTree
	}
	off := int(binary.LittleEndian.Uint16(pl[idx*slotSize : idx*slotSize+slotSize]))
	if off < int(hdr.contentStart) || off+leafCellHeaderSize > len(pl) {
		return 0, 0, nil, 0, ErrCorruptTree
	}
	key = int64(binary.LittleEndian.Uint64(pl[off : off+8]))
	flags = pl[off+8]
	dataLen := int(binary.LittleEndian.Uint16(pl[off+9 : off+11]))
	if off+leafCellHeaderSize+dataLen > len(pl) {
		return 0, 0, nil, 0, ErrCorruptTree
	}
	switch flags {
	case cellFlagInline:
		if dataLen > MaxInlineCellSize {
			return 0, 0, nil, 0, ErrCorruptTree
		}
	case cellFlagOverflow:
		if dataLen != record.ToastPointerSize {
			return 0, 0, nil, 0, ErrCorruptTree
		}
	default:
		return 0, 0, nil, 0, ErrCorruptTree
	}
	return key, flags, pl[off+leafCellHeaderSize : off+leafCellHeaderSize+dataLen], leafCellHeaderSize + dataLen, nil
}

func writeLeafCellAt(dst []byte, key int64, flags uint8, data []byte) {
	binary.LittleEndian.PutUint64(dst[0:8], uint64(key))
	dst[8] = flags
	binary.LittleEndian.PutUint16(dst[9:11], uint16(len(data)))
	copy(dst[11:], data)
}

func readInteriorCellAt(
	pl []byte,
	hdr slottedHeader,
	idx int,
	selfID, rootID page.ID,
	totalPages uint32,
) (leftChild page.ID, sepKey int64, err error) {
	if idx < 0 || idx >= int(hdr.cellCount) {
		return 0, 0, ErrCorruptTree
	}
	off := int(binary.LittleEndian.Uint16(pl[idx*slotSize : idx*slotSize+slotSize]))
	if off < int(hdr.contentStart) || off+interiorCellSize > len(pl) {
		return 0, 0, ErrCorruptTree
	}
	leftChild = page.ID(binary.LittleEndian.Uint32(pl[off : off+4]))
	if !validChildPageID(leftChild, selfID, rootID, totalPages) {
		return 0, 0, ErrCorruptTree
	}
	sepKey = int64(binary.LittleEndian.Uint64(pl[off+4 : off+12]))
	return leftChild, sepKey, nil
}

func writeInteriorCellAt(dst []byte, leftChild page.ID, sepKey int64) {
	binary.LittleEndian.PutUint32(dst[0:4], uint32(leftChild))
	binary.LittleEndian.PutUint64(dst[4:12], uint64(sepKey))
}

type cellSpan struct {
	start uint16
	end   uint16
}

func checkDisjointSpans(spans []cellSpan, contentStart uint16) error {
	if len(spans) == 0 {
		return nil
	}
	alreadyAsc := true
	alreadyDesc := true
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			alreadyAsc = false
		}
		if spans[i-1].start < spans[i].end {
			alreadyDesc = false
		}
	}
	if alreadyAsc && spans[0].start >= contentStart {
		return nil
	}
	if alreadyDesc && spans[len(spans)-1].start >= contentStart {
		return nil
	}
	slices.SortFunc(spans, func(a, b cellSpan) int {
		if a.start != b.start {
			return cmp.Compare(a.start, b.start)
		}
		return cmp.Compare(a.end, b.end)
	})
	if spans[0].start < contentStart {
		return ErrCorruptTree
	}
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return ErrCorruptTree
		}
	}
	return nil
}

func validateLeafFull(pl []byte, hdr slottedHeader) (usedBytes int, err error) {
	n := int(hdr.cellCount)
	if n > maxLeafCellsPerPage {
		return 0, ErrCorruptTree
	}
	var prevKey int64
	contentSum := 0
	var spans [maxLeafCellsPerPage]cellSpan
	for i := range n {
		k, _, _, sz, err := readLeafCellAt(pl, hdr, i)
		if err != nil {
			return 0, err
		}
		if i > 0 && k <= prevKey {
			return 0, ErrCorruptTree
		}
		off := binary.LittleEndian.Uint16(pl[i*slotSize : i*slotSize+slotSize])
		spans[i] = cellSpan{start: off, end: off + uint16(sz)}
		prevKey = k
		contentSum += sz
	}
	if err := checkDisjointSpans(spans[:n], hdr.contentStart); err != nil {
		return 0, err
	}
	if int(hdr.contentStart)+contentSum+int(hdr.fragFree) != len(pl) {
		return 0, ErrCorruptTree
	}
	return n*slotSize + contentSum, nil
}

func validateInteriorFull(
	pl []byte,
	hdr slottedHeader,
	selfID, rootID page.ID,
	totalPages uint32,
) error {
	n := int(hdr.cellCount)
	if n > maxInteriorCellsPerPage {
		return ErrCorruptTree
	}
	if !validChildPageID(hdr.auxID1, selfID, rootID, totalPages) {
		return ErrCorruptTree
	}
	var prevKey int64
	var spans [maxInteriorCellsPerPage]cellSpan
	var childIDs [maxInteriorCellsPerPage + 1]page.ID
	for i := range n {
		lc, k, err := readInteriorCellAt(pl, hdr, i, selfID, rootID, totalPages)
		if err != nil {
			return err
		}
		if i > 0 && k <= prevKey {
			return ErrCorruptTree
		}
		off := binary.LittleEndian.Uint16(pl[i*slotSize : i*slotSize+slotSize])
		spans[i] = cellSpan{start: off, end: off + interiorCellSize}
		childIDs[i] = lc
		prevKey = k
	}
	childIDs[n] = hdr.auxID1
	slices.Sort(childIDs[:n+1])
	for i := 1; i <= n; i++ {
		if childIDs[i] == childIDs[i-1] {
			return ErrCorruptTree
		}
	}
	if err := checkDisjointSpans(spans[:n], hdr.contentStart); err != nil {
		return err
	}
	if int(hdr.contentStart)+n*interiorCellSize+int(hdr.fragFree) != len(pl) {
		return ErrCorruptTree
	}
	return nil
}

func searchLeaf(pl []byte, hdr slottedHeader, target int64) (idx int, found bool, err error) {
	n := int(hdr.cellCount)
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		k, _, _, _, err := readLeafCellAt(pl, hdr, mid)
		if err != nil {
			return 0, false, err
		}
		if k < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < n {
		k, _, _, _, err := readLeafCellAt(pl, hdr, lo)
		if err != nil {
			return 0, false, err
		}
		if k == target {
			return lo, true, nil
		}
	}
	return lo, false, nil
}

func searchInterior(
	v pager.PageView,
	hdr slottedHeader,
	target int64,
	selfID, rootID page.ID,
	totalPages uint32,
) (childIdx int, childID page.ID, err error) {
	if err := ensureTableInteriorVerified(v, hdr, selfID, rootID, totalPages); err != nil {
		return 0, 0, err
	}
	pl := v.Payload()
	n := int(hdr.cellCount)
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		_, sep, _ := readInteriorCellAt(pl, hdr, mid, selfID, rootID, totalPages)
		if target < sep {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo < n {
		cid, _, _ := readInteriorCellAt(pl, hdr, lo, selfID, rootID, totalPages)
		return lo, cid, nil
	}
	return n, hdr.auxID1, nil
}

func compactLeaf(pl []byte, hdr *slottedHeader) error {
	var tmp [page.PageSize]byte
	copy(tmp[:len(pl)], pl)
	src := tmp[:len(pl)]

	n := int(hdr.cellCount)
	writePos := len(pl)
	clear(pl)

	for i := range n {
		key, flags, data, sz, err := readLeafCellAt(src, *hdr, i)
		if err != nil {
			return err
		}
		writePos -= sz
		if writePos < n*slotSize {
			return ErrCorruptTree
		}
		writeLeafCellAt(pl[writePos:writePos+sz], key, flags, data)
		binary.LittleEndian.PutUint16(pl[i*slotSize:i*slotSize+2], uint16(writePos))
	}
	hdr.contentStart = uint16(writePos)
	hdr.fragFree = 0
	return nil
}

func leafInsertInPlace(
	w pager.WritablePage,
	hdr slottedHeader,
	idx int,
	key int64,
	flags uint8,
	data []byte,
) (bool, error) {
	pl := w.Payload()
	cellSize := leafCellHeaderSize + len(data)
	need := cellSize + slotSize
	totalFree := int(hdr.contentStart) - int(hdr.cellCount)*slotSize + int(hdr.fragFree)
	if need > totalFree {
		return false, nil
	}
	if int(hdr.contentStart)-int(hdr.cellCount)*slotSize < need {
		if err := compactLeaf(pl, &hdr); err != nil {
			return false, err
		}
	}
	n := int(hdr.cellCount)
	newContentStart := int(hdr.contentStart) - cellSize
	writeLeafCellAt(pl[newContentStart:newContentStart+cellSize], key, flags, data)
	copy(pl[(idx+1)*slotSize:(n+1)*slotSize], pl[idx*slotSize:n*slotSize])
	binary.LittleEndian.PutUint16(pl[idx*slotSize:idx*slotSize+2], uint16(newContentStart))
	hdr.cellCount++
	hdr.contentStart = uint16(newContentStart)
	writeSlottedHeader(w.TypeHeader(), hdr)
	w.MarkVerified(tableLeafVerifyTag, uint32(leafUsedBytes(len(pl), hdr)))
	return true, nil
}

func leafReplaceInPlace(
	w pager.WritablePage,
	hdr slottedHeader,
	idx int,
	key int64,
	flags uint8,
	data []byte,
) (bool, error) {
	pl := w.Payload()
	_, _, _, oldSize, err := readLeafCellAt(pl, hdr, idx)
	if err != nil {
		return false, err
	}
	newSize := leafCellHeaderSize + len(data)
	if newSize <= oldSize {
		off := int(binary.LittleEndian.Uint16(pl[idx*slotSize : idx*slotSize+2]))
		writeLeafCellAt(pl[off:off+newSize], key, flags, data)
		clear(pl[off+newSize : off+oldSize])
		hdr.fragFree += uint16(oldSize - newSize)
		writeSlottedHeader(w.TypeHeader(), hdr)
		w.MarkVerified(tableLeafVerifyTag, uint32(leafUsedBytes(len(pl), hdr)))
		return true, nil
	}

	extra := newSize - oldSize
	totalFree := int(hdr.contentStart) - int(hdr.cellCount)*slotSize + int(hdr.fragFree)
	if extra > totalFree {
		return false, nil
	}

	// Compact while replacing slot idx using stack scratch.
	var tmp [page.PageSize]byte
	copy(tmp[:len(pl)], pl)
	src := tmp[:len(pl)]

	n := int(hdr.cellCount)
	writePos := len(pl)
	clear(pl)

	for i := range n {
		var (
			ck     int64
			cflags uint8
			cdata  []byte
			csz    int
		)
		if i == idx {
			ck, cflags, cdata, csz = key, flags, data, newSize
		} else {
			ck, cflags, cdata, csz, err = readLeafCellAt(src, hdr, i)
			if err != nil {
				return false, err
			}
		}
		writePos -= csz
		if writePos < n*slotSize {
			return false, ErrCorruptTree
		}
		writeLeafCellAt(pl[writePos:writePos+csz], ck, cflags, cdata)
		binary.LittleEndian.PutUint16(pl[i*slotSize:i*slotSize+2], uint16(writePos))
	}
	hdr.contentStart = uint16(writePos)
	hdr.fragFree = 0
	writeSlottedHeader(w.TypeHeader(), hdr)
	w.MarkVerified(tableLeafVerifyTag, uint32(leafUsedBytes(len(pl), hdr)))
	return true, nil
}

func leafDeleteAt(w pager.WritablePage, hdr slottedHeader, idx int) (slottedHeader, error) {
	pl := w.Payload()
	_, _, _, oldSize, err := readLeafCellAt(pl, hdr, idx)
	if err != nil {
		return hdr, err
	}
	n := int(hdr.cellCount)
	oldOff := int(binary.LittleEndian.Uint16(pl[idx*slotSize : idx*slotSize+2]))
	clear(pl[oldOff : oldOff+oldSize])
	copy(pl[idx*slotSize:(n-1)*slotSize], pl[(idx+1)*slotSize:n*slotSize])
	clear(pl[(n-1)*slotSize : n*slotSize])

	hdr.cellCount--
	if hdr.cellCount == 0 {
		hdr.contentStart = uint16(len(pl))
		hdr.fragFree = 0
	} else {
		hdr.fragFree += uint16(oldSize)
	}
	writeSlottedHeader(w.TypeHeader(), hdr)
	w.MarkVerified(tableLeafVerifyTag, uint32(leafUsedBytes(len(pl), hdr)))
	return hdr, nil
}

type leafCellSrc struct {
	isNew bool
	idx   int16
	size  uint16
}

func writeLeafCellsFromSources(
	dst pager.WritablePage,
	prev, next page.ID,
	srcA []byte,
	hdrA slottedHeader,
	srcB []byte,
	hdrB slottedHeader,
	refs []leafCellSrc,
	newKey int64,
	newFlags uint8,
	newData []byte,
) error {
	pl := dst.Payload()
	clear(pl)
	n := len(refs)
	writePos := len(pl)
	for i, ref := range refs {
		var (
			k     int64
			flags uint8
			data  []byte
			sz    int
		)
		if ref.isNew {
			k, flags, data, sz = newKey, newFlags, newData, leafCellHeaderSize+len(newData)
		} else {
			src := srcA
			hdr := hdrA
			slotIdx := int(ref.idx)
			if slotIdx < 0 {
				src = srcB
				hdr = hdrB
				slotIdx = -slotIdx - 1
			}
			var err error
			k, flags, data, sz, err = readLeafCellAt(src, hdr, slotIdx)
			if err != nil {
				return err
			}
		}
		writePos -= sz
		if writePos < n*slotSize {
			return ErrCorruptTree
		}
		writeLeafCellAt(pl[writePos:writePos+sz], k, flags, data)
		binary.LittleEndian.PutUint16(pl[i*slotSize:i*slotSize+2], uint16(writePos))
	}
	writeSlottedHeader(dst.TypeHeader(), slottedHeader{
		cellCount:    uint16(n),
		contentStart: uint16(writePos),
		fragFree:     0,
		auxID1:       prev,
		auxID2:       next,
	})
	return nil
}

func writeInteriorCellsFromSlices(
	dst pager.WritablePage,
	keys []int64,
	children []page.ID,
) error {
	if len(children) != len(keys)+1 {
		return ErrCorruptTree
	}
	pl := dst.Payload()
	n := len(keys)
	if n*(slotSize+interiorCellSize) > len(pl) {
		return ErrCorruptTree
	}
	clear(pl)
	writePos := len(pl)
	for i := range n {
		writePos -= interiorCellSize
		writeInteriorCellAt(pl[writePos:writePos+interiorCellSize], children[i], keys[i])
		binary.LittleEndian.PutUint16(pl[i*slotSize:i*slotSize+2], uint16(writePos))
	}
	writeSlottedHeader(dst.TypeHeader(), slottedHeader{
		cellCount:    uint16(n),
		contentStart: uint16(writePos),
		fragFree:     0,
		auxID1:       children[n],
		auxID2:       0,
	})
	return nil
}

func compareIndexEntry(aKey []byte, aRowKey int64, bKey []byte, bRowKey int64) int {
	if c := bytes.Compare(aKey, bKey); c != 0 {
		return c
	}
	return cmp.Compare(aRowKey, bRowKey)
}

func readIndexLeafCellAt(
	pl []byte,
	hdr slottedHeader,
	idx int,
) (key []byte, rowKey int64, flags uint8, inc []byte, cellSize int, err error) {
	if idx < 0 || idx >= int(hdr.cellCount) {
		return nil, 0, 0, nil, 0, ErrCorruptTree
	}
	off := int(binary.LittleEndian.Uint16(pl[idx*slotSize : idx*slotSize+slotSize]))
	if off < int(hdr.contentStart) || off+indexLeafCellHeaderSize > len(pl) {
		return nil, 0, 0, nil, 0, ErrCorruptTree
	}
	keyLen := int(binary.LittleEndian.Uint16(pl[off : off+2]))
	if keyLen > record.MaxIndexKeyBytes {
		return nil, 0, 0, nil, 0, ErrCorruptTree
	}
	rowKey = int64(binary.LittleEndian.Uint64(pl[off+2 : off+10]))
	flags = pl[off+10]
	if flags&^indexFlagMask != 0 {
		return nil, 0, 0, nil, 0, ErrCorruptTree
	}
	incLen := int(binary.LittleEndian.Uint16(pl[off+11 : off+13]))
	total := indexLeafCellHeaderSize + keyLen + incLen
	if off+total > len(pl) {
		return nil, 0, 0, nil, 0, ErrCorruptTree
	}
	if flags&indexFlagOverflow != 0 {
		if incLen != record.ToastPointerSize {
			return nil, 0, 0, nil, 0, ErrCorruptTree
		}
	} else if incLen > 0 && total > MaxInlineCellSize {
		return nil, 0, 0, nil, 0, ErrCorruptTree
	}
	keyStart := off + indexLeafCellHeaderSize
	incStart := keyStart + keyLen
	return pl[keyStart:incStart], rowKey, flags, pl[incStart : incStart+incLen], total, nil
}

func writeIndexLeafCellAt(dst, key []byte, rowKey int64, flags uint8, inc []byte) {
	binary.LittleEndian.PutUint16(dst[0:2], uint16(len(key)))
	binary.LittleEndian.PutUint64(dst[2:10], uint64(rowKey))
	dst[10] = flags
	binary.LittleEndian.PutUint16(dst[11:13], uint16(len(inc)))
	copy(dst[13:], key)
	copy(dst[13+len(key):], inc)
}

func readIndexInteriorCellAt(
	pl []byte,
	hdr slottedHeader,
	idx int,
	selfID, rootID page.ID,
	totalPages uint32,
) (leftChild page.ID, sepKey []byte, sepRowKey int64, cellSize int, err error) {
	if idx < 0 || idx >= int(hdr.cellCount) {
		return 0, nil, 0, 0, ErrCorruptTree
	}
	off := int(binary.LittleEndian.Uint16(pl[idx*slotSize : idx*slotSize+slotSize]))
	if off < int(hdr.contentStart) || off+indexInteriorCellHeaderSize > len(pl) {
		return 0, nil, 0, 0, ErrCorruptTree
	}
	leftChild = page.ID(binary.LittleEndian.Uint32(pl[off : off+4]))
	if !validChildPageID(leftChild, selfID, rootID, totalPages) {
		return 0, nil, 0, 0, ErrCorruptTree
	}
	keyLen := int(binary.LittleEndian.Uint16(pl[off+4 : off+6]))
	if keyLen > record.MaxIndexKeyBytes {
		return 0, nil, 0, 0, ErrCorruptTree
	}
	sepRowKey = int64(binary.LittleEndian.Uint64(pl[off+6 : off+14]))
	total := indexInteriorCellHeaderSize + keyLen
	if off+total > len(pl) {
		return 0, nil, 0, 0, ErrCorruptTree
	}
	return leftChild, pl[off+indexInteriorCellHeaderSize : off+total], sepRowKey, total, nil
}

func writeIndexInteriorCellAt(dst []byte, leftChild page.ID, sepKey []byte, sepRowKey int64) {
	binary.LittleEndian.PutUint32(dst[0:4], uint32(leftChild))
	binary.LittleEndian.PutUint16(dst[4:6], uint16(len(sepKey)))
	binary.LittleEndian.PutUint64(dst[6:14], uint64(sepRowKey))
	copy(dst[14:], sepKey)
}

func validateIndexLeafFull(pl []byte, hdr slottedHeader) (usedBytes int, err error) {
	n := int(hdr.cellCount)
	if n > maxIndexLeafCellsPerPage {
		return 0, ErrCorruptTree
	}
	var prevKey []byte
	var prevRowKey int64
	contentSum := 0
	var spans [maxIndexLeafCellsPerPage]cellSpan
	for i := range n {
		k, rk, _, _, sz, err := readIndexLeafCellAt(pl, hdr, i)
		if err != nil {
			return 0, err
		}
		if i > 0 && compareIndexEntry(k, rk, prevKey, prevRowKey) <= 0 {
			return 0, ErrCorruptTree
		}
		off := binary.LittleEndian.Uint16(pl[i*slotSize : i*slotSize+slotSize])
		spans[i] = cellSpan{start: off, end: off + uint16(sz)}
		prevKey = k
		prevRowKey = rk
		contentSum += sz
	}
	if err := checkDisjointSpans(spans[:n], hdr.contentStart); err != nil {
		return 0, err
	}
	if int(hdr.contentStart)+contentSum+int(hdr.fragFree) != len(pl) {
		return 0, ErrCorruptTree
	}
	return n*slotSize + contentSum, nil
}

func validateIndexInteriorFull(
	pl []byte,
	hdr slottedHeader,
	selfID, rootID page.ID,
	totalPages uint32,
) (usedBytes int, err error) {
	n := int(hdr.cellCount)
	if n > maxIndexInteriorCellsPerPage {
		return 0, ErrCorruptTree
	}
	if !validChildPageID(hdr.auxID1, selfID, rootID, totalPages) {
		return 0, ErrCorruptTree
	}
	var prevKey []byte
	var prevRowKey int64
	contentSum := 0
	var spans [maxIndexInteriorCellsPerPage]cellSpan
	var childIDs [maxIndexInteriorCellsPerPage + 1]page.ID
	for i := range n {
		lc, k, rk, sz, err := readIndexInteriorCellAt(pl, hdr, i, selfID, rootID, totalPages)
		if err != nil {
			return 0, err
		}
		if i > 0 && compareIndexEntry(k, rk, prevKey, prevRowKey) <= 0 {
			return 0, ErrCorruptTree
		}
		off := binary.LittleEndian.Uint16(pl[i*slotSize : i*slotSize+slotSize])
		spans[i] = cellSpan{start: off, end: off + uint16(sz)}
		childIDs[i] = lc
		prevKey = k
		prevRowKey = rk
		contentSum += sz
	}
	childIDs[n] = hdr.auxID1
	slices.Sort(childIDs[:n+1])
	for i := 1; i <= n; i++ {
		if childIDs[i] == childIDs[i-1] {
			return 0, ErrCorruptTree
		}
	}
	if err := checkDisjointSpans(spans[:n], hdr.contentStart); err != nil {
		return 0, err
	}
	if int(hdr.contentStart)+contentSum+int(hdr.fragFree) != len(pl) {
		return 0, ErrCorruptTree
	}
	return n*slotSize + contentSum, nil
}

func searchIndexLeaf(
	pl []byte,
	hdr slottedHeader,
	targetKey []byte,
	targetRowKey int64,
) (idx int, found bool, err error) {
	n := int(hdr.cellCount)
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		k, rk, _, _, _, err := readIndexLeafCellAt(pl, hdr, mid)
		if err != nil {
			return 0, false, err
		}
		if compareIndexEntry(k, rk, targetKey, targetRowKey) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < n {
		k, rk, _, _, _, err := readIndexLeafCellAt(pl, hdr, lo)
		if err != nil {
			return 0, false, err
		}
		if compareIndexEntry(k, rk, targetKey, targetRowKey) == 0 {
			return lo, true, nil
		}
	}
	return lo, false, nil
}

func searchIndexInterior(
	v pager.PageView,
	hdr slottedHeader,
	targetKey []byte,
	targetRowKey int64,
	selfID, rootID page.ID,
	totalPages uint32,
) (childIdx int, childID page.ID, err error) {
	if err := ensureIndexInteriorVerified(v, hdr, selfID, rootID, totalPages); err != nil {
		return 0, 0, err
	}
	pl := v.Payload()
	n := int(hdr.cellCount)
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		_, sk, srk, _, _ := readIndexInteriorCellAt(pl, hdr, mid, selfID, rootID, totalPages)
		if compareIndexEntry(targetKey, targetRowKey, sk, srk) < 0 {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo < n {
		cid, _, _, _, _ := readIndexInteriorCellAt(pl, hdr, lo, selfID, rootID, totalPages)
		return lo, cid, nil
	}
	return n, hdr.auxID1, nil
}

func compactIndexLeaf(pl []byte, hdr *slottedHeader) error {
	var tmp [page.PageSize]byte
	copy(tmp[:len(pl)], pl)
	src := tmp[:len(pl)]

	n := int(hdr.cellCount)
	writePos := len(pl)
	clear(pl)

	for i := range n {
		key, rk, flags, inc, sz, err := readIndexLeafCellAt(src, *hdr, i)
		if err != nil {
			return err
		}
		writePos -= sz
		if writePos < n*slotSize {
			return ErrCorruptTree
		}
		writeIndexLeafCellAt(pl[writePos:writePos+sz], key, rk, flags, inc)
		binary.LittleEndian.PutUint16(pl[i*slotSize:i*slotSize+2], uint16(writePos))
	}
	hdr.contentStart = uint16(writePos)
	hdr.fragFree = 0
	return nil
}

func indexLeafInsertInPlace(
	w pager.WritablePage,
	hdr slottedHeader,
	idx int,
	key []byte,
	rowKey int64,
	flags uint8,
	inc []byte,
) (bool, error) {
	pl := w.Payload()
	cellSize := indexLeafCellHeaderSize + len(key) + len(inc)
	need := cellSize + slotSize
	totalFree := int(hdr.contentStart) - int(hdr.cellCount)*slotSize + int(hdr.fragFree)
	if need > totalFree {
		return false, nil
	}
	if int(hdr.contentStart)-int(hdr.cellCount)*slotSize < need {
		if err := compactIndexLeaf(pl, &hdr); err != nil {
			return false, err
		}
	}
	n := int(hdr.cellCount)
	newContentStart := int(hdr.contentStart) - cellSize
	writeIndexLeafCellAt(pl[newContentStart:newContentStart+cellSize], key, rowKey, flags, inc)
	copy(pl[(idx+1)*slotSize:(n+1)*slotSize], pl[idx*slotSize:n*slotSize])
	binary.LittleEndian.PutUint16(pl[idx*slotSize:idx*slotSize+2], uint16(newContentStart))
	hdr.cellCount++
	hdr.contentStart = uint16(newContentStart)
	writeSlottedHeader(w.TypeHeader(), hdr)
	w.MarkVerified(indexLeafVerifyTag, uint32(leafUsedBytes(len(pl), hdr)))
	return true, nil
}

func indexLeafDeleteAt(w pager.WritablePage, hdr slottedHeader, idx int) (slottedHeader, error) {
	pl := w.Payload()
	_, _, _, _, oldSize, err := readIndexLeafCellAt(pl, hdr, idx)
	if err != nil {
		return hdr, err
	}
	n := int(hdr.cellCount)
	oldOff := int(binary.LittleEndian.Uint16(pl[idx*slotSize : idx*slotSize+2]))
	clear(pl[oldOff : oldOff+oldSize])
	copy(pl[idx*slotSize:(n-1)*slotSize], pl[(idx+1)*slotSize:n*slotSize])
	clear(pl[(n-1)*slotSize : n*slotSize])

	hdr.cellCount--
	if hdr.cellCount == 0 {
		hdr.contentStart = uint16(len(pl))
		hdr.fragFree = 0
	} else {
		hdr.fragFree += uint16(oldSize)
	}
	writeSlottedHeader(w.TypeHeader(), hdr)
	w.MarkVerified(indexLeafVerifyTag, uint32(leafUsedBytes(len(pl), hdr)))
	return hdr, nil
}

func writeIndexLeafCellsFromSources(
	dst pager.WritablePage,
	prev, next page.ID,
	srcA []byte,
	hdrA slottedHeader,
	srcB []byte,
	hdrB slottedHeader,
	refs []leafCellSrc,
	newKey []byte,
	newRowKey int64,
	newFlags uint8,
	newInc []byte,
) error {
	pl := dst.Payload()
	clear(pl)
	n := len(refs)
	writePos := len(pl)
	for i, ref := range refs {
		var (
			k     []byte
			rk    int64
			flags uint8
			inc   []byte
			sz    int
		)
		if ref.isNew {
			k, rk, flags, inc = newKey, newRowKey, newFlags, newInc
			sz = indexLeafCellHeaderSize + len(newKey) + len(newInc)
		} else {
			src := srcA
			hdr := hdrA
			slotIdx := int(ref.idx)
			if slotIdx < 0 {
				src = srcB
				hdr = hdrB
				slotIdx = -slotIdx - 1
			}
			var err error
			k, rk, flags, inc, sz, err = readIndexLeafCellAt(src, hdr, slotIdx)
			if err != nil {
				return err
			}
		}
		writePos -= sz
		if writePos < n*slotSize {
			return ErrCorruptTree
		}
		writeIndexLeafCellAt(pl[writePos:writePos+sz], k, rk, flags, inc)
		binary.LittleEndian.PutUint16(pl[i*slotSize:i*slotSize+2], uint16(writePos))
	}
	writeSlottedHeader(dst.TypeHeader(), slottedHeader{
		cellCount:    uint16(n),
		contentStart: uint16(writePos),
		fragFree:     0,
		auxID1:       prev,
		auxID2:       next,
	})
	return nil
}

type indexSep struct {
	key    []byte
	rowKey int64
}

func writeIndexInteriorCellsFromSlices(
	dst pager.WritablePage,
	seps []indexSep,
	children []page.ID,
) error {
	if len(children) != len(seps)+1 {
		return ErrCorruptTree
	}
	pl := dst.Payload()
	n := len(seps)
	writePos := len(pl)
	for _, s := range seps {
		writePos -= indexInteriorCellHeaderSize + len(s.key)
	}
	if writePos < n*slotSize {
		return ErrCorruptTree
	}
	clear(pl)
	writePos = len(pl)
	for i, s := range seps {
		sz := indexInteriorCellHeaderSize + len(s.key)
		writePos -= sz
		writeIndexInteriorCellAt(pl[writePos:writePos+sz], children[i], s.key, s.rowKey)
		binary.LittleEndian.PutUint16(pl[i*slotSize:i*slotSize+2], uint16(writePos))
	}
	writeSlottedHeader(dst.TypeHeader(), slottedHeader{
		cellCount:    uint16(n),
		contentStart: uint16(writePos),
		fragFree:     0,
		auxID1:       children[n],
		auxID2:       0,
	})
	return nil
}
