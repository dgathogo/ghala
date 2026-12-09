package record

import (
	"encoding/binary"
	"fmt"
	"math"
	"unicode/utf8"
)

type rowHeader struct {
	flags        uint8
	hasToast     bool
	colCount     int
	bitmapBytes  int
	endOffStart  int
	payloadStart int
	totalPayload int
}

func parseHeader(src []byte, maxCols int) (rowHeader, error) {
	if len(src) < 4 {
		return rowHeader{}, ErrCorruptRecord
	}
	if src[0] != RowFormatVersion {
		return rowHeader{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrUnsupportedRecordVersion)
	}
	flags := src[1]
	if flags&^FlagHasToast != 0 {
		return rowHeader{}, ErrCorruptRecord
	}
	colCount := int(binary.LittleEndian.Uint16(src[2:4]))
	if colCount > MaxColumns {
		return rowHeader{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrTooManyColumns)
	}
	if colCount > maxCols {
		return rowHeader{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrSchemaMismatch)
	}
	if colCount == 0 && flags != 0 {
		return rowHeader{}, ErrCorruptRecord
	}

	bitmapBytes := (colCount + 7) / 8
	hasToast := flags&FlagHasToast != 0
	endOffStart := 4 + bitmapBytes
	if hasToast {
		endOffStart += bitmapBytes
	}
	payloadStart := endOffStart + colCount*2
	if len(src) < payloadStart {
		return rowHeader{}, ErrCorruptRecord
	}

	if rem := colCount & 7; rem != 0 {
		unusedMask := byte(0xFF) << rem
		if src[4+bitmapBytes-1]&unusedMask != 0 {
			return rowHeader{}, ErrCorruptRecord
		}
		if hasToast && src[4+2*bitmapBytes-1]&unusedMask != 0 {
			return rowHeader{}, ErrCorruptRecord
		}
	}
	if hasToast {
		anyToast := false
		for k := range bitmapBytes {
			if src[4+bitmapBytes+k] != 0 {
				anyToast = true
				break
			}
		}
		if !anyToast {
			return rowHeader{}, ErrCorruptRecord
		}
	}

	totalPayload := 0
	if colCount > 0 {
		lastOff := endOffStart + (colCount-1)*2
		totalPayload = int(binary.LittleEndian.Uint16(src[lastOff : lastOff+2]))
	}
	if uint64(payloadStart)+uint64(totalPayload) != uint64(len(src)) {
		return rowHeader{}, ErrCorruptRecord
	}

	return rowHeader{
		flags:        flags,
		hasToast:     hasToast,
		colCount:     colCount,
		bitmapBytes:  bitmapBytes,
		endOffStart:  endOffStart,
		payloadStart: payloadStart,
		totalPayload: totalPayload,
	}, nil
}

func validateOffsetsAndBitmaps(src []byte, hdr rowHeader) error {
	if hdr.hasToast {
		for k := range hdr.bitmapBytes {
			if src[4+k]&src[4+hdr.bitmapBytes+k] != 0 {
				return ErrCorruptRecord
			}
		}
	}
	prev := 0
	for i := range hdr.colCount {
		offPos := hdr.endOffStart + i*2
		end := int(binary.LittleEndian.Uint16(src[offPos : offPos+2]))
		if end < prev || end > hdr.totalPayload {
			return ErrCorruptRecord
		}
		prev = end
	}
	return nil
}

func validateValueAgainstColumn(col ColumnSpec, v Value, depth int) error {
	if v.IsNull() {
		if !col.Nullable {
			return ErrNullConstraint
		}
		return nil
	}
	if v.Type() != col.Type {
		return ErrTypeMismatch
	}
	if v.IsToast() {
		if depth > 0 {
			return ErrToastInStruct
		}
		return ErrCorruptToast
	}

	switch col.Type {
	case TypeText:
		if !utf8.ValidString(v.Text()) {
			return ErrInvalidUTF8
		}
	case TypeTime:
		if v.TimeNanos() < 0 || v.TimeNanos() >= MaxTimeNanos {
			return ErrValueOutOfRange
		}
	case TypeTimestamp:
		if _, nsec := v.Timestamp(); nsec > MaxTimestampNanos {
			return ErrValueOutOfRange
		}
	case TypeJSON:
		return validateJSONBFull(v.bytes, 0)
	case TypeStruct:
		if depth+1 > MaxStructDepth {
			return ErrStructDepthExceeded
		}
		if col.StructSchema == nil {
			return ErrSchemaMismatch
		}
		fields := v.StructFields()
		if len(fields) != col.StructSchema.NumColumns() {
			return ErrSchemaMismatch
		}
		for j, f := range fields {
			if err := validateValueAgainstColumn(col.StructSchema.cols[j], f, depth+1); err != nil {
				return err
			}
		}
		// Measure encoded struct size on top-level default/cell validation.
		if depth == 0 {
			buf, err := encodeRowDepth(nil, col.StructSchema, fields, 1, false)
			if err != nil {
				return err
			}
			if len(buf) > MaxStructBytes {
				return ErrStructTooLarge
			}
		}
	}
	return nil
}

// EncodeRow encodes vals according to schema in Row Format v1 and appends to dst.
func EncodeRow(dst []byte, schema *Schema, vals []Value) ([]byte, error) {
	if schema == nil {
		return dst, ErrSchemaMismatch
	}
	base := len(dst)
	out, err := encodeRowDepth(dst, schema, vals, 0, true)
	if err != nil {
		return dst[:base], err
	}
	return out, nil
}

func encodeRowDepth(dst []byte, schema *Schema, vals []Value, depth int, allowToast bool) ([]byte, error) {
	if schema == nil {
		return dst, ErrSchemaMismatch
	}
	if depth > MaxStructDepth {
		return dst, ErrStructDepthExceeded
	}
	colCount := len(schema.cols)
	if len(vals) != colCount {
		return dst, ErrSchemaMismatch
	}

	hasToast := false
	for i := range colCount {
		col := schema.cols[i]
		v := vals[i]
		if v.IsNull() {
			if !col.Nullable {
				return dst, ErrNullConstraint
			}
			continue
		}
		if v.Type() != col.Type {
			return dst, ErrTypeMismatch
		}
		if v.IsToast() {
			if !allowToast {
				return dst, ErrToastInStruct
			}
			if !col.Type.ToastEligible() {
				return dst, ErrTypeMismatch
			}
			ptr := v.Toast()
			if err := ValidateToastPointer(ptr); err != nil {
				return dst, err
			}
			if col.Type == TypeStruct && ptr.TotalByteLen > uint32(MaxStructBytes) {
				return dst, ErrStructTooLarge
			}
			hasToast = true
		}
	}

	bitmapBytes := (colCount + 7) / 8
	endOffStart := 4 + bitmapBytes
	if hasToast {
		endOffStart += bitmapBytes
	}
	payloadStartRel := endOffStart + colCount*2

	rowStart := len(dst)
	// Grow dst for the fixed header and zero-initialize it.
	if cap(dst)-len(dst) < payloadStartRel {
		grown := make([]byte, len(dst)+payloadStartRel, len(dst)+payloadStartRel+64)
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:len(dst)+payloadStartRel]
		clear(dst[rowStart:])
	}

	dst[rowStart] = RowFormatVersion
	if hasToast {
		dst[rowStart+1] = FlagHasToast
	}
	binary.LittleEndian.PutUint16(dst[rowStart+2:rowStart+4], uint16(colCount))

	payloadBase := rowStart + payloadStartRel
	for i := range colCount {
		v := vals[i]
		if v.IsNull() {
			dst[rowStart+4+(i>>3)] |= byte(1) << (i & 7)
		} else if v.IsToast() {
			dst[rowStart+4+bitmapBytes+(i>>3)] |= byte(1) << (i & 7)
			var err error
			dst, err = EncodeToastPointer(dst, v.Toast())
			if err != nil {
				return dst[:rowStart], err
			}
		} else {
			var err error
			dst, err = encodeScalarOrComposite(dst, schema.cols[i], v, depth)
			if err != nil {
				return dst[:rowStart], err
			}
		}
		relEnd := len(dst) - payloadBase
		if relEnd > MaxStructBytes {
			if depth > 0 {
				return dst[:rowStart], ErrStructTooLarge
			}
			return dst[:rowStart], fmt.Errorf(
				"%w: inline row payload %d exceeds %d",
				ErrValueTooLarge,
				relEnd,
				MaxStructBytes,
			)
		}
		offPos := rowStart + endOffStart + i*2
		binary.LittleEndian.PutUint16(dst[offPos:offPos+2], uint16(relEnd))
	}

	if depth > 0 && len(dst)-rowStart > MaxStructBytes {
		return dst[:rowStart], ErrStructTooLarge
	}
	return dst, nil
}

func encodeScalarOrComposite(dst []byte, col ColumnSpec, v Value, depth int) ([]byte, error) {
	switch col.Type {
	case TypeBool:
		if v.Bool() {
			return append(dst, 1), nil
		}
		return dst, nil
	case TypeInt:
		return appendCompactInt(dst, v.Int64()), nil
	case TypeFloat:
		bits := math.Float64bits(canonicalFloat64(v.Float64()))
		return binary.LittleEndian.AppendUint64(dst, bits), nil
	case TypeText:
		s := v.Text()
		if !utf8.ValidString(s) {
			return dst, ErrInvalidUTF8
		}
		return append(dst, s...), nil
	case TypeBlob:
		return append(dst, v.bytes...), nil
	case TypeDate:
		days := v.DateDays()
		if days == 0 {
			return dst, nil
		}
		return binary.LittleEndian.AppendUint32(dst, uint32(days)), nil
	case TypeTime:
		nanos := v.TimeNanos()
		if nanos < 0 || nanos >= MaxTimeNanos {
			return dst, ErrValueOutOfRange
		}
		return appendCompactTime(dst, uint64(nanos)), nil
	case TypeTimestamp:
		sec, nsec := v.Timestamp()
		if nsec > MaxTimestampNanos {
			return dst, ErrValueOutOfRange
		}
		dst = binary.LittleEndian.AppendUint64(dst, uint64(sec))
		return binary.LittleEndian.AppendUint32(dst, nsec), nil
	case TypeUUID:
		u := v.UUID()
		return append(dst, u[:]...), nil
	case TypeEnum:
		return binary.LittleEndian.AppendUint16(dst, uint16(v.Enum())), nil
	case TypeJSON:
		if err := validateJSONBFull(v.bytes, 0); err != nil {
			return dst, err
		}
		return append(dst, v.bytes...), nil
	case TypeStruct:
		if depth+1 > MaxStructDepth {
			return dst, ErrStructDepthExceeded
		}
		if col.StructSchema == nil {
			return dst, ErrSchemaMismatch
		}
		structStart := len(dst)
		out, err := encodeRowDepth(dst, col.StructSchema, v.StructFields(), depth+1, false)
		if err != nil {
			return dst, err
		}
		if len(out)-structStart > MaxStructBytes {
			return dst, ErrStructTooLarge
		}
		return out, nil
	default:
		return dst, ErrTypeMismatch
	}
}

func appendCompactInt(dst []byte, v int64) []byte {
	switch {
	case v == 0:
		return dst
	case v >= math.MinInt8 && v <= math.MaxInt8:
		return append(dst, byte(int8(v)))
	case v >= math.MinInt16 && v <= math.MaxInt16:
		return binary.LittleEndian.AppendUint16(dst, uint16(int16(v)))
	case v >= math.MinInt32 && v <= math.MaxInt32:
		return binary.LittleEndian.AppendUint32(dst, uint32(int32(v)))
	default:
		return binary.LittleEndian.AppendUint64(dst, uint64(v))
	}
}

func appendCompactTime(dst []byte, u uint64) []byte {
	for u > 0 {
		dst = append(dst, byte(u))
		u >>= 8
	}
	return dst
}

// ProjectColumn performs O(1) column projection on src for colIdx.
func ProjectColumn(src []byte, schema *Schema, colIdx int) (RawCell, error) {
	if schema == nil {
		return RawCell{}, ErrSchemaMismatch
	}
	if colIdx < 0 || colIdx >= len(schema.cols) {
		return RawCell{}, ErrInvalidColumnIndex
	}
	hdr, err := parseHeader(src, len(schema.cols))
	if err != nil {
		return RawCell{}, err
	}
	return projectCellFromHeader(src, hdr, schema.cols[colIdx], colIdx)
}

func projectCellFromHeader(src []byte, hdr rowHeader, col ColumnSpec, colIdx int) (RawCell, error) {
	if colIdx >= hdr.colCount {
		if !col.Nullable && col.InitialDefault.IsNull() {
			return RawCell{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrNullConstraint)
		}
		return RawCell{
			Type:        col.Type,
			IsNull:      col.InitialDefault.IsNull(),
			UsedDefault: true,
			Default:     col.InitialDefault.Clone(),
		}, nil
	}

	byteIdx := colIdx >> 3
	bitMask := byte(1) << (colIdx & 7)
	isNull := src[4+byteIdx]&bitMask != 0
	isToast := hdr.hasToast && src[4+hdr.bitmapBytes+byteIdx]&bitMask != 0
	if isNull && isToast {
		return RawCell{}, ErrCorruptRecord
	}

	start := 0
	if colIdx > 0 {
		prevPos := hdr.endOffStart + (colIdx-1)*2
		start = int(binary.LittleEndian.Uint16(src[prevPos : prevPos+2]))
	}
	curPos := hdr.endOffStart + colIdx*2
	end := int(binary.LittleEndian.Uint16(src[curPos : curPos+2]))
	if start > end || end > hdr.totalPayload {
		return RawCell{}, ErrCorruptRecord
	}

	if isNull {
		if start != end {
			return RawCell{}, ErrCorruptRecord
		}
		if !col.Nullable {
			return RawCell{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrNullConstraint)
		}
		return RawCell{Type: col.Type, IsNull: true}, nil
	}

	absLo := hdr.payloadStart + start
	absHi := hdr.payloadStart + end
	raw := src[absLo:absHi:absHi]
	if isToast {
		if !col.Type.ToastEligible() {
			return RawCell{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrTypeMismatch)
		}
		ptr, err := DecodeToastPointer(raw)
		if err != nil {
			return RawCell{}, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
		if col.Type == TypeStruct && ptr.TotalByteLen > uint32(MaxStructBytes) {
			return RawCell{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrStructTooLarge)
		}
		return RawCell{Type: col.Type, IsToast: true, RawBytes: raw}, nil
	}

	return RawCell{Type: col.Type, RawBytes: raw}, nil
}

// ProjectColumns performs O(1)-per-column subset projection and decodes into dst.
func ProjectColumns(src []byte, schema *Schema, colIdxs []int, dst []Value) ([]Value, error) {
	base := len(dst)
	if schema == nil {
		return dst[:base], ErrSchemaMismatch
	}
	for _, idx := range colIdxs {
		if idx < 0 || idx >= len(schema.cols) {
			return dst[:base], ErrInvalidColumnIndex
		}
	}
	hdr, err := parseHeader(src, len(schema.cols))
	if err != nil {
		return dst[:base], err
	}
	for _, idx := range colIdxs {
		col := schema.cols[idx]
		cell, err := projectCellFromHeader(src, hdr, col, idx)
		if err != nil {
			return dst[:base], err
		}
		val, err := decodeCellDepth(cell, col, 0)
		if err != nil {
			return dst[:base], err
		}
		dst = append(dst, val)
	}
	return dst, nil
}

// DecodeRow decodes all columns of src according to schema and appends to dst.
func DecodeRow(src []byte, schema *Schema, dst []Value) ([]Value, error) {
	base := len(dst)
	if schema == nil {
		return dst[:base], ErrSchemaMismatch
	}
	out, err := decodeRowDepth(src, schema, dst, 0, true)
	if err != nil {
		return dst[:base], err
	}
	return out, nil
}

func decodeRowDepth(src []byte, schema *Schema, dst []Value, depth int, allowTrailingDefaults bool) ([]Value, error) {
	if depth > MaxStructDepth {
		return dst, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrStructDepthExceeded)
	}
	hdr, err := parseHeader(src, len(schema.cols))
	if err != nil {
		return dst, err
	}
	if depth > 0 && hdr.hasToast {
		return dst, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrToastInStruct)
	}
	if !allowTrailingDefaults && hdr.colCount != len(schema.cols) {
		return dst, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrSchemaMismatch)
	}
	if err := validateOffsetsAndBitmaps(src, hdr); err != nil {
		return dst, err
	}

	for i, col := range schema.cols {
		cell, err := projectCellFromHeader(src, hdr, col, i)
		if err != nil {
			return dst, err
		}
		val, err := decodeCellDepth(cell, col, depth)
		if err != nil {
			return dst, err
		}
		dst = append(dst, val)
	}
	return dst, nil
}

// DecodeCell decodes a projected RawCell according to col.
func DecodeCell(cell RawCell, col ColumnSpec) (Value, error) {
	return decodeCellDepth(cell, col, 0)
}

func decodeCellDepth(cell RawCell, col ColumnSpec, depth int) (Value, error) {
	if cell.UsedDefault {
		if err := validateValueAgainstColumn(col, cell.Default, depth); err != nil {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
		return cell.Default.Clone(), nil
	}
	if cell.IsNull {
		if !col.Nullable {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrNullConstraint)
		}
		return NullValue(), nil
	}
	if cell.IsToast {
		if !col.Type.ToastEligible() {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrTypeMismatch)
		}
		ptr, err := DecodeToastPointer(cell.RawBytes)
		if err != nil {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
		val, err := ToastValue(col.Type, ptr)
		if err != nil {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
		return val, nil
	}

	raw := cell.RawBytes
	switch col.Type {
	case TypeBool:
		switch len(raw) {
		case 0:
			return BoolValue(false), nil
		case 1:
			switch raw[0] {
			case 0:
				return BoolValue(false), nil
			case 1:
				return BoolValue(true), nil
			default:
				return Value{}, ErrCorruptRecord
			}
		default:
			return Value{}, ErrCorruptRecord
		}
	case TypeInt:
		v, err := decodeCompactInt(raw)
		if err != nil {
			return Value{}, err
		}
		return IntValue(v), nil
	case TypeFloat:
		if len(raw) != 8 {
			return Value{}, ErrCorruptRecord
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(raw))
		return FloatValue(f), nil
	case TypeText:
		if !utf8.Valid(raw) {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrInvalidUTF8)
		}
		return TextValue(string(raw)), nil
	case TypeBlob:
		return BlobValue(raw), nil
	case TypeDate:
		switch len(raw) {
		case 0:
			return DateValue(0), nil
		case 4:
			return DateValue(int32(binary.LittleEndian.Uint32(raw))), nil
		default:
			return Value{}, ErrCorruptRecord
		}
	case TypeTime:
		if len(raw) > 8 {
			return Value{}, ErrCorruptRecord
		}
		var u uint64
		for i, b := range raw {
			u |= uint64(b) << (8 * i)
		}
		if u >= uint64(MaxTimeNanos) {
			return Value{}, ErrCorruptRecord
		}
		return Value{typ: TypeTime, i64: int64(u)}, nil
	case TypeTimestamp:
		if len(raw) != 12 {
			return Value{}, ErrCorruptRecord
		}
		sec := int64(binary.LittleEndian.Uint64(raw[0:8]))
		nsec := binary.LittleEndian.Uint32(raw[8:12])
		if nsec > MaxTimestampNanos {
			return Value{}, ErrCorruptRecord
		}
		return Value{typ: TypeTimestamp, i64: sec, u32: nsec}, nil
	case TypeUUID:
		if len(raw) != 16 {
			return Value{}, ErrCorruptRecord
		}
		var u [16]byte
		copy(u[:], raw)
		return UUIDValue(u), nil
	case TypeEnum:
		if len(raw) != 2 {
			return Value{}, ErrCorruptRecord
		}
		return EnumValue(int16(binary.LittleEndian.Uint16(raw))), nil
	case TypeJSON:
		if err := validateJSONBRootO1(raw); err != nil {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
		cloned := make([]byte, len(raw))
		copy(cloned, raw)
		return Value{typ: TypeJSON, bytes: cloned}, nil
	case TypeStruct:
		if depth+1 > MaxStructDepth {
			return Value{}, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrStructDepthExceeded)
		}
		if col.StructSchema == nil || len(raw) > MaxStructBytes {
			return Value{}, ErrCorruptRecord
		}
		fields, err := decodeRowDepth(
			raw,
			col.StructSchema,
			make([]Value, 0, len(col.StructSchema.cols)),
			depth+1,
			false,
		)
		if err != nil {
			return Value{}, err
		}
		return Value{typ: TypeStruct, fields: fields}, nil
	default:
		return Value{}, ErrCorruptRecord
	}
}

func decodeCompactInt(raw []byte) (int64, error) {
	switch len(raw) {
	case 0:
		return 0, nil
	case 1:
		return int64(int8(raw[0])), nil
	case 2:
		return int64(int16(binary.LittleEndian.Uint16(raw))), nil
	case 4:
		return int64(int32(binary.LittleEndian.Uint32(raw))), nil
	case 8:
		return int64(binary.LittleEndian.Uint64(raw)), nil
	default:
		return 0, ErrCorruptRecord
	}
}

// InspectToastPointers returns all TOAST pointers embedded in src.
func InspectToastPointers(src []byte, schema *Schema) ([]ToastColumn, error) {
	if schema == nil {
		return nil, ErrSchemaMismatch
	}
	hdr, err := parseHeader(src, len(schema.cols))
	if err != nil {
		return nil, err
	}
	if err := validateOffsetsAndBitmaps(src, hdr); err != nil {
		return nil, err
	}
	if !hdr.hasToast {
		return nil, nil
	}
	var out []ToastColumn
	for i := range hdr.colCount {
		byteIdx := i >> 3
		bitMask := byte(1) << (i & 7)
		if src[4+hdr.bitmapBytes+byteIdx]&bitMask == 0 {
			continue
		}
		col := schema.cols[i]
		if !col.Type.ToastEligible() {
			return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrTypeMismatch)
		}
		start := 0
		if i > 0 {
			prevPos := hdr.endOffStart + (i-1)*2
			start = int(binary.LittleEndian.Uint16(src[prevPos : prevPos+2]))
		}
		curPos := hdr.endOffStart + i*2
		end := int(binary.LittleEndian.Uint16(src[curPos : curPos+2]))
		ptr, err := DecodeToastPointer(src[hdr.payloadStart+start : hdr.payloadStart+end])
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
		if col.Type == TypeStruct && ptr.TotalByteLen > uint32(MaxStructBytes) {
			return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, ErrStructTooLarge)
		}
		out = append(out, ToastColumn{ColIdx: i, Pointer: ptr})
	}
	return out, nil
}

// ReplaceRawColumn replaces column colIdx in src with cell and appends the resulting row to dst.
func ReplaceRawColumn(dst, src []byte, schema *Schema, colIdx int, cell RawCell) ([]byte, error) {
	base := len(dst)
	if schema == nil {
		return dst[:base], ErrSchemaMismatch
	}
	if colIdx < 0 || colIdx >= len(schema.cols) {
		return dst[:base], ErrInvalidColumnIndex
	}
	hdr, err := parseHeader(src, len(schema.cols))
	if err != nil {
		return dst[:base], err
	}
	if err := validateOffsetsAndBitmaps(src, hdr); err != nil {
		return dst[:base], err
	}

	col := schema.cols[colIdx]
	if cell.Type == TypeNull {
		if !cell.IsNull {
			return dst[:base], ErrTypeMismatch
		}
	} else if cell.Type != col.Type {
		return dst[:base], ErrTypeMismatch
	}
	if cell.IsNull {
		if !col.Nullable {
			return dst[:base], ErrNullConstraint
		}
		if cell.IsToast {
			return dst[:base], ErrCorruptToast
		}
		if len(cell.RawBytes) != 0 {
			return dst[:base], ErrInvalidArgument
		}
		if cell.UsedDefault && !cell.Default.IsNull() {
			return dst[:base], ErrInvalidArgument
		}
	} else if cell.IsToast {
		if !col.Type.ToastEligible() {
			return dst[:base], ErrTypeMismatch
		}
		ptr, err := DecodeToastPointer(cell.RawBytes)
		if err != nil {
			return dst[:base], err
		}
		if col.Type == TypeStruct && ptr.TotalByteLen > uint32(MaxStructBytes) {
			return dst[:base], ErrStructTooLarge
		}
	} else if cell.UsedDefault {
		if err := validateValueAgainstColumn(col, cell.Default, 0); err != nil {
			return dst[:base], err
		}
		encodedRaw, err := encodeScalarOrComposite(nil, col, cell.Default, 0)
		if err != nil {
			return dst[:base], err
		}
		if len(encodedRaw) > MaxStructBytes {
			return dst[:base], fmt.Errorf(
				"%w: cell payload %d exceeds %d",
				ErrValueTooLarge,
				len(encodedRaw),
				MaxStructBytes,
			)
		}
		cell = RawCell{Type: col.Type, RawBytes: encodedRaw}
	} else {
		if len(cell.RawBytes) > MaxStructBytes {
			if col.Type == TypeStruct {
				return dst[:base], ErrStructTooLarge
			}
			return dst[:base], fmt.Errorf(
				"%w: cell payload %d exceeds %d",
				ErrValueTooLarge,
				len(cell.RawBytes),
				MaxStructBytes,
			)
		}
		if _, err := decodeCellDepth(RawCell{Type: col.Type, RawBytes: cell.RawBytes}, col, 0); err != nil {
			return dst[:base], err
		}
	}

	// If colIdx is within stored columns and no trailing defaults need materialization,
	// splice raw bytes directly without decoding any untouched columns.
	if colIdx < hdr.colCount {
		return spliceStoredColumn(dst, src, hdr, colIdx, cell)
	}

	// Replacing a trailing ALTER TABLE ADD COLUMN column materializes intermediate defaults.
	vals, err := DecodeRow(src, schema, make([]Value, 0, len(schema.cols)))
	if err != nil {
		return dst[:base], err
	}
	if cell.IsNull {
		vals[colIdx] = NullValue()
	} else if cell.IsToast {
		ptr, err := DecodeToastPointer(cell.RawBytes)
		if err != nil {
			return dst[:base], err
		}
		tv, err := ToastValue(col.Type, ptr)
		if err != nil {
			return dst[:base], err
		}
		vals[colIdx] = tv
	} else {
		v, err := decodeCellDepth(RawCell{Type: col.Type, RawBytes: cell.RawBytes}, col, 0)
		if err != nil {
			return dst[:base], err
		}
		vals[colIdx] = v
	}
	return EncodeRow(dst, schema, vals)
}

func spliceStoredColumn(dst, src []byte, hdr rowHeader, colIdx int, cell RawCell) ([]byte, error) {
	base := len(dst)
	oldStart := 0
	if colIdx > 0 {
		prevPos := hdr.endOffStart + (colIdx-1)*2
		oldStart = int(binary.LittleEndian.Uint16(src[prevPos : prevPos+2]))
	}
	curPos := hdr.endOffStart + colIdx*2
	oldEnd := int(binary.LittleEndian.Uint16(src[curPos : curPos+2]))
	oldLen := oldEnd - oldStart

	newLen := len(cell.RawBytes)
	if cell.IsNull {
		newLen = 0
	}
	newTotalPayload := hdr.totalPayload - oldLen + newLen
	if newTotalPayload > MaxStructBytes {
		return dst[:base], fmt.Errorf(
			"%w: inline row payload %d exceeds %d",
			ErrValueTooLarge,
			newTotalPayload,
			MaxStructBytes,
		)
	}

	// Determine whether the resulting row has any TOASTed column.
	byteIdx := colIdx >> 3
	bitMask := byte(1) << (colIdx & 7)
	newHasToast := cell.IsToast
	if !newHasToast && hdr.hasToast {
		for k := range hdr.bitmapBytes {
			b := src[4+hdr.bitmapBytes+k]
			if k == byteIdx {
				b &^= bitMask
			}
			if b != 0 {
				newHasToast = true
				break
			}
		}
	}

	newEndOffStart := 4 + hdr.bitmapBytes
	if newHasToast {
		newEndOffStart += hdr.bitmapBytes
	}
	newPayloadStart := newEndOffStart + hdr.colCount*2
	totalRowLen := newPayloadStart + newTotalPayload

	out := make([]byte, len(dst)+totalRowLen)
	copy(out, dst)
	row := out[len(dst):]

	row[0] = RowFormatVersion
	if newHasToast {
		row[1] = FlagHasToast
	}
	binary.LittleEndian.PutUint16(row[2:4], uint16(hdr.colCount))

	// Copy and update NullBitmap.
	copy(row[4:4+hdr.bitmapBytes], src[4:4+hdr.bitmapBytes])
	if cell.IsNull {
		row[4+byteIdx] |= bitMask
	} else {
		row[4+byteIdx] &^= bitMask
	}

	// Copy and update ToastBitmap if needed.
	if newHasToast {
		if hdr.hasToast {
			copy(row[4+hdr.bitmapBytes:4+2*hdr.bitmapBytes], src[4+hdr.bitmapBytes:4+2*hdr.bitmapBytes])
		}
		if cell.IsToast {
			row[4+hdr.bitmapBytes+byteIdx] |= bitMask
		} else {
			row[4+hdr.bitmapBytes+byteIdx] &^= bitMask
		}
	}

	// Write EndOffsets adjusting colIdx..colCount-1 by delta.
	delta := newLen - oldLen
	for i := range hdr.colCount {
		oldOff := int(binary.LittleEndian.Uint16(src[hdr.endOffStart+i*2 : hdr.endOffStart+(i+1)*2]))
		if i >= colIdx {
			oldOff += delta
		}
		binary.LittleEndian.PutUint16(row[newEndOffStart+i*2:newEndOffStart+(i+1)*2], uint16(oldOff))
	}

	// Copy payload segments: prefix, replaced cell, suffix.
	p := row[newPayloadStart:]
	copy(p[:oldStart], src[hdr.payloadStart:hdr.payloadStart+oldStart])
	if newLen > 0 {
		copy(p[oldStart:oldStart+newLen], cell.RawBytes)
	}
	copy(p[oldStart+newLen:], src[hdr.payloadStart+oldEnd:])

	return out, nil
}
