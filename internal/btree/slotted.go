package btree

import (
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

	cellFlagInline   uint8 = 0
	cellFlagOverflow uint8 = 1

	maxLeafCellsPerPage     = (page.PageSize - page.EnvelopeSize) / (slotSize + leafCellHeaderSize)
	maxInteriorCellsPerPage = (page.PageSize - page.EnvelopeSize) / (slotSize + interiorCellSize)
)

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
	case page.KindTableLeaf:
		if int(cellCount) > payloadLen/(slotSize+leafCellHeaderSize) {
			return slottedHeader{}, ErrCorruptTree
		}
		if aux1 != 0 && (uint32(aux1) >= totalPages || aux1 == selfID) {
			return slottedHeader{}, ErrCorruptTree
		}
		if aux2 != 0 && (uint32(aux2) >= totalPages || aux2 == selfID) {
			return slottedHeader{}, ErrCorruptTree
		}
	case page.KindTableInterior:
		if int(cellCount) > payloadLen/(slotSize+interiorCellSize) {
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

func initLeafPage(w pager.WritablePage, prev, next page.ID) error {
	if err := w.SetKind(page.KindTableLeaf); err != nil {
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

func initInteriorPage(w pager.WritablePage, rightChild page.ID) error {
	if err := w.SetKind(page.KindTableInterior); err != nil {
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
		if mid > 0 {
			pk, _, _, _, err := readLeafCellAt(pl, hdr, mid-1)
			if err != nil {
				return 0, false, err
			}
			if k <= pk {
				return 0, false, ErrCorruptTree
			}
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
	pl []byte,
	hdr slottedHeader,
	target int64,
	selfID, rootID page.ID,
	totalPages uint32,
) (childIdx int, childID page.ID, err error) {
	if err := validateInteriorFull(pl, hdr, selfID, rootID, totalPages); err != nil {
		return 0, 0, err
	}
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
