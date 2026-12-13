package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"sort"
	"unicode/utf8"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func resolveMaxValueBytes(maxValueBytes uint32) (uint32, error) {
	if maxValueBytes == 0 {
		return DefaultMaxValueBytes, nil
	}
	if maxValueBytes > MaxAllowedValueBytes {
		return 0, fmt.Errorf("%w: maxValueBytes %d exceeds %d", ErrInvalidArgument, maxValueBytes, MaxAllowedValueBytes)
	}
	return maxValueBytes, nil
}

func validateOverflowRW(usableSize int) (int, error) {
	if usableSize != page.PageSize &&
		(usableSize < MinUsableSize || usableSize > page.PageSize-page.MinEncryptedReserve) {
		return 0, fmt.Errorf("%w: invalid usable size %d", ErrInvalidArgument, usableSize)
	}
	return usableSize - page.EnvelopeSize, nil
}

func wrapToastPageError(err error) error {
	if errors.Is(err, page.ErrCorruptPage) ||
		errors.Is(err, page.ErrInvalidPageKind) ||
		errors.Is(err, page.ErrInvalidPageID) ||
		errors.Is(err, pager.ErrInvalidPageID) {
		return fmt.Errorf("%w: %w", ErrCorruptToast, err)
	}
	return err
}

func crc32String(s string) uint32 {
	var buf [4096]byte
	var crc uint32
	for off := 0; off < len(s); off += len(buf) {
		n := copy(buf[:], s[off:])
		crc = crc32.Update(crc, castagnoliTable, buf[:n])
	}
	return crc
}

// WriteToast writes raw to a KindOverflow page chain using DefaultMaxValueBytes.
func WriteToast(ctx context.Context, rw pager.PageReadWriter, raw []byte) (ToastPointer, error) {
	return WriteToastWithLimit(ctx, rw, raw, DefaultMaxValueBytes)
}

// WriteToastWithLimit writes raw to a KindOverflow page chain bounded by maxValueBytes.
func WriteToastWithLimit(
	ctx context.Context,
	rw pager.PageReadWriter,
	raw []byte,
	maxValueBytes uint32,
) (ToastPointer, error) {
	return writeToastData(ctx, rw, maxValueBytes, raw, "", false)
}

func writeToastData(
	ctx context.Context,
	rw pager.PageReadWriter,
	maxValueBytes uint32,
	rawBytes []byte,
	rawStr string,
	isStr bool,
) (ToastPointer, error) {
	if err := ctx.Err(); err != nil {
		return ToastPointer{}, err
	}
	if rw == nil {
		return ToastPointer{}, ErrInvalidArgument
	}
	maxChunk, err := validateOverflowRW(rw.UsableSize())
	if err != nil {
		return ToastPointer{}, err
	}
	effectiveMax, err := resolveMaxValueBytes(maxValueBytes)
	if err != nil {
		return ToastPointer{}, err
	}

	totalLen := len(rawBytes)
	if isStr {
		totalLen = len(rawStr)
	}
	if totalLen == 0 {
		return ToastPointer{}, fmt.Errorf("%w: empty TOAST payload", ErrInvalidArgument)
	}
	if uint64(totalLen) > uint64(effectiveMax) {
		return ToastPointer{}, ErrValueTooLarge
	}

	chunkCount := (totalLen-1)/maxChunk + 1
	var plainCRC uint32
	if isStr {
		plainCRC = crc32String(rawStr)
	} else {
		plainCRC = crc32.Checksum(rawBytes, castagnoliTable)
	}

	allocated := make([]page.ID, 0, min(chunkCount, 64))
	var nextID page.ID

	unwind := func(cause error) (ToastPointer, error) {
		cleanCtx := context.WithoutCancel(ctx)
		for _, id := range allocated {
			if ferr := rw.FreePage(cleanCtx, id); ferr != nil {
				return ToastPointer{}, errors.Join(cause, ferr)
			}
		}
		return ToastPointer{}, cause
	}

	for seq := chunkCount - 1; seq >= 0; seq-- {
		if err := ctx.Err(); err != nil {
			return unwind(err)
		}
		w, err := rw.AllocPage(ctx, page.KindOverflow)
		if err != nil {
			return unwind(err)
		}

		start := seq * maxChunk
		end := min(start+maxChunk, totalLen)
		chunkLen := end - start

		w.SetFlags(0)
		th := w.TypeHeader()
		binary.LittleEndian.PutUint32(th[0:4], uint32(nextID))
		binary.LittleEndian.PutUint16(th[4:6], uint16(chunkLen))
		binary.LittleEndian.PutUint16(th[6:8], 0)
		binary.LittleEndian.PutUint32(th[8:12], uint32(seq))
		binary.LittleEndian.PutUint32(th[12:16], 0)

		pl := w.Payload()
		if isStr {
			copy(pl[:chunkLen], rawStr[start:end])
		} else {
			copy(pl[:chunkLen], rawBytes[start:end])
		}
		clear(pl[chunkLen:])

		id := w.ID()
		w.Release()
		allocated = append(allocated, id)
		nextID = id
	}

	return ToastPointer{
		FirstPageID:  nextID,
		TotalByteLen: uint32(totalLen),
		ChunkCount:   uint32(chunkCount),
		PlainCRC32C:  plainCRC,
	}, nil
}

func walkToastChain(
	ctx context.Context,
	r pager.PageReader,
	ptr ToastPointer,
	maxValueBytes uint32,
	collectOut bool,
) ([]byte, []page.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r == nil {
		return nil, nil, ErrInvalidArgument
	}
	maxChunk, err := validateOverflowRW(r.UsableSize())
	if err != nil {
		return nil, nil, err
	}
	effectiveMax, err := resolveMaxValueBytes(maxValueBytes)
	if err != nil {
		return nil, nil, err
	}
	if err := ValidateToastPointer(ptr); err != nil {
		return nil, nil, err
	}
	if ptr.TotalByteLen > effectiveMax {
		return nil, nil, ErrValueTooLarge
	}

	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if ptr.FirstPageID == page.SuperblockPageID ||
		uint32(ptr.FirstPageID) >= totalPages ||
		ptr.FirstPageID == schemaRoot {
		return nil, nil, ErrCorruptToast
	}
	if ptr.ChunkCount >= totalPages {
		return nil, nil, ErrCorruptToast
	}
	if uint64(ptr.TotalByteLen) > uint64(ptr.ChunkCount)*uint64(maxChunk) {
		return nil, nil, ErrCorruptToast
	}

	var out []byte
	var visited []page.ID
	if collectOut {
		out = make([]byte, ptr.TotalByteLen)
	} else {
		visited = make([]page.ID, 0, min(int(ptr.ChunkCount), 1024))
	}

	currID := ptr.FirstPageID
	written := 0
	var crc uint32

	for seq := range ptr.ChunkCount {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if currID == page.SuperblockPageID || uint32(currID) >= totalPages || currID == schemaRoot {
			return nil, nil, ErrCorruptToast
		}
		view, err := r.ReadPage(ctx, currID)
		if err != nil {
			return nil, nil, wrapToastPageError(err)
		}

		nextID, chunkBytes, stepErr := readOverflowStep(
			view,
			currID,
			seq,
			ptr.ChunkCount,
			maxChunk,
			totalPages,
			schemaRoot,
			written,
			ptr.TotalByteLen,
		)
		if stepErr != nil {
			view.Release()
			return nil, nil, stepErr
		}

		pl := view.Payload()[:chunkBytes]
		if collectOut {
			copy(out[written:written+chunkBytes], pl)
		} else {
			crc = crc32.Update(crc, castagnoliTable, pl)
			visited = append(visited, currID)
		}
		written += chunkBytes
		view.Release()
		currID = nextID
	}

	if written != int(ptr.TotalByteLen) {
		return nil, nil, ErrCorruptToast
	}
	if collectOut {
		crc = crc32.Checksum(out, castagnoliTable)
	}
	if crc != ptr.PlainCRC32C {
		return nil, nil, ErrCorruptToast
	}
	return out, visited, nil
}

func readOverflowStep(
	view pager.PageView,
	currID page.ID,
	seq uint32,
	chunkCount uint32,
	maxChunk int,
	totalPages uint32,
	schemaRoot page.ID,
	written int,
	totalByteLen uint32,
) (page.ID, int, error) {
	if view.Kind() != page.KindOverflow || view.Flags() != 0 {
		return 0, 0, ErrCorruptToast
	}
	th := view.TypeHeader()
	nextID := page.ID(binary.LittleEndian.Uint32(th[0:4]))
	chunkBytes := int(binary.LittleEndian.Uint16(th[4:6]))
	reserved1 := binary.LittleEndian.Uint16(th[6:8])
	chainSeq := binary.LittleEndian.Uint32(th[8:12])
	reserved2 := binary.LittleEndian.Uint32(th[12:16])

	if reserved1 != 0 || reserved2 != 0 || chainSeq != seq {
		return 0, 0, ErrCorruptToast
	}
	if chunkBytes < 1 || chunkBytes > maxChunk {
		return 0, 0, ErrCorruptToast
	}
	if uint64(written)+uint64(chunkBytes) > uint64(totalByteLen) {
		return 0, 0, ErrCorruptToast
	}
	if seq == chunkCount-1 {
		if nextID != 0 {
			return 0, 0, ErrCorruptToast
		}
	} else if nextID == page.SuperblockPageID ||
		uint32(nextID) >= totalPages ||
		nextID == schemaRoot ||
		nextID == currID {
		return 0, 0, ErrCorruptToast
	}
	return nextID, chunkBytes, nil
}

// ReadToast reads and verifies a KindOverflow page chain into a freshly allocated slice.
func ReadToast(ctx context.Context, r pager.PageReader, ptr ToastPointer, maxValueBytes uint32) ([]byte, error) {
	out, _, err := walkToastChain(ctx, r, ptr, maxValueBytes, true)
	return out, err
}

// VerifyToast walks and verifies a KindOverflow page chain without allocating its payload.
func VerifyToast(ctx context.Context, r pager.PageReader, ptr ToastPointer, maxValueBytes uint32) ([]page.ID, error) {
	_, visited, err := walkToastChain(ctx, r, ptr, maxValueBytes, false)
	return visited, err
}

// FreeToast verifies a KindOverflow page chain and frees every page in it.
func FreeToast(ctx context.Context, rw pager.PageReadWriter, ptr ToastPointer) error {
	if rw == nil {
		return ErrInvalidArgument
	}
	_, visited, err := walkToastChain(ctx, rw, ptr, MaxAllowedValueBytes, false)
	if err != nil {
		return err
	}
	for _, id := range visited {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rw.FreePage(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

type toastCandidate struct {
	colIdx int
	size   int
}

func inlineColumnLen(col ColumnSpec, v Value, structCache [][]byte, colIdx int) (int, error) {
	if v.IsNull() {
		if !col.Nullable {
			return 0, ErrNullConstraint
		}
		return 0, nil
	}
	if v.Type() != col.Type {
		return 0, ErrTypeMismatch
	}
	if v.IsToast() {
		if !col.Type.ToastEligible() {
			return 0, ErrTypeMismatch
		}
		ptr := v.Toast()
		if err := ValidateToastPointer(ptr); err != nil {
			return 0, err
		}
		if col.Type == TypeStruct && ptr.TotalByteLen > uint32(MaxStructBytes) {
			return 0, ErrStructTooLarge
		}
		return ToastPointerSize, nil
	}
	switch col.Type {
	case TypeBool:
		if v.Bool() {
			return 1, nil
		}
		return 0, nil
	case TypeInt:
		return compactIntLen(v.Int64()), nil
	case TypeFloat:
		return 8, nil
	case TypeText:
		s := v.Text()
		if !utf8.ValidString(s) {
			return 0, ErrInvalidUTF8
		}
		if uint64(len(s)) > uint64(DefaultMaxValueBytes) {
			return 0, ErrValueTooLarge
		}
		return len(s), nil
	case TypeBlob:
		if uint64(len(v.bytes)) > uint64(DefaultMaxValueBytes) {
			return 0, ErrValueTooLarge
		}
		return len(v.bytes), nil
	case TypeDate:
		if v.DateDays() == 0 {
			return 0, nil
		}
		return 4, nil
	case TypeTime:
		nanos := v.TimeNanos()
		if nanos < 0 || nanos >= MaxTimeNanos {
			return 0, ErrValueOutOfRange
		}
		return compactTimeLen(uint64(nanos)), nil
	case TypeTimestamp:
		if _, nsec := v.Timestamp(); nsec > MaxTimestampNanos {
			return 0, ErrValueOutOfRange
		}
		return 12, nil
	case TypeUUID:
		return 16, nil
	case TypeEnum:
		return 2, nil
	case TypeJSON:
		if err := validateJSONBFull(v.bytes, 0); err != nil {
			return 0, err
		}
		if uint64(len(v.bytes)) > uint64(DefaultMaxValueBytes) {
			return 0, ErrValueTooLarge
		}
		return len(v.bytes), nil
	case TypeStruct:
		if col.StructSchema == nil {
			return 0, ErrSchemaMismatch
		}
		enc, err := encodeRowDepth(nil, col.StructSchema, v.StructFields(), 1, false)
		if err != nil {
			return 0, err
		}
		if len(enc) > MaxStructBytes {
			return 0, ErrStructTooLarge
		}
		structCache[colIdx] = enc
		return len(enc), nil
	default:
		return 0, ErrTypeMismatch
	}
}

func compactIntLen(v int64) int {
	switch {
	case v == 0:
		return 0
	case v >= -128 && v <= 127:
		return 1
	case v >= -32768 && v <= 32767:
		return 2
	case v >= -2147483648 && v <= 2147483647:
		return 4
	default:
		return 8
	}
}

func compactTimeLen(u uint64) int {
	n := 0
	for u > 0 {
		n++
		u >>= 8
	}
	return n
}

// EncodeRowWithTOAST encodes vals, iteratively TOASTing eligible columns > 20 B until
// the encoded row fits maxInlineBytes (and uint16 EndOffsets).
func EncodeRowWithTOAST(
	ctx context.Context,
	rw pager.PageReadWriter,
	schema *Schema,
	vals []Value,
	maxInlineBytes int,
) ([]byte, []ToastPointer, error) {
	return EncodeRowWithTOASTTo(ctx, rw, schema, vals, maxInlineBytes, nil)
}

// EncodeRowWithTOASTTo behaves like EncodeRowWithTOAST and appends the encoded row to dst[:0].
func EncodeRowWithTOASTTo(
	ctx context.Context,
	rw pager.PageReadWriter,
	schema *Schema,
	vals []Value,
	maxInlineBytes int,
	dst []byte,
) ([]byte, []ToastPointer, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if rw == nil || maxInlineBytes < 0 {
		return nil, nil, ErrInvalidArgument
	}
	if _, err := validateOverflowRW(rw.UsableSize()); err != nil {
		return nil, nil, err
	}
	if schema == nil {
		return nil, nil, ErrSchemaMismatch
	}
	colCount := len(schema.cols)
	if len(vals) != colCount {
		return nil, nil, ErrSchemaMismatch
	}

	effectiveInline := maxInlineBytes
	if effectiveInline == 0 {
		effectiveInline = DefaultInlineTargetBytes
	}

	var (
		structCache       [][]byte
		totalPayload      uint64
		initialHasToast   bool
		hasToastCandidate bool
	)

	for i := 0; i < colCount && i < len(vals); i++ {
		col := schema.cols[i]
		v := vals[i]
		if v.IsToast() {
			initialHasToast = true
		}
		if col.Type == TypeStruct && structCache == nil {
			structCache = make([][]byte, colCount)
		}
		sz, err := inlineColumnLen(col, v, structCache, i)
		if err != nil {
			return nil, nil, err
		}
		totalPayload += uint64(sz)
		if !v.IsNull() && !v.IsToast() && col.Type.ToastEligible() && sz > ToastPointerSize {
			hasToastCandidate = true
		}
	}

	bitmapBytes := (colCount + 7) / 8
	headerLen := func(hasToast bool) uint64 {
		h := 4 + bitmapBytes + 2*colCount
		if hasToast {
			h += bitmapBytes
		}
		return uint64(h)
	}

	initialRowLen := headerLen(initialHasToast) + totalPayload
	if totalPayload <= uint64(MaxStructBytes) && initialRowLen <= uint64(effectiveInline) {
		rowBytes, err := EncodeRow(dst[:0], schema, vals)
		if err != nil {
			return nil, nil, err
		}
		return rowBytes, nil, nil
	}

	var candidates []toastCandidate
	if hasToastCandidate {
		candidates = make([]toastCandidate, 0, colCount)
		for i := 0; i < colCount && i < len(vals); i++ {
			col := schema.cols[i]
			v := vals[i]
			if v.IsNull() || v.IsToast() || !col.Type.ToastEligible() {
				continue
			}
			var sz int
			if structCache != nil && structCache[i] != nil {
				sz = len(structCache[i])
			} else {
				var err error
				sz, err = inlineColumnLen(col, v, structCache, i)
				if err != nil {
					return nil, nil, err
				}
			}
			if sz > ToastPointerSize {
				candidates = append(candidates, toastCandidate{colIdx: i, size: sz})
			}
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].size != candidates[j].size {
			return candidates[i].size > candidates[j].size
		}
		return candidates[i].colIdx < candidates[j].colIdx
	})

	curPayload := totalPayload
	curHasToast := initialHasToast
	selected := 0
	for i, cand := range candidates {
		if curPayload <= uint64(MaxStructBytes) &&
			headerLen(curHasToast)+curPayload <= uint64(effectiveInline) {
			break
		}
		curPayload = curPayload - uint64(cand.size) + uint64(ToastPointerSize)
		curHasToast = true
		selected = i + 1
	}

	finalRowLen := headerLen(curHasToast) + curPayload
	if totalPayload <= uint64(MaxStructBytes) && !initialHasToast && finalRowLen >= initialRowLen {
		selected = 0
	}

	if selected == 0 {
		rowBytes, err := EncodeRow(dst[:0], schema, vals)
		if err != nil {
			return nil, nil, err
		}
		return rowBytes, nil, nil
	}

	workVals := slices.Clone(vals)
	allocatedPtrs := make([]ToastPointer, 0, selected)
	cleanupPtrs := func(cause error) ([]byte, []ToastPointer, error) {
		cleanCtx := context.WithoutCancel(ctx)
		for _, ptr := range allocatedPtrs {
			if ferr := FreeToast(cleanCtx, rw, ptr); ferr != nil {
				return nil, nil, errors.Join(cause, ferr)
			}
		}
		return nil, nil, cause
	}

	for j := range selected {
		colIdx := candidates[j].colIdx
		col := schema.cols[colIdx]
		v := vals[colIdx]

		var (
			ptr ToastPointer
			err error
		)
		switch col.Type {
		case TypeText:
			ptr, err = writeToastData(ctx, rw, DefaultMaxValueBytes, nil, v.Text(), true)
		case TypeBlob, TypeJSON:
			ptr, err = writeToastData(ctx, rw, DefaultMaxValueBytes, v.bytes, "", false)
		case TypeStruct:
			ptr, err = writeToastData(ctx, rw, DefaultMaxValueBytes, structCache[colIdx], "", false)
		default:
			err = ErrTypeMismatch
		}
		if err != nil {
			return cleanupPtrs(err)
		}
		allocatedPtrs = append(allocatedPtrs, ptr)
		tv, err := ToastValue(col.Type, ptr)
		if err != nil {
			return cleanupPtrs(err)
		}
		workVals[colIdx] = tv
	}

	rowBytes, err := EncodeRow(dst[:0], schema, workVals)
	if err != nil {
		return cleanupPtrs(err)
	}
	return rowBytes, allocatedPtrs, nil
}

// DetoastValue resolves v via ReadToast if v.IsToast(), validating the decoded payload against col.
func DetoastValue(
	ctx context.Context,
	r pager.PageReader,
	col ColumnSpec,
	v Value,
	maxValueBytes uint32,
) (Value, error) {
	if err := ctx.Err(); err != nil {
		return Value{}, err
	}
	if r == nil {
		return Value{}, ErrInvalidArgument
	}
	if _, err := validateOverflowRW(r.UsableSize()); err != nil {
		return Value{}, err
	}
	if _, err := resolveMaxValueBytes(maxValueBytes); err != nil {
		return Value{}, err
	}
	if !col.Type.ValidColumnType() || (col.Type == TypeStruct) != (col.StructSchema != nil) {
		return Value{}, ErrSchemaMismatch
	}
	if v.IsNull() {
		if !col.Nullable {
			return Value{}, ErrNullConstraint
		}
		return NullValue(), nil
	}
	if v.Type() != col.Type {
		return Value{}, ErrTypeMismatch
	}
	if !v.IsToast() {
		return v.Clone(), nil
	}

	ptr := v.Toast()
	if col.Type == TypeStruct && ptr.TotalByteLen > uint32(MaxStructBytes) {
		return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrStructTooLarge)
	}

	raw, err := ReadToast(ctx, r, ptr, maxValueBytes)
	if err != nil {
		return Value{}, err
	}
	switch col.Type {
	case TypeText:
		if !utf8.Valid(raw) {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrInvalidUTF8)
		}
		return TextValue(string(raw)), nil
	case TypeBlob:
		return Value{typ: TypeBlob, bytes: raw}, nil
	case TypeJSON:
		if err := validateJSONBRootO1(raw); err != nil {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
		return Value{typ: TypeJSON, bytes: raw}, nil
	case TypeStruct:
		if len(raw) > MaxStructBytes {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrStructTooLarge)
		}
		fields, err := decodeRowDepth(
			raw,
			col.StructSchema,
			make([]Value, 0, len(col.StructSchema.cols)),
			1,
			false,
		)
		if err != nil {
			return Value{}, err
		}
		return Value{typ: TypeStruct, fields: fields}, nil
	default:
		return Value{}, ErrTypeMismatch
	}
}

// DecodeRowWithTOAST decodes rowBytes and resolves all TOASTed columns via ReadToast.
func DecodeRowWithTOAST(
	ctx context.Context,
	r pager.PageReader,
	rowBytes []byte,
	schema *Schema,
	maxValueBytes uint32,
) ([]Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, ErrInvalidArgument
	}
	if _, err := validateOverflowRW(r.UsableSize()); err != nil {
		return nil, err
	}
	if _, err := resolveMaxValueBytes(maxValueBytes); err != nil {
		return nil, err
	}
	if schema == nil {
		return nil, ErrSchemaMismatch
	}
	vals, err := DecodeRow(rowBytes, schema, make([]Value, 0, len(schema.cols)))
	if err != nil {
		return nil, err
	}
	for i := range vals {
		if !vals[i].IsToast() {
			continue
		}
		resolved, err := DetoastValue(ctx, r, schema.cols[i], vals[i], maxValueBytes)
		if err != nil {
			return nil, err
		}
		vals[i] = resolved
	}
	return vals, nil
}

// ReadTOASTColumns projects colIdxs from rowBytes and resolves any TOASTed columns via ReadToast.
func ReadTOASTColumns(
	ctx context.Context,
	r pager.PageReader,
	rowBytes []byte,
	schema *Schema,
	colIdxs []int,
	maxValueBytes uint32,
) ([]Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, ErrInvalidArgument
	}
	if _, err := validateOverflowRW(r.UsableSize()); err != nil {
		return nil, err
	}
	if _, err := resolveMaxValueBytes(maxValueBytes); err != nil {
		return nil, err
	}
	if schema == nil {
		return nil, ErrSchemaMismatch
	}
	vals, err := ProjectColumns(rowBytes, schema, colIdxs, make([]Value, 0, len(colIdxs)))
	if err != nil {
		return nil, err
	}
	for i, colIdx := range colIdxs {
		if !vals[i].IsToast() {
			continue
		}
		resolved, err := DetoastValue(ctx, r, schema.cols[colIdx], vals[i], maxValueBytes)
		if err != nil {
			return nil, err
		}
		vals[i] = resolved
	}
	return vals, nil
}
