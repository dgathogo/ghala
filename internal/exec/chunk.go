package exec

import (
	"fmt"
	"math"
	"unicode/utf8"

	"ghala.dev/internal/record"
)

// ColumnType describes the physical type and optional enum/struct metadata of a Vector column.
type ColumnType struct {
	Type         record.Type
	Nullable     bool
	EnumID       int
	StructFields []ColumnType
}

// Equal reports whether ct and other describe the same column layout.
func (ct ColumnType) Equal(other ColumnType) bool {
	if ct.Type != other.Type || ct.EnumID != other.EnumID || len(ct.StructFields) != len(other.StructFields) {
		return false
	}
	for i := range ct.StructFields {
		if !ct.StructFields[i].Equal(other.StructFields[i]) {
			return false
		}
	}
	return true
}

func (ct ColumnType) clone() ColumnType {
	out := ct
	if len(ct.StructFields) > 0 {
		out.StructFields = make([]ColumnType, len(ct.StructFields))
		for i := range ct.StructFields {
			out.StructFields[i] = ct.StructFields[i].clone()
		}
	}
	return out
}

// ColumnTypesFromSchema converts a record.Schema into a slice of ColumnType.
func ColumnTypesFromSchema(s *record.Schema) []ColumnType {
	if s == nil {
		return nil
	}
	cols := make([]ColumnType, s.NumColumns())
	for i := range cols {
		spec := s.Column(i)
		ct := ColumnType{
			Type:     spec.Type,
			Nullable: spec.Nullable,
			EnumID:   spec.EnumID,
		}
		if spec.StructSchema != nil {
			ct.StructFields = ColumnTypesFromSchema(spec.StructSchema)
		}
		cols[i] = ct
	}
	return cols
}

// Vector stores columnar unboxed values for a single ColumnType.
type Vector struct {
	colType       ColumnType
	length        int
	capacity      int
	allValid      bool
	validBits     []uint64
	validCapWords int
	ints          []int64
	nanos         []uint32
	floats        []float64
	bools         []bool
	data          []byte
	dataCap       int
	offsets       []uint32
	offsetsCap    int
	children      []*Vector
	mem           *MemoryAccount
	reservedBytes int64
}

// NewVector allocates a standalone columnar Vector with initial capacity cap.
func NewVector(colType ColumnType, cap int) *Vector {
	v, err := newVector(colType, cap, nil)
	if err != nil {
		panic(err)
	}
	return v
}

// NewVectorWithMemory allocates a columnar Vector tracked under mem.
func NewVectorWithMemory(colType ColumnType, cap int, mem *MemoryAccount) (*Vector, error) {
	return newVector(colType, cap, mem)
}

func newVector(colType ColumnType, cap int, mem *MemoryAccount) (*Vector, error) {
	if !colType.Type.ValidColumnType() {
		return nil, fmt.Errorf("%w: invalid vector column type %v", ErrInvalidArgument, colType.Type)
	}
	if cap < 0 {
		cap = 0
	}
	if cap > math.MaxInt32/16 {
		return nil, fmt.Errorf("%w: vector capacity %d overflows arena bounds", ErrInvalidArgument, cap)
	}
	v := &Vector{
		colType:  colType.clone(),
		capacity: cap,
		allValid: true,
		mem:      mem,
	}
	switch colType.Type {
	case record.TypeText, record.TypeBlob, record.TypeJSON:
		v.offsetsCap = cap + 1
		v.dataCap = cap * 16
	case record.TypeUUID:
		v.dataCap = cap * 16
	}
	if colType.Type == record.TypeStruct {
		if len(colType.StructFields) == 0 {
			return nil, fmt.Errorf("%w: empty struct fields", ErrInvalidArgument)
		}
		v.children = make([]*Vector, len(colType.StructFields))
		for i, field := range colType.StructFields {
			child, err := newVector(field, cap, mem)
			if err != nil {
				for j := range i {
					v.children[j].Close()
				}
				return nil, err
			}
			v.children[i] = child
		}
	}
	if err := v.reserveProjected(v.ownEstimatedBytes()); err != nil {
		for _, child := range v.children {
			child.Close()
		}
		return nil, err
	}
	v.allocStorage(cap, v.dataCap)
	return v, nil
}

func (v *Vector) allocStorage(cap, dataCap int) {
	switch v.colType.Type {
	case record.TypeBool:
		v.bools = make([]bool, 0, cap)
	case record.TypeInt, record.TypeDate, record.TypeTime, record.TypeEnum:
		v.ints = make([]int64, 0, cap)
	case record.TypeTimestamp:
		v.ints = make([]int64, 0, cap)
		v.nanos = make([]uint32, 0, cap)
	case record.TypeFloat:
		v.floats = make([]float64, 0, cap)
	case record.TypeUUID:
		v.data = make([]byte, 0, dataCap)
	case record.TypeText, record.TypeBlob, record.TypeJSON:
		v.offsets = make([]uint32, 1, cap+1)
		v.offsets[0] = 0
		v.data = make([]byte, 0, dataCap)
	}
}

func (v *Vector) reserveProjected(newBytes int64) error {
	if v.mem == nil {
		return nil
	}
	if err := v.mem.Reallocate(v.reservedBytes, newBytes); err != nil {
		return err
	}
	v.reservedBytes = newBytes
	return nil
}

func estimateFixedElemBytes(t record.Type) int64 {
	switch t {
	case record.TypeBool:
		return 1
	case record.TypeInt, record.TypeDate, record.TypeTime, record.TypeEnum, record.TypeFloat:
		return 8
	case record.TypeTimestamp:
		return 12
	default:
		return 0
	}
}

func (v *Vector) ownEstimatedBytes() int64 {
	return int64(v.validCapWords)*8 + int64(v.capacity)*estimateFixedElemBytes(v.colType.Type) +
		int64(v.dataCap) + int64(v.offsetsCap)*4
}

// EstimatedBytes returns the heap bytes accounted for v's backing buffers.
func (v *Vector) EstimatedBytes() int64 {
	if v == nil {
		return 0
	}
	total := v.ownEstimatedBytes()
	for _, child := range v.children {
		total += child.EstimatedBytes()
	}
	return total
}

// Len returns the number of rows currently stored in v.
func (v *Vector) Len() int { return v.length }

// Cap returns the current row capacity of v.
func (v *Vector) Cap() int { return v.capacity }

// Type returns the record.Type of v.
func (v *Vector) Type() record.Type { return v.colType.Type }

// ColumnType returns the ColumnType descriptor of v.
func (v *Vector) ColumnType() ColumnType { return v.colType }

// Ints returns the underlying int64 slice for TypeInt, TypeDate, TypeTime, TypeEnum, or TypeTimestamp seconds.
func (v *Vector) Ints() []int64 { return v.ints }

// Nanos returns the underlying nanosecond slice for TypeTimestamp.
func (v *Vector) Nanos() []uint32 { return v.nanos }

// Floats returns the underlying float64 slice for TypeFloat.
func (v *Vector) Floats() []float64 { return v.floats }

// Bools returns the underlying bool slice for TypeBool.
func (v *Vector) Bools() []bool { return v.bools }

// BytesAt returns a borrowed slice of row's payload for TypeText, TypeBlob, TypeJSON, or TypeUUID.
func (v *Vector) BytesAt(row int) []byte {
	if row < 0 || row >= v.length || v.IsNull(row) {
		return nil
	}
	if v.colType.Type == record.TypeUUID {
		start := row * 16
		end := start + 16
		return v.data[start:end:end]
	}
	if v.colType.Type == record.TypeText || v.colType.Type == record.TypeBlob || v.colType.Type == record.TypeJSON {
		start := v.offsets[row]
		end := v.offsets[row+1]
		return v.data[start:end:end]
	}
	return nil
}

// Child returns the nested field vector at idx for TypeStruct.
func (v *Vector) Child(idx int) *Vector {
	return v.children[idx]
}

// NumChildren returns the number of nested field vectors for TypeStruct.
func (v *Vector) NumChildren() int {
	return len(v.children)
}

// IsNull reports whether row is SQL NULL.
func (v *Vector) IsNull(row int) bool {
	if row < 0 || row >= v.length {
		return true
	}
	if v.allValid {
		return false
	}
	return v.validBits[row>>6]&(uint64(1)<<(row&63)) == 0
}

func (v *Vector) ensureValidBitmapFor(rowCount int) error {
	needWords := (max(v.capacity, rowCount) + 63) / 64
	activeWords := (rowCount + 63) / 64
	if needWords <= v.validCapWords && len(v.validBits) >= activeWords {
		return nil
	}
	oldWords := v.validCapWords
	newCapWords := oldWords
	if needWords > oldWords {
		newCapWords = max(needWords, oldWords*2)
		if v.mem != nil {
			delta := int64(newCapWords-oldWords) * 8
			if err := v.reserveProjected(v.reservedBytes + delta); err != nil {
				return err
			}
		}
	}
	if newCapWords > cap(v.validBits) {
		grown := make([]uint64, activeWords, newCapWords)
		copy(grown, v.validBits)
		v.validBits = grown
		v.validCapWords = newCapWords
	} else {
		oldLen := len(v.validBits)
		v.validBits = v.validBits[:activeWords]
		for i := oldLen; i < len(v.validBits); i++ {
			v.validBits[i] = ^uint64(0)
		}
	}
	return nil
}

func (v *Vector) setValidityBit(row int, valid bool) error {
	if valid && v.allValid {
		return nil
	}
	wasAllValid := v.allValid
	if err := v.ensureValidBitmapFor(max(v.length, row+1)); err != nil {
		return err
	}
	if wasAllValid {
		for i := range v.validBits {
			v.validBits[i] = ^uint64(0)
		}
		v.allValid = false
	}
	word, mask := row>>6, uint64(1)<<(row&63)
	if valid {
		v.validBits[word] |= mask
	} else {
		v.validBits[word] &^= mask
	}
	return nil
}

func (v *Vector) projectedBytesForGrow(newCap, newDataCap, newValidWords int) int64 {
	total := int64(newValidWords)*8 + int64(newCap)*estimateFixedElemBytes(v.colType.Type)
	total += int64(newDataCap)
	if v.colType.Type == record.TypeText || v.colType.Type == record.TypeBlob || v.colType.Type == record.TypeJSON {
		total += int64(newCap+1) * 4
	}
	return total
}

func (v *Vector) ensureRowCapacity(needRows, extraBytes int) error {
	growRows := needRows > v.capacity
	var growData bool
	switch v.colType.Type {
	case record.TypeText, record.TypeBlob, record.TypeJSON:
		if uint64(len(v.data))+uint64(extraBytes) > math.MaxUint32 {
			return fmt.Errorf("%w: vector byte arena exceeds 4 GiB", record.ErrValueTooLarge)
		}
		growData = len(v.data)+extraBytes > v.dataCap
	case record.TypeUUID:
		if needRows > math.MaxInt32/16 {
			return fmt.Errorf("%w: uuid vector capacity overflows", record.ErrValueTooLarge)
		}
		growData = needRows*16 > v.dataCap
	}
	if !growRows && !growData && (v.allValid || (needRows+63)/64 <= v.validCapWords) {
		return nil
	}

	newCap := v.capacity
	if growRows {
		newCap = max(needRows, max(v.capacity*2, 16))
	}
	newDataCap := v.dataCap
	if growData {
		if v.colType.Type == record.TypeUUID {
			newDataCap = newCap * 16
		} else {
			needBytes := len(v.data) + extraBytes
			newDataCap = max(needBytes, max(v.dataCap*2, 64))
		}
	}
	newValidWords := v.validCapWords
	if !v.allValid && (newCap+63)/64 > newValidWords {
		newValidWords = (newCap + 63) / 64
	}

	if v.mem != nil {
		proj := v.projectedBytesForGrow(newCap, newDataCap, newValidWords)
		if err := v.reserveProjected(proj); err != nil {
			return err
		}
	}

	v.applyGrow(newCap, newDataCap, newValidWords)
	return nil
}

func (v *Vector) applyGrow(newCap, newDataCap, newValidWords int) {
	if newValidWords > v.validCapWords {
		grown := make([]uint64, len(v.validBits), newValidWords)
		copy(grown, v.validBits)
		v.validBits = grown
		v.validCapWords = newValidWords
	}
	if newCap > v.capacity {
		switch v.colType.Type {
		case record.TypeBool:
			grown := make([]bool, len(v.bools), newCap)
			copy(grown, v.bools)
			v.bools = grown
		case record.TypeInt, record.TypeDate, record.TypeTime, record.TypeEnum:
			grown := make([]int64, len(v.ints), newCap)
			copy(grown, v.ints)
			v.ints = grown
		case record.TypeTimestamp:
			grownS := make([]int64, len(v.ints), newCap)
			copy(grownS, v.ints)
			v.ints = grownS
			grownN := make([]uint32, len(v.nanos), newCap)
			copy(grownN, v.nanos)
			v.nanos = grownN
		case record.TypeFloat:
			grown := make([]float64, len(v.floats), newCap)
			copy(grown, v.floats)
			v.floats = grown
		case record.TypeText, record.TypeBlob, record.TypeJSON:
			grownOff := make([]uint32, len(v.offsets), newCap+1)
			copy(grownOff, v.offsets)
			v.offsets = grownOff
			v.offsetsCap = newCap + 1
		}
		v.capacity = newCap
	}
	if newDataCap > v.dataCap {
		grownData := make([]byte, len(v.data), newDataCap)
		copy(grownData, v.data)
		v.data = grownData
		v.dataCap = newDataCap
	}
}

func validateVectorValue(colType ColumnType, val record.Value) (int, error) {
	if val.IsToast() {
		return 0, fmt.Errorf("%w: TOAST value must be detoasted before vector storage", record.ErrInvalidArgument)
	}
	if val.IsNull() {
		return 0, nil
	}
	if val.Type() != colType.Type {
		return 0, fmt.Errorf("%w: got %s, want %s", record.ErrTypeMismatch, val.Type(), colType.Type)
	}
	switch colType.Type {
	case record.TypeText:
		s := val.Text()
		if !utf8.ValidString(s) {
			return 0, record.ErrInvalidUTF8
		}
		return len(s), nil
	case record.TypeBlob, record.TypeJSON:
		return len(val.Bytes()), nil
	case record.TypeTime:
		if val.TimeNanos() < 0 || val.TimeNanos() >= record.MaxTimeNanos {
			return 0, record.ErrValueOutOfRange
		}
	case record.TypeTimestamp:
		if _, nsec := val.Timestamp(); nsec > record.MaxTimestampNanos {
			return 0, record.ErrValueOutOfRange
		}
	case record.TypeStruct:
		fields := val.StructFields()
		if len(fields) != len(colType.StructFields) {
			return 0, fmt.Errorf(
				"%w: struct field count %d != %d",
				record.ErrSchemaMismatch,
				len(fields),
				len(colType.StructFields),
			)
		}
		for i := range fields {
			if _, err := validateVectorValue(colType.StructFields[i], fields[i]); err != nil {
				return 0, err
			}
		}
	}
	return 0, nil
}

// AppendValue appends val to v, growing capacity as needed.
func (v *Vector) AppendValue(val record.Value) error {
	extraBytes, err := validateVectorValue(v.colType, val)
	if err != nil {
		return err
	}
	if v.colType.Type == record.TypeStruct {
		return v.appendStructValue(val)
	}
	if err := v.ensureRowCapacity(v.length+1, extraBytes); err != nil {
		return err
	}
	row := v.length
	if err := v.setValidityBit(row, !val.IsNull()); err != nil {
		return err
	}
	v.appendSlot(val)
	v.length++
	return nil
}

func (v *Vector) appendStructValue(val record.Value) error {
	prevLen := v.length
	if err := v.ensureRowCapacity(prevLen+1, 0); err != nil {
		return err
	}
	if err := v.setValidityBit(prevLen, !val.IsNull()); err != nil {
		return err
	}
	if val.IsNull() {
		for i, child := range v.children {
			if err := child.AppendValue(record.NullValue()); err != nil {
				v.rollbackChildren(i, prevLen)
				return err
			}
		}
	} else {
		fields := val.StructFields()
		for i, child := range v.children {
			if err := child.AppendValue(fields[i]); err != nil {
				v.rollbackChildren(i, prevLen)
				return err
			}
		}
	}
	v.length++
	return nil
}

func (v *Vector) rollbackChildren(count, prevLen int) {
	for i := range count {
		v.children[i].truncate(prevLen)
	}
}

func (v *Vector) appendSlot(val record.Value) {
	isNull := val.IsNull()
	switch v.colType.Type {
	case record.TypeBool:
		v.bools = append(v.bools, !isNull && val.Bool())
	case record.TypeInt:
		var x int64
		if !isNull {
			x = val.Int64()
		}
		v.ints = append(v.ints, x)
	case record.TypeFloat:
		var f float64
		if !isNull {
			f = canonicalFloat(val.Float64())
		}
		v.floats = append(v.floats, f)
	case record.TypeDate:
		var d int64
		if !isNull {
			d = int64(val.DateDays())
		}
		v.ints = append(v.ints, d)
	case record.TypeTime:
		var t int64
		if !isNull {
			t = val.TimeNanos()
		}
		v.ints = append(v.ints, t)
	case record.TypeTimestamp:
		var sec int64
		var nsec uint32
		if !isNull {
			sec, nsec = val.Timestamp()
		}
		v.ints = append(v.ints, sec)
		v.nanos = append(v.nanos, nsec)
	case record.TypeEnum:
		var e int64
		if !isNull {
			e = int64(val.Enum())
		}
		v.ints = append(v.ints, e)
	case record.TypeUUID:
		if isNull {
			var zero [16]byte
			v.data = append(v.data, zero[:]...)
		} else {
			u := val.UUID()
			v.data = append(v.data, u[:]...)
		}
	case record.TypeText:
		if !isNull {
			v.data = append(v.data, val.Text()...)
		}
		v.offsets = append(v.offsets, uint32(len(v.data)))
	case record.TypeBlob, record.TypeJSON:
		if !isNull {
			v.data = append(v.data, val.Bytes()...)
		}
		v.offsets = append(v.offsets, uint32(len(v.data)))
	}
}

func canonicalFloat(f float64) float64 {
	if math.IsNaN(f) {
		return math.Float64frombits(record.CanonicalNaNBits)
	}
	if f == 0 {
		return 0
	}
	return f
}

// GetValue returns the decoded record.Value at row.
func (v *Vector) GetValue(row int) record.Value {
	if row < 0 || row >= v.length {
		panic("exec: vector row index out of bounds")
	}
	if v.IsNull(row) {
		return record.NullValue()
	}
	switch v.colType.Type {
	case record.TypeBool:
		return record.BoolValue(v.bools[row])
	case record.TypeInt:
		return record.IntValue(v.ints[row])
	case record.TypeFloat:
		return record.FloatValue(v.floats[row])
	case record.TypeText:
		return record.TextValue(string(v.data[v.offsets[row]:v.offsets[row+1]]))
	case record.TypeBlob:
		return record.BlobValue(v.data[v.offsets[row]:v.offsets[row+1]])
	case record.TypeDate:
		return record.DateValue(int32(v.ints[row]))
	case record.TypeTime:
		val, err := record.TimeValue(v.ints[row])
		if err != nil {
			panic(err)
		}
		return val
	case record.TypeTimestamp:
		val, err := record.TimestampValue(v.ints[row], v.nanos[row])
		if err != nil {
			panic(err)
		}
		return val
	case record.TypeUUID:
		var u [16]byte
		start := row * 16
		copy(u[:], v.data[start:start+16])
		return record.UUIDValue(u)
	case record.TypeEnum:
		return record.EnumValue(int16(v.ints[row]))
	case record.TypeJSON:
		val, err := record.JSONBValue(v.data[v.offsets[row]:v.offsets[row+1]])
		if err != nil {
			panic(err)
		}
		return val
	case record.TypeStruct:
		fields := make([]record.Value, len(v.children))
		for i, child := range v.children {
			fields[i] = child.GetValue(row)
		}
		return record.StructValue(fields)
	default:
		return record.NullValue()
	}
}

// SetValue overwrites row with val.
func (v *Vector) SetValue(row int, val record.Value) error {
	if row < 0 || row >= v.length {
		return ErrRowOutOfBounds
	}
	if _, err := validateVectorValue(v.colType, val); err != nil {
		return err
	}
	if v.colType.Type == record.TypeStruct {
		return v.setStructValue(row, val)
	}
	if v.colType.Type == record.TypeText || v.colType.Type == record.TypeBlob || v.colType.Type == record.TypeJSON {
		return v.setVarBytesValue(row, val)
	}
	if err := v.setValidityBit(row, !val.IsNull()); err != nil {
		return err
	}
	if val.IsNull() {
		return nil
	}
	switch v.colType.Type {
	case record.TypeBool:
		v.bools[row] = val.Bool()
	case record.TypeInt:
		v.ints[row] = val.Int64()
	case record.TypeFloat:
		v.floats[row] = canonicalFloat(val.Float64())
	case record.TypeDate:
		v.ints[row] = int64(val.DateDays())
	case record.TypeTime:
		v.ints[row] = val.TimeNanos()
	case record.TypeTimestamp:
		v.ints[row], v.nanos[row] = val.Timestamp()
	case record.TypeEnum:
		v.ints[row] = int64(val.Enum())
	case record.TypeUUID:
		u := val.UUID()
		copy(v.data[row*16:row*16+16], u[:])
	}
	return nil
}

func (v *Vector) setStructValue(row int, val record.Value) error {
	wasValid := !v.IsNull(row)
	wasAllValid := v.allValid
	var prevFields []record.Value
	if len(v.children) > 0 {
		prevFields = make([]record.Value, len(v.children))
		for i, child := range v.children {
			prevFields[i] = child.GetValue(row)
		}
	}
	rollback := func(mutatedChildren int) {
		for i := range mutatedChildren {
			_ = v.children[i].SetValue(row, prevFields[i])
		}
		if wasAllValid {
			v.allValid = true
			v.validBits = v.validBits[:0]
		} else {
			_ = v.setValidityBit(row, wasValid)
		}
	}

	if err := v.setValidityBit(row, !val.IsNull()); err != nil {
		return err
	}
	if val.IsNull() {
		for i, child := range v.children {
			if err := child.SetValue(row, record.NullValue()); err != nil {
				rollback(i)
				return err
			}
		}
		return nil
	}
	fields := val.StructFields()
	for i, child := range v.children {
		if err := child.SetValue(row, fields[i]); err != nil {
			rollback(i)
			return err
		}
	}
	return nil
}

func (v *Vector) setVarBytesValue(row int, val record.Value) error {
	var newLen int
	if !val.IsNull() {
		if v.colType.Type == record.TypeText {
			newLen = len(val.Text())
		} else {
			newLen = len(val.Bytes())
		}
	}
	start := int(v.offsets[row])
	end := int(v.offsets[row+1])
	oldLen := end - start
	delta := newLen - oldLen
	if delta > 0 {
		if err := v.ensureRowCapacity(v.length, delta); err != nil {
			return err
		}
	}
	if err := v.setValidityBit(row, !val.IsNull()); err != nil {
		return err
	}
	if delta != 0 {
		tailLen := len(v.data) - end
		if delta > 0 {
			v.data = v.data[:len(v.data)+delta]
			copy(v.data[start+newLen:start+newLen+tailLen], v.data[end:end+tailLen])
		} else {
			copy(v.data[start+newLen:start+newLen+tailLen], v.data[end:end+tailLen])
			v.data = v.data[:len(v.data)+delta]
		}
		for i := row + 1; i < len(v.offsets); i++ {
			v.offsets[i] = uint32(int(v.offsets[i]) + delta)
		}
	}
	if newLen > 0 {
		if v.colType.Type == record.TypeText {
			copy(v.data[start:start+newLen], val.Text())
		} else {
			copy(v.data[start:start+newLen], val.Bytes())
		}
	}
	return nil
}

// CopyRowTo copies row directly into dst without Value boxing allocations.
func (v *Vector) CopyRowTo(row int, dst *Vector) error {
	if row < 0 || row >= v.length {
		return ErrRowOutOfBounds
	}
	if dst == nil || !v.colType.Equal(dst.colType) {
		return fmt.Errorf("%w: destination vector type mismatch", record.ErrTypeMismatch)
	}
	if v.IsNull(row) {
		return dst.AppendNull()
	}
	switch v.colType.Type {
	case record.TypeBool:
		if err := dst.ensureRowCapacity(dst.length+1, 0); err != nil {
			return err
		}
		if err := dst.setValidityBit(dst.length, true); err != nil {
			return err
		}
		dst.bools = append(dst.bools, v.bools[row])
		dst.length++
	case record.TypeInt, record.TypeDate, record.TypeTime, record.TypeEnum:
		if err := dst.ensureRowCapacity(dst.length+1, 0); err != nil {
			return err
		}
		if err := dst.setValidityBit(dst.length, true); err != nil {
			return err
		}
		dst.ints = append(dst.ints, v.ints[row])
		dst.length++
	case record.TypeTimestamp:
		if err := dst.ensureRowCapacity(dst.length+1, 0); err != nil {
			return err
		}
		if err := dst.setValidityBit(dst.length, true); err != nil {
			return err
		}
		dst.ints = append(dst.ints, v.ints[row])
		dst.nanos = append(dst.nanos, v.nanos[row])
		dst.length++
	case record.TypeFloat:
		if err := dst.ensureRowCapacity(dst.length+1, 0); err != nil {
			return err
		}
		if err := dst.setValidityBit(dst.length, true); err != nil {
			return err
		}
		dst.floats = append(dst.floats, v.floats[row])
		dst.length++
	case record.TypeUUID:
		if err := dst.ensureRowCapacity(dst.length+1, 0); err != nil {
			return err
		}
		if err := dst.setValidityBit(dst.length, true); err != nil {
			return err
		}
		start := row * 16
		dst.data = append(dst.data, v.data[start:start+16]...)
		dst.length++
	case record.TypeText, record.TypeBlob, record.TypeJSON:
		srcBytes := v.data[v.offsets[row]:v.offsets[row+1]]
		if err := dst.ensureRowCapacity(dst.length+1, len(srcBytes)); err != nil {
			return err
		}
		if err := dst.setValidityBit(dst.length, true); err != nil {
			return err
		}
		dst.data = append(dst.data, srcBytes...)
		dst.offsets = append(dst.offsets, uint32(len(dst.data)))
		dst.length++
	case record.TypeStruct:
		prevLen := dst.length
		if err := dst.ensureRowCapacity(prevLen+1, 0); err != nil {
			return err
		}
		if err := dst.setValidityBit(prevLen, true); err != nil {
			return err
		}
		for i := range v.children {
			if err := v.children[i].CopyRowTo(row, dst.children[i]); err != nil {
				dst.rollbackChildren(i, prevLen)
				return err
			}
		}
		dst.length++
	}
	return nil
}

// AppendNull appends a SQL NULL to v without allocating a record.Value box.
func (v *Vector) AppendNull() error {
	if v.colType.Type == record.TypeStruct {
		return v.appendStructValue(record.NullValue())
	}
	if err := v.ensureRowCapacity(v.length+1, 0); err != nil {
		return err
	}
	if err := v.setValidityBit(v.length, false); err != nil {
		return err
	}
	v.appendSlot(record.NullValue())
	v.length++
	return nil
}

// appendRawVarBytes appends pre-validated raw bytes to a TypeText, TypeBlob, or
// TypeJSON vector without string conversion or re-validation.
func (v *Vector) appendRawVarBytes(b []byte) error {
	if err := v.ensureRowCapacity(v.length+1, len(b)); err != nil {
		return err
	}
	if err := v.setValidityBit(v.length, true); err != nil {
		return err
	}
	v.data = append(v.data, b...)
	v.offsets = append(v.offsets, uint32(len(v.data)))
	v.length++
	return nil
}

func (v *Vector) truncate(n int) {
	if n >= v.length {
		return
	}
	v.length = n
	if !v.allValid {
		v.validBits = v.validBits[:(n+63)/64]
	}
	switch v.colType.Type {
	case record.TypeBool:
		v.bools = v.bools[:n]
	case record.TypeInt, record.TypeDate, record.TypeTime, record.TypeEnum:
		v.ints = v.ints[:n]
	case record.TypeTimestamp:
		v.ints = v.ints[:n]
		v.nanos = v.nanos[:n]
	case record.TypeFloat:
		v.floats = v.floats[:n]
	case record.TypeUUID:
		v.data = v.data[:n*16]
	case record.TypeText, record.TypeBlob, record.TypeJSON:
		v.offsets = v.offsets[:n+1]
		v.data = v.data[:v.offsets[n]]
	case record.TypeStruct:
		for _, child := range v.children {
			child.truncate(n)
		}
	}
}

// Reset clears v's logical length to 0 while retaining backing capacity for 0-alloc reuse.
func (v *Vector) Reset() {
	v.length = 0
	v.allValid = true
	v.validBits = v.validBits[:0]
	v.ints = v.ints[:0]
	v.nanos = v.nanos[:0]
	v.floats = v.floats[:0]
	v.bools = v.bools[:0]
	v.data = v.data[:0]
	if len(v.offsets) > 0 {
		v.offsets = v.offsets[:1]
		v.offsets[0] = 0
	}
	for _, child := range v.children {
		child.Reset()
	}
}

// Close releases any MemoryAccount reservation held by v.
func (v *Vector) Close() {
	if v == nil {
		return
	}
	for _, child := range v.children {
		child.Close()
	}
	if v.mem != nil && v.reservedBytes > 0 {
		v.mem.Release(v.reservedBytes)
		v.reservedBytes = 0
	}
}

// Chunk holds a columnar batch of equal-length Vectors with an optional selection vector.
type Chunk struct {
	Cols          []*Vector
	Len           int
	Sel           []uint32
	HasSel        bool
	selCap        int
	mem           *MemoryAccount
	reservedBytes int64
}

// NewChunk allocates a standalone Chunk with columns matching types and initial capacity cap.
func NewChunk(types []ColumnType, cap int) *Chunk {
	c, err := newChunk(types, cap, nil)
	if err != nil {
		panic(err)
	}
	return c
}

// NewChunkWithMemory allocates a Chunk whose backing buffers are reserved from mem.
func NewChunkWithMemory(types []ColumnType, cap int, mem *MemoryAccount) (*Chunk, error) {
	return newChunk(types, cap, mem)
}

func newChunk(types []ColumnType, cap int, mem *MemoryAccount) (*Chunk, error) {
	if cap < 0 {
		cap = 0
	}
	if cap > math.MaxInt32/16 {
		return nil, fmt.Errorf("%w: vector capacity %d overflows arena bounds", ErrInvalidArgument, cap)
	}
	cols := make([]*Vector, len(types))
	for i, ct := range types {
		vec, err := newVector(ct, cap, mem)
		if err != nil {
			for j := range i {
				cols[j].Close()
			}
			return nil, err
		}
		cols[i] = vec
	}
	c := &Chunk{
		Cols: cols,
		mem:  mem,
	}
	if cap > 0 {
		if mem != nil {
			if err := mem.Reserve(int64(cap) * 4); err != nil {
				c.Close()
				return nil, err
			}
			c.reservedBytes = int64(cap) * 4
		}
		c.Sel = make([]uint32, 0, cap)
		c.selCap = cap
	}
	return c, nil
}

// LogicalLen returns len(Sel) when HasSel is true, otherwise Len.
func (c *Chunk) LogicalLen() int {
	if c.HasSel {
		return len(c.Sel)
	}
	return c.Len
}

// RowIndex maps logical index i to physical row index.
func (c *Chunk) RowIndex(i int) int {
	if c.HasSel {
		return int(c.Sel[i])
	}
	return i
}

// SetSelection replaces c's selection vector with sel, reusing capacity when possible.
func (c *Chunk) SetSelection(sel []uint32) error {
	if c.Len < 0 {
		return ErrRowOutOfBounds
	}
	for _, idx := range sel {
		if uint64(idx) >= uint64(c.Len) {
			return ErrRowOutOfBounds
		}
	}
	if len(sel) > math.MaxInt/4 {
		return fmt.Errorf("%w: selection length overflows", ErrInvalidArgument)
	}
	if len(sel) > c.selCap {
		newCap := max(len(sel), max(c.selCap*2, 16))
		if c.mem != nil {
			newBytes := int64(newCap) * 4
			if err := c.mem.Reallocate(c.reservedBytes, newBytes); err != nil {
				return err
			}
			c.reservedBytes = newBytes
		}
		c.Sel = make([]uint32, len(sel), newCap)
		copy(c.Sel, sel)
		c.selCap = newCap
		c.HasSel = true
		return nil
	}
	c.Sel = append(c.Sel[:0], sel...)
	c.HasSel = true
	return nil
}

// Reset clears c for zero-allocation reuse while keeping allocated capacities.
func (c *Chunk) Reset() {
	for _, col := range c.Cols {
		col.Reset()
	}
	c.Len = 0
	c.Sel = c.Sel[:0]
	c.HasSel = false
}

// Close releases any MemoryAccount reservations held by c and its columns.
func (c *Chunk) Close() {
	if c == nil {
		return
	}
	for _, col := range c.Cols {
		col.Close()
	}
	if c.mem != nil && c.reservedBytes > 0 {
		c.mem.Release(c.reservedBytes)
		c.reservedBytes = 0
	}
}

// AppendRow appends a row of values across all columns atomically.
func (c *Chunk) AppendRow(vals []record.Value) error {
	if len(vals) != len(c.Cols) {
		return fmt.Errorf("%w: got %d values, want %d columns", record.ErrSchemaMismatch, len(vals), len(c.Cols))
	}
	prevLen := c.Len
	for i, v := range vals {
		if err := c.Cols[i].AppendValue(v); err != nil {
			for j := range i {
				c.Cols[j].truncate(prevLen)
			}
			return err
		}
	}
	if c.HasSel {
		if len(c.Sel) >= c.selCap {
			newCap := max(len(c.Sel)+1, max(c.selCap*2, 16))
			if c.mem != nil {
				if err := c.mem.Reallocate(c.reservedBytes, int64(newCap)*4); err != nil {
					for j := range c.Cols {
						c.Cols[j].truncate(prevLen)
					}
					return err
				}
				c.reservedBytes = int64(newCap) * 4
			}
			grown := make([]uint32, len(c.Sel), newCap)
			copy(grown, c.Sel)
			c.Sel = grown
			c.selCap = newCap
		}
		c.Sel = append(c.Sel, uint32(prevLen))
	}
	c.Len++
	return nil
}

// GetRow decodes logical row logicalIdx into dst.
func (c *Chunk) GetRow(logicalIdx int, dst []record.Value) error {
	if logicalIdx < 0 || logicalIdx >= c.LogicalLen() {
		return ErrRowOutOfBounds
	}
	if len(dst) != len(c.Cols) {
		return fmt.Errorf(
			"%w: got %d destination slots, want %d columns",
			record.ErrSchemaMismatch,
			len(dst),
			len(c.Cols),
		)
	}
	phys := c.RowIndex(logicalIdx)
	if phys < 0 || phys >= c.Len {
		return ErrRowOutOfBounds
	}
	for i, col := range c.Cols {
		dst[i] = col.GetValue(phys)
	}
	return nil
}

// Compact materializes the selected rows into a newly allocated dense Chunk.
func (c *Chunk) Compact() *Chunk {
	types := make([]ColumnType, len(c.Cols))
	for i, col := range c.Cols {
		types[i] = col.colType
	}
	dst := NewChunk(types, c.LogicalLen())
	if err := c.CompactInto(dst); err != nil {
		panic(err)
	}
	return dst
}

// CompactInto materializes the selected rows into dst without extra allocations when dst has capacity.
func (c *Chunk) CompactInto(dst *Chunk) error {
	if dst == nil {
		return fmt.Errorf("%w: nil destination chunk", ErrInvalidArgument)
	}
	if dst == c {
		return fmt.Errorf("%w: destination chunk cannot alias source chunk", ErrInvalidArgument)
	}
	if len(dst.Cols) != len(c.Cols) {
		return fmt.Errorf("%w: column count %d != %d", record.ErrSchemaMismatch, len(dst.Cols), len(c.Cols))
	}
	for i := range c.Cols {
		if dst.Cols[i] == c.Cols[i] {
			return fmt.Errorf("%w: destination column %d aliases source column", ErrInvalidArgument, i)
		}
		if !c.Cols[i].colType.Equal(dst.Cols[i].colType) {
			return fmt.Errorf("%w: column %d type mismatch", record.ErrTypeMismatch, i)
		}
	}
	n := c.LogicalLen()
	for i := range n {
		phys := c.RowIndex(i)
		if phys < 0 || phys >= c.Len {
			return ErrRowOutOfBounds
		}
	}
	dst.Reset()
	for i := range n {
		phys := c.RowIndex(i)
		for colIdx, srcCol := range c.Cols {
			if err := srcCol.CopyRowTo(phys, dst.Cols[colIdx]); err != nil {
				dst.Reset()
				return err
			}
		}
		dst.Len++
	}
	return nil
}

// EstimatedBytes returns the approximate heap bytes held by c and its columns.
func (c *Chunk) EstimatedBytes() int64 {
	if c == nil {
		return 0
	}
	total := int64(max(c.selCap, cap(c.Sel))) * 4
	if c.mem != nil {
		total = int64(c.selCap) * 4
	}
	for _, col := range c.Cols {
		total += col.EstimatedBytes()
	}
	return total
}
