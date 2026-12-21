package ftsindex

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"math"
	"slices"
	"unicode/utf8"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
)

const (
	manifestMagic    = "GFTM"
	segmentMagic     = "GFTS"
	formatVersion    = uint16(1)
	tokenizerWords   = uint8(1)
	tokenizerTrigram = uint8(2)

	manifestHeaderSize    = 40
	manifestSegmentSize   = 36
	segmentHeaderSize     = 88
	blockDirFixedSize     = 20
	fieldBlockBoundSize   = 8
	dictEntryFixedPadding = 16 // TermLen(4) + DocFreq(4) + BlockStartIdx(4) + BlockCount(4)
)

var castagnoliTable = crc32.MakeTable(crc32.Castagnoli)

type segmentMeta struct {
	SegmentID      uint64
	Tier           uint8
	DocCount       uint32
	TombstoneCount uint32
	HeadPageID     page.ID
	PageCount      uint32
	StreamByteLen  uint64
}

type manifest struct {
	Tokenizer      fts.TokenizerKind
	FieldCount     int
	LiveDocCount   uint64
	NextSegmentID  uint64
	TotalFieldLens []uint64
	Segments       []segmentMeta
}

type docMetaEntry struct {
	RowKey    int64
	FieldLens []uint32
}

type postingField struct {
	FieldIdx  int
	TF        uint32
	Positions []uint32
}

type postingEntry struct {
	RowKey int64
	Fields []postingField
}

type blockDirEntry struct {
	MaxRowKey         int64
	PostingsRelOffset uint64
	PostingsLen       uint32
	FieldBounds       []fts.FieldBlockBound
}

type dictEntry struct {
	Term            string
	DocFreq         uint32
	BlockStartIdx   uint32
	BlockCount      uint32
	TermFieldBounds []fts.FieldBlockBound
}

type segmentHeader struct {
	Tokenizer       fts.TokenizerKind
	SegmentID       uint64
	FieldCount      int
	DocCount        uint32
	TombstoneCount  uint32
	TermCount       uint32
	DocMetaOffset   uint64
	TombstoneOffset uint64
	DictOffset      uint64
	BlockDirOffset  uint64
	PostingsOffset  uint64
	TotalByteLen    uint64
}

func encodeTokenizerKind(k fts.TokenizerKind) (uint8, error) {
	switch k {
	case fts.TokenizerWords:
		return tokenizerWords, nil
	case fts.TokenizerTrigram:
		return tokenizerTrigram, nil
	default:
		return 0, ErrInvalidArgument
	}
}

func decodeTokenizerKind(b uint8) (fts.TokenizerKind, error) {
	switch b {
	case tokenizerWords:
		return fts.TokenizerWords, nil
	case tokenizerTrigram:
		return fts.TokenizerTrigram, nil
	default:
		return "", ErrCorruptIndex
	}
}

func streamCRC32C(buf []byte, crcOffset int) uint32 {
	crc := crc32.Update(0, castagnoliTable, buf[:crcOffset])
	return crc32.Update(crc, castagnoliTable, buf[crcOffset+4:])
}

func encodeManifest(m *manifest) ([]byte, error) {
	tokCode, err := encodeTokenizerKind(m.Tokenizer)
	if err != nil {
		return nil, err
	}
	if m.FieldCount < 1 || m.FieldCount > MaxFields || len(m.TotalFieldLens) != m.FieldCount {
		return nil, ErrInvalidArgument
	}
	if m.NextSegmentID == 0 || m.NextSegmentID == math.MaxUint64 {
		return nil, ErrInvalidArgument
	}

	totalLen := manifestHeaderSize + 8*m.FieldCount + manifestSegmentSize*len(m.Segments)
	buf := make([]byte, totalLen)

	copy(buf[0:4], manifestMagic)
	binary.LittleEndian.PutUint16(buf[4:6], formatVersion)
	buf[6] = tokCode
	buf[7] = 0
	binary.LittleEndian.PutUint32(buf[8:12], uint32(m.FieldCount))
	binary.LittleEndian.PutUint64(buf[12:20], m.LiveDocCount)
	binary.LittleEndian.PutUint64(buf[20:28], m.NextSegmentID)
	binary.LittleEndian.PutUint32(buf[28:32], uint32(len(m.Segments)))
	// buf[32:36] filled with StreamCRC32C below.
	binary.LittleEndian.PutUint32(buf[36:40], 0)

	off := manifestHeaderSize
	for _, fl := range m.TotalFieldLens {
		binary.LittleEndian.PutUint64(buf[off:off+8], fl)
		off += 8
	}
	for _, s := range m.Segments {
		binary.LittleEndian.PutUint64(buf[off:off+8], s.SegmentID)
		buf[off+8] = s.Tier
		buf[off+9] = 0
		binary.LittleEndian.PutUint16(buf[off+10:off+12], 0)
		binary.LittleEndian.PutUint32(buf[off+12:off+16], s.DocCount)
		binary.LittleEndian.PutUint32(buf[off+16:off+20], s.TombstoneCount)
		binary.LittleEndian.PutUint32(buf[off+20:off+24], uint32(s.HeadPageID))
		binary.LittleEndian.PutUint32(buf[off+24:off+28], s.PageCount)
		binary.LittleEndian.PutUint64(buf[off+28:off+36], s.StreamByteLen)
		off += manifestSegmentSize
	}

	crc := streamCRC32C(buf, 32)
	binary.LittleEndian.PutUint32(buf[32:36], crc)
	return buf, nil
}

func decodeManifest(buf []byte, totalPages uint32, schemaRoot page.ID) (*manifest, error) {
	if len(buf) < manifestHeaderSize {
		return nil, ErrCorruptIndex
	}
	if string(buf[0:4]) != manifestMagic {
		return nil, ErrCorruptIndex
	}
	if binary.LittleEndian.Uint16(buf[4:6]) != formatVersion {
		return nil, ErrCorruptIndex
	}
	tok, err := decodeTokenizerKind(buf[6])
	if err != nil {
		return nil, err
	}
	if buf[7] != 0 || binary.LittleEndian.Uint32(buf[36:40]) != 0 {
		return nil, ErrCorruptIndex
	}

	fieldCountU := binary.LittleEndian.Uint32(buf[8:12])
	if fieldCountU < 1 || fieldCountU > MaxFields {
		return nil, ErrCorruptIndex
	}
	fieldCount := int(fieldCountU)
	liveDocCount := binary.LittleEndian.Uint64(buf[12:20])
	nextSegID := binary.LittleEndian.Uint64(buf[20:28])
	if nextSegID == 0 || nextSegID == math.MaxUint64 {
		return nil, ErrCorruptIndex
	}
	segCount := binary.LittleEndian.Uint32(buf[28:32])

	expectedLen := uint64(manifestHeaderSize) + 8*uint64(fieldCount) + uint64(manifestSegmentSize)*uint64(segCount)
	if uint64(len(buf)) != expectedLen {
		return nil, ErrCorruptIndex
	}

	wantCRC := binary.LittleEndian.Uint32(buf[32:36])
	if streamCRC32C(buf, 32) != wantCRC {
		return nil, ErrCorruptIndex
	}

	fieldLens := make([]uint64, fieldCount)
	off := manifestHeaderSize
	for i := range fieldCount {
		fieldLens[i] = binary.LittleEndian.Uint64(buf[off : off+8])
		off += 8
	}

	segs := make([]segmentMeta, segCount)
	var prevSegID uint64
	for i := range segCount {
		segID := binary.LittleEndian.Uint64(buf[off : off+8])
		tier := buf[off+8]
		res1 := buf[off+9]
		res2 := binary.LittleEndian.Uint16(buf[off+10 : off+12])
		docCount := binary.LittleEndian.Uint32(buf[off+12 : off+16])
		tombCount := binary.LittleEndian.Uint32(buf[off+16 : off+20])
		headID := page.ID(binary.LittleEndian.Uint32(buf[off+20 : off+24]))
		pageCount := binary.LittleEndian.Uint32(buf[off+24 : off+28])
		streamLen := binary.LittleEndian.Uint64(buf[off+28 : off+36])
		off += manifestSegmentSize

		if res1 != 0 || res2 != 0 {
			return nil, ErrCorruptIndex
		}
		if segID == 0 || segID >= nextSegID || (i > 0 && segID <= prevSegID) {
			return nil, ErrCorruptIndex
		}
		prevSegID = segID

		if !validNonRootPageID(headID, totalPages, schemaRoot) {
			return nil, ErrCorruptIndex
		}
		if pageCount == 0 || pageCount >= totalPages || streamLen < segmentHeaderSize {
			return nil, ErrCorruptIndex
		}

		segs[i] = segmentMeta{
			SegmentID:      segID,
			Tier:           tier,
			DocCount:       docCount,
			TombstoneCount: tombCount,
			HeadPageID:     headID,
			PageCount:      pageCount,
			StreamByteLen:  streamLen,
		}
	}

	return &manifest{
		Tokenizer:      tok,
		FieldCount:     fieldCount,
		LiveDocCount:   liveDocCount,
		NextSegmentID:  nextSegID,
		TotalFieldLens: fieldLens,
		Segments:       segs,
	}, nil
}

type termBuildInput struct {
	Term     string
	Postings []postingEntry
}

func computeBlockBounds(
	postings []postingEntry,
	docMap map[int64][]uint32,
	fieldCount int,
) ([]fts.FieldBlockBound, error) {
	bounds := make([]fts.FieldBlockBound, fieldCount)
	hasField := make([]bool, fieldCount)
	for _, p := range postings {
		fl, ok := docMap[p.RowKey]
		if !ok {
			return nil, ErrCorruptIndex
		}
		for _, pf := range p.Fields {
			if pf.TF == 0 {
				continue
			}
			f := pf.FieldIdx
			if pf.TF > bounds[f].MaxTF {
				bounds[f].MaxTF = pf.TF
			}
			var fieldLen uint32
			if f < len(fl) {
				fieldLen = fl[f]
			}
			if !hasField[f] || fieldLen < bounds[f].MinFieldLen {
				bounds[f].MinFieldLen = fieldLen
				hasField[f] = true
			}
		}
	}
	return bounds, nil
}

func mergeTermBounds(blocks []blockDirEntry, fieldCount int) []fts.FieldBlockBound {
	out := make([]fts.FieldBlockBound, fieldCount)
	hasField := make([]bool, fieldCount)
	for _, b := range blocks {
		for f := range fieldCount {
			fb := b.FieldBounds[f]
			if fb.MaxTF == 0 {
				continue
			}
			if fb.MaxTF > out[f].MaxTF {
				out[f].MaxTF = fb.MaxTF
			}
			if !hasField[f] || fb.MinFieldLen < out[f].MinFieldLen {
				out[f].MinFieldLen = fb.MinFieldLen
				hasField[f] = true
			}
		}
	}
	return out
}

func encodePostingBlock(
	dst []byte,
	postings []postingEntry,
	tokenizer fts.TokenizerKind,
) []byte {
	var prevRowKey int64
	for i, p := range postings {
		if i == 0 {
			dst = binary.AppendVarint(dst, p.RowKey)
		} else {
			delta := uint64(p.RowKey) - uint64(prevRowKey)
			dst = binary.AppendUvarint(dst, delta)
		}
		prevRowKey = p.RowKey

		dst = binary.AppendUvarint(dst, uint64(len(p.Fields)))
		for _, pf := range p.Fields {
			dst = binary.AppendUvarint(dst, uint64(pf.FieldIdx))
			dst = binary.AppendUvarint(dst, uint64(pf.TF))
			if tokenizer == fts.TokenizerWords {
				var prevPos uint32
				for j, pos := range pf.Positions {
					if j == 0 {
						dst = binary.AppendUvarint(dst, uint64(pos))
					} else {
						dst = binary.AppendUvarint(dst, uint64(pos-prevPos))
					}
					prevPos = pos
				}
			}
		}
	}
	return dst
}

func encodeSegment(
	segID uint64,
	tokenizer fts.TokenizerKind,
	fieldCount int,
	docs []docMetaEntry,
	tombstones []int64,
	terms []termBuildInput,
) ([]byte, error) {
	tokCode, err := encodeTokenizerKind(tokenizer)
	if err != nil {
		return nil, err
	}
	if fieldCount < 1 || fieldCount > MaxFields {
		return nil, ErrInvalidArgument
	}

	docMap := make(map[int64][]uint32, len(docs))
	for _, d := range docs {
		docMap[d.RowKey] = d.FieldLens
	}

	dictEntries := make([]dictEntry, len(terms))
	var blockEntries []blockDirEntry
	var postingsBuf []byte

	dictByteLen := 0
	for i, t := range terms {
		docFreq := uint32(len(t.Postings))
		blockCount := (docFreq + BlockSize - 1) / BlockSize
		blockStart := uint32(len(blockEntries))

		termBlocks := make([]blockDirEntry, 0, blockCount)
		for b := range int(blockCount) {
			start := b * BlockSize
			end := min(start+BlockSize, len(t.Postings))
			slice := t.Postings[start:end]

			relOff := uint64(len(postingsBuf))
			postingsBuf = encodePostingBlock(postingsBuf, slice, tokenizer)
			pLen := uint32(uint64(len(postingsBuf)) - relOff)
			bounds, err := computeBlockBounds(slice, docMap, fieldCount)
			if err != nil {
				return nil, err
			}

			be := blockDirEntry{
				MaxRowKey:         slice[len(slice)-1].RowKey,
				PostingsRelOffset: relOff,
				PostingsLen:       pLen,
				FieldBounds:       bounds,
			}
			termBlocks = append(termBlocks, be)
			blockEntries = append(blockEntries, be)
		}

		dictEntries[i] = dictEntry{
			Term:            t.Term,
			DocFreq:         docFreq,
			BlockStartIdx:   blockStart,
			BlockCount:      blockCount,
			TermFieldBounds: mergeTermBounds(termBlocks, fieldCount),
		}
		dictByteLen += dictEntryFixedPadding + len(t.Term) + fieldBlockBoundSize*fieldCount
	}

	docMetaBytes := len(docs) * (8 + 4*fieldCount)
	tombBytes := len(tombstones) * 8
	blockDirBytes := len(blockEntries) * (blockDirFixedSize + fieldBlockBoundSize*fieldCount)

	docMetaOff := uint64(segmentHeaderSize)
	tombOff := docMetaOff + uint64(docMetaBytes)
	dictOff := tombOff + uint64(tombBytes)
	blockDirOff := dictOff + uint64(dictByteLen)
	postingsOff := blockDirOff + uint64(blockDirBytes)
	totalLen := postingsOff + uint64(len(postingsBuf))

	buf := make([]byte, totalLen)
	copy(buf[0:4], segmentMagic)
	binary.LittleEndian.PutUint16(buf[4:6], formatVersion)
	buf[6] = tokCode
	buf[7] = 0
	binary.LittleEndian.PutUint64(buf[8:16], segID)
	binary.LittleEndian.PutUint32(buf[16:20], uint32(fieldCount))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(len(docs)))
	binary.LittleEndian.PutUint32(buf[24:28], uint32(len(tombstones)))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(len(dictEntries)))
	binary.LittleEndian.PutUint64(buf[32:40], docMetaOff)
	binary.LittleEndian.PutUint64(buf[40:48], tombOff)
	binary.LittleEndian.PutUint64(buf[48:56], dictOff)
	binary.LittleEndian.PutUint64(buf[56:64], blockDirOff)
	binary.LittleEndian.PutUint64(buf[64:72], postingsOff)
	binary.LittleEndian.PutUint64(buf[72:80], totalLen)
	// buf[80:84] filled with StreamCRC32C below.
	binary.LittleEndian.PutUint32(buf[84:88], 0)

	off := int(docMetaOff)
	for _, d := range docs {
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(d.RowKey))
		off += 8
		for f := range fieldCount {
			binary.LittleEndian.PutUint32(buf[off:off+4], d.FieldLens[f])
			off += 4
		}
	}

	for _, rk := range tombstones {
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(rk))
		off += 8
	}

	for _, de := range dictEntries {
		binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(de.Term)))
		off += 4
		copy(buf[off:off+len(de.Term)], de.Term)
		off += len(de.Term)
		binary.LittleEndian.PutUint32(buf[off:off+4], de.DocFreq)
		binary.LittleEndian.PutUint32(buf[off+4:off+8], de.BlockStartIdx)
		binary.LittleEndian.PutUint32(buf[off+8:off+12], de.BlockCount)
		off += 12
		off = putFieldBounds(buf, off, de.TermFieldBounds)
	}

	for _, be := range blockEntries {
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(be.MaxRowKey))
		binary.LittleEndian.PutUint64(buf[off+8:off+16], be.PostingsRelOffset)
		binary.LittleEndian.PutUint32(buf[off+16:off+20], be.PostingsLen)
		off += 20
		off = putFieldBounds(buf, off, be.FieldBounds)
	}

	copy(buf[off:], postingsBuf)

	crc := streamCRC32C(buf, 80)
	binary.LittleEndian.PutUint32(buf[80:84], crc)
	return buf, nil
}

func putFieldBounds(buf []byte, off int, bounds []fts.FieldBlockBound) int {
	for _, b := range bounds {
		binary.LittleEndian.PutUint32(buf[off:off+4], b.MaxTF)
		binary.LittleEndian.PutUint32(buf[off+4:off+8], b.MinFieldLen)
		off += 8
	}
	return off
}

func readFieldBoundsInto(buf []byte, off int, dst []fts.FieldBlockBound) int {
	for f := range dst {
		dst[f] = fts.FieldBlockBound{
			MaxTF:       binary.LittleEndian.Uint32(buf[off : off+4]),
			MinFieldLen: binary.LittleEndian.Uint32(buf[off+4 : off+8]),
		}
		off += 8
	}
	return off
}

func decodeSegmentHeader(buf []byte, verifyCRC bool) (segmentHeader, error) {
	if len(buf) < segmentHeaderSize {
		return segmentHeader{}, ErrCorruptIndex
	}
	if string(buf[0:4]) != segmentMagic || binary.LittleEndian.Uint16(buf[4:6]) != formatVersion {
		return segmentHeader{}, ErrCorruptIndex
	}
	tok, err := decodeTokenizerKind(buf[6])
	if err != nil {
		return segmentHeader{}, err
	}
	if buf[7] != 0 || binary.LittleEndian.Uint32(buf[84:88]) != 0 {
		return segmentHeader{}, ErrCorruptIndex
	}

	segID := binary.LittleEndian.Uint64(buf[8:16])
	fieldCountU := binary.LittleEndian.Uint32(buf[16:20])
	if segID == 0 || fieldCountU < 1 || fieldCountU > MaxFields {
		return segmentHeader{}, ErrCorruptIndex
	}
	fieldCount := int(fieldCountU)

	docCount := binary.LittleEndian.Uint32(buf[20:24])
	tombCount := binary.LittleEndian.Uint32(buf[24:28])
	termCount := binary.LittleEndian.Uint32(buf[28:32])

	docMetaOff := binary.LittleEndian.Uint64(buf[32:40])
	tombOff := binary.LittleEndian.Uint64(buf[40:48])
	dictOff := binary.LittleEndian.Uint64(buf[48:56])
	blockDirOff := binary.LittleEndian.Uint64(buf[56:64])
	postingsOff := binary.LittleEndian.Uint64(buf[64:72])
	totalLen := binary.LittleEndian.Uint64(buf[72:80])

	docEntrySize := uint64(8 + 4*fieldCount)
	expectedTombOff := uint64(segmentHeaderSize) + uint64(docCount)*docEntrySize
	expectedDictOff := expectedTombOff + uint64(tombCount)*8

	if docMetaOff != segmentHeaderSize ||
		tombOff != expectedTombOff ||
		dictOff != expectedDictOff ||
		blockDirOff < dictOff ||
		postingsOff < blockDirOff ||
		totalLen < postingsOff {
		return segmentHeader{}, ErrCorruptIndex
	}
	if docCount == 0 &&
		(termCount != 0 || blockDirOff != dictOff || postingsOff != blockDirOff || totalLen != postingsOff) {
		return segmentHeader{}, ErrCorruptIndex
	}

	if verifyCRC {
		if uint64(len(buf)) != totalLen {
			return segmentHeader{}, ErrCorruptIndex
		}
		wantCRC := binary.LittleEndian.Uint32(buf[80:84])
		if streamCRC32C(buf, 80) != wantCRC {
			return segmentHeader{}, ErrCorruptIndex
		}
	}

	return segmentHeader{
		Tokenizer:       tok,
		SegmentID:       segID,
		FieldCount:      fieldCount,
		DocCount:        docCount,
		TombstoneCount:  tombCount,
		TermCount:       termCount,
		DocMetaOffset:   docMetaOff,
		TombstoneOffset: tombOff,
		DictOffset:      dictOff,
		BlockDirOffset:  blockDirOff,
		PostingsOffset:  postingsOff,
		TotalByteLen:    totalLen,
	}, nil
}

func decodeDocMetaAndTombstones(
	buf []byte,
	hdr segmentHeader,
) ([]docMetaEntry, []int64, error) {
	if uint64(len(buf)) < hdr.DictOffset {
		return nil, nil, ErrCorruptIndex
	}
	docs := make([]docMetaEntry, hdr.DocCount)
	var flatLens []uint32
	if hdr.DocCount > 0 {
		flatLens = make([]uint32, int(hdr.DocCount)*hdr.FieldCount)
	}
	off := int(hdr.DocMetaOffset)
	for i := range int(hdr.DocCount) {
		rk := int64(binary.LittleEndian.Uint64(buf[off : off+8]))
		off += 8
		if i > 0 && rk <= docs[i-1].RowKey {
			return nil, nil, ErrCorruptIndex
		}
		base := i * hdr.FieldCount
		fl := flatLens[base : base+hdr.FieldCount : base+hdr.FieldCount]
		for f := range hdr.FieldCount {
			fl[f] = binary.LittleEndian.Uint32(buf[off : off+4])
			off += 4
		}
		docs[i] = docMetaEntry{RowKey: rk, FieldLens: fl}
	}

	tombs := make([]int64, hdr.TombstoneCount)
	for i := range hdr.TombstoneCount {
		rk := int64(binary.LittleEndian.Uint64(buf[off : off+8]))
		off += 8
		if i > 0 && rk <= tombs[i-1] {
			return nil, nil, ErrCorruptIndex
		}
		if _, found := slices.BinarySearchFunc(docs, rk, func(d docMetaEntry, target int64) int {
			if d.RowKey < target {
				return -1
			}
			if d.RowKey > target {
				return 1
			}
			return 0
		}); found {
			return nil, nil, ErrCorruptIndex
		}
		tombs[i] = rk
	}
	return docs, tombs, nil
}

func decodeDictionary(buf []byte, hdr segmentHeader) ([]dictEntry, uint32, error) {
	if uint64(len(buf)) < hdr.BlockDirOffset ||
		hdr.BlockDirOffset < hdr.DictOffset ||
		hdr.PostingsOffset < hdr.BlockDirOffset {
		return nil, 0, ErrCorruptIndex
	}
	dictEnd := int(hdr.BlockDirOffset)
	off := int(hdr.DictOffset)
	boundBytes := fieldBlockBoundSize * hdr.FieldCount
	blockDirEntrySize := uint64(blockDirFixedSize + boundBytes)
	blockDirBytes := hdr.PostingsOffset - hdr.BlockDirOffset

	if hdr.TermCount > 0 {
		minEntry := dictEntryFixedPadding + 1 + boundBytes
		if uint64(hdr.TermCount)*uint64(minEntry) > hdr.BlockDirOffset-hdr.DictOffset {
			return nil, 0, ErrCorruptIndex
		}
	}

	entries := make([]dictEntry, hdr.TermCount)
	var flatBounds []fts.FieldBlockBound
	type termSpan struct {
		start, end int
	}
	var spans []termSpan
	var termBytes []byte
	if hdr.TermCount > 0 {
		flatBounds = make([]fts.FieldBlockBound, int(hdr.TermCount)*hdr.FieldCount)
		spans = make([]termSpan, hdr.TermCount)
		estTermBytes := max(dictEnd-off-int(hdr.TermCount)*(dictEntryFixedPadding+boundBytes), 0)
		termBytes = make([]byte, 0, estTermBytes)
	}

	var prevTerm []byte
	var runningBlocks uint32
	for i := range int(hdr.TermCount) {
		if off+4 > dictEnd {
			return nil, 0, ErrCorruptIndex
		}
		tLen := binary.LittleEndian.Uint32(buf[off : off+4])
		off += 4
		if tLen == 0 || uint64(off)+uint64(tLen)+12+uint64(boundBytes) > uint64(dictEnd) {
			return nil, 0, ErrCorruptIndex
		}
		termSlice := buf[off : off+int(tLen)]
		off += int(tLen)
		if !utf8.Valid(termSlice) {
			return nil, 0, ErrCorruptIndex
		}
		if i > 0 && bytes.Compare(termSlice, prevTerm) <= 0 {
			return nil, 0, ErrCorruptIndex
		}
		prevTerm = termSlice
		tStart := len(termBytes)
		termBytes = append(termBytes, termSlice...)
		spans[i] = termSpan{start: tStart, end: len(termBytes)}

		docFreq := binary.LittleEndian.Uint32(buf[off : off+4])
		blockStart := binary.LittleEndian.Uint32(buf[off+4 : off+8])
		blockCount := binary.LittleEndian.Uint32(buf[off+8 : off+12])
		off += 12

		if docFreq == 0 || docFreq > hdr.DocCount {
			return nil, 0, ErrCorruptIndex
		}
		wantBlocks := (docFreq-1)/BlockSize + 1
		if blockCount != wantBlocks || blockStart != runningBlocks {
			return nil, 0, ErrCorruptIndex
		}
		if uint64(runningBlocks)+uint64(blockCount) > math.MaxUint32 {
			return nil, 0, ErrCorruptIndex
		}
		nextBlocks := runningBlocks + blockCount
		if uint64(nextBlocks) > blockDirBytes/blockDirEntrySize {
			return nil, 0, ErrCorruptIndex
		}
		runningBlocks = nextBlocks

		bBase := i * hdr.FieldCount
		bounds := flatBounds[bBase : bBase+hdr.FieldCount : bBase+hdr.FieldCount]
		off = readFieldBoundsInto(buf, off, bounds)
		entries[i] = dictEntry{
			DocFreq:         docFreq,
			BlockStartIdx:   blockStart,
			BlockCount:      blockCount,
			TermFieldBounds: bounds,
		}
	}

	if off != dictEnd || uint64(runningBlocks)*blockDirEntrySize != blockDirBytes {
		return nil, 0, ErrCorruptIndex
	}
	if len(entries) > 0 {
		termArena := string(termBytes)
		for i := range entries {
			entries[i].Term = termArena[spans[i].start:spans[i].end]
		}
	}
	return entries, runningBlocks, nil
}

func decodeBlockDirectory(
	buf []byte,
	hdr segmentHeader,
	totalBlocks uint32,
) ([]blockDirEntry, error) {
	if uint64(len(buf)) < hdr.TotalByteLen {
		return nil, ErrCorruptIndex
	}
	return decodeBlockDirectoryPrefix(buf, hdr, totalBlocks)
}

func decodeBlockDirectoryPrefix(
	buf []byte,
	hdr segmentHeader,
	totalBlocks uint32,
) ([]blockDirEntry, error) {
	if uint64(len(buf)) < hdr.PostingsOffset ||
		hdr.TotalByteLen < hdr.PostingsOffset ||
		hdr.PostingsOffset < hdr.BlockDirOffset {
		return nil, ErrCorruptIndex
	}
	entrySize := uint64(blockDirFixedSize + fieldBlockBoundSize*hdr.FieldCount)
	if hdr.PostingsOffset-hdr.BlockDirOffset != uint64(totalBlocks)*entrySize {
		return nil, ErrCorruptIndex
	}
	avail := hdr.TotalByteLen - hdr.PostingsOffset
	blocks := make([]blockDirEntry, totalBlocks)
	var flatBounds []fts.FieldBlockBound
	if totalBlocks > 0 {
		flatBounds = make([]fts.FieldBlockBound, int(totalBlocks)*hdr.FieldCount)
	}
	off := int(hdr.BlockDirOffset)
	var runningPostingsRel uint64
	for i := range int(totalBlocks) {
		maxRK := int64(binary.LittleEndian.Uint64(buf[off : off+8]))
		relOff := binary.LittleEndian.Uint64(buf[off+8 : off+16])
		pLen := binary.LittleEndian.Uint32(buf[off+16 : off+20])
		off += 20
		if pLen == 0 || relOff != runningPostingsRel || relOff > avail || uint64(pLen) > avail-relOff {
			return nil, ErrCorruptIndex
		}
		runningPostingsRel += uint64(pLen)
		bBase := i * hdr.FieldCount
		bounds := flatBounds[bBase : bBase+hdr.FieldCount : bBase+hdr.FieldCount]
		off = readFieldBoundsInto(buf, off, bounds)
		blocks[i] = blockDirEntry{
			MaxRowKey:         maxRK,
			PostingsRelOffset: relOff,
			PostingsLen:       pLen,
			FieldBounds:       bounds,
		}
	}
	if runningPostingsRel != avail {
		return nil, ErrCorruptIndex
	}
	return blocks, nil
}

type postingDecodeScratch struct {
	entries   []postingEntry
	fields    []postingField
	positions []uint32
}

func decodePostingBlock(
	blockBuf []byte,
	docCount int,
	tokenizer fts.TokenizerKind,
	fieldCount int,
) ([]postingEntry, error) {
	return decodePostingBlockInto(blockBuf, docCount, tokenizer, fieldCount, true, nil)
}

func decodePostingBlockInto(
	blockBuf []byte,
	docCount int,
	tokenizer fts.TokenizerKind,
	fieldCount int,
	decodePositions bool,
	scratch *postingDecodeScratch,
) ([]postingEntry, error) {
	if docCount <= 0 || docCount > len(blockBuf)/4 {
		return nil, ErrCorruptIndex
	}
	var entries []postingEntry
	var fieldsBuf []postingField
	var posBuf []uint32
	if scratch != nil {
		if cap(scratch.entries) < docCount {
			scratch.entries = make([]postingEntry, docCount)
		}
		entries = scratch.entries[:docCount]
		fieldsBuf = scratch.fields[:0]
		posBuf = scratch.positions[:0]
	} else {
		entries = make([]postingEntry, docCount)
	}

	pos := 0
	var prevRowKey int64

	for i := range docCount {
		var rk int64
		if i == 0 {
			v, n := binary.Varint(blockBuf[pos:])
			if n <= 0 {
				return nil, ErrCorruptIndex
			}
			rk = v
			pos += n
		} else {
			d, n := binary.Uvarint(blockBuf[pos:])
			if n <= 0 || d == 0 {
				return nil, ErrCorruptIndex
			}
			rk = int64(uint64(prevRowKey) + d)
			if rk <= prevRowKey {
				return nil, ErrCorruptIndex
			}
			pos += n
		}
		prevRowKey = rk

		activeFields, n := binary.Uvarint(blockBuf[pos:])
		if n <= 0 || activeFields == 0 || activeFields > uint64(fieldCount) {
			return nil, ErrCorruptIndex
		}
		pos += n
		if int(activeFields) > (len(blockBuf)-pos)/2 {
			return nil, ErrCorruptIndex
		}

		fStart := len(fieldsBuf)
		fieldsBuf = slices.Grow(fieldsBuf, int(activeFields))
		fieldsBuf = fieldsBuf[:fStart+int(activeFields)]
		fields := fieldsBuf[fStart : fStart+int(activeFields) : fStart+int(activeFields)]

		prevField := -1
		for f := range int(activeFields) {
			fIdx, n := binary.Uvarint(blockBuf[pos:])
			if n <= 0 || fIdx >= uint64(fieldCount) || int(fIdx) <= prevField {
				return nil, ErrCorruptIndex
			}
			pos += n
			prevField = int(fIdx)

			tf, n := binary.Uvarint(blockBuf[pos:])
			if n <= 0 || tf == 0 || tf > math.MaxUint32 {
				return nil, ErrCorruptIndex
			}
			pos += n

			var positions []uint32
			if tokenizer == fts.TokenizerWords {
				if tf > uint64(len(blockBuf)-pos) {
					return nil, ErrCorruptIndex
				}
				pStart := len(posBuf)
				if decodePositions {
					posBuf = slices.Grow(posBuf, int(tf))
					posBuf = posBuf[:pStart+int(tf)]
				}
				var prevP uint32
				for p := range int(tf) {
					v, n := binary.Uvarint(blockBuf[pos:])
					if n <= 0 || v > math.MaxUint32 {
						return nil, ErrCorruptIndex
					}
					pos += n
					var nextP uint32
					if p == 0 {
						nextP = uint32(v)
					} else {
						if v == 0 || uint64(prevP)+v > math.MaxUint32 {
							return nil, ErrCorruptIndex
						}
						nextP = prevP + uint32(v)
					}
					prevP = nextP
					if decodePositions {
						posBuf[pStart+p] = nextP
					}
				}
				if decodePositions {
					positions = posBuf[pStart : pStart+int(tf) : pStart+int(tf)]
				}
			}

			fields[f] = postingField{
				FieldIdx:  int(fIdx),
				TF:        uint32(tf),
				Positions: positions,
			}
		}
		entries[i] = postingEntry{RowKey: rk, Fields: fields}
	}

	if pos != len(blockBuf) {
		return nil, ErrCorruptIndex
	}
	if scratch != nil {
		scratch.fields = fieldsBuf
		scratch.positions = posBuf
	}
	return entries, nil
}
