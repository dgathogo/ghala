// Package valcmp implements pure value comparison, 3VL logic, canonical total
// ordering, cross-type consistent hashing, and exact numeric index bound narrowing.
package valcmp

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"math"

	"ghala.dev/internal/record"
)

// TriBool represents SQL/PRQL three-valued logic.
type TriBool uint8

const (
	TriFalse TriBool = iota
	TriTrue
	TriUnknown
)

// String returns a human-readable representation of t.
func (t TriBool) String() string {
	switch t {
	case TriFalse:
		return "false"
	case TriTrue:
		return "true"
	default:
		return "unknown"
	}
}

// And computes 3VL logical conjunction.
func (t TriBool) And(other TriBool) TriBool {
	if t == TriFalse || other == TriFalse {
		return TriFalse
	}
	if t == TriTrue && other == TriTrue {
		return TriTrue
	}
	return TriUnknown
}

// Or computes 3VL logical disjunction.
func (t TriBool) Or(other TriBool) TriBool {
	if t == TriTrue || other == TriTrue {
		return TriTrue
	}
	if t == TriFalse && other == TriFalse {
		return TriFalse
	}
	return TriUnknown
}

// Not computes 3VL logical negation.
func (t TriBool) Not() TriBool {
	switch t {
	case TriTrue:
		return TriFalse
	case TriFalse:
		return TriTrue
	default:
		return TriUnknown
	}
}

// IsTrue reports whether t is strictly TriTrue.
func (t TriBool) IsTrue() bool {
	return t == TriTrue
}

// Bool returns the 2-valued boolean value and whether it is known (non-unknown).
func (t TriBool) Bool() (val, valid bool) {
	switch t {
	case TriTrue:
		return true, true
	case TriFalse:
		return false, true
	default:
		return false, false
	}
}

// CompareOptions configures optional type metadata for 3VL comparisons.
type CompareOptions struct {
	LeftEnumID  int
	RightEnumID int
}

// OrderOptions configures total deterministic ordering for sorting, grouping, and keys.
type OrderOptions struct {
	Desc        bool
	NullsFirst  bool
	LeftEnumID  int
	RightEnumID int
}

// CompareOp identifies a scalar comparison operator for bound narrowing.
type CompareOp uint8

const (
	OpEq CompareOp = iota
	OpNeq
	OpLt
	OpLte
	OpGt
	OpGte
)

// BoundKind classifies a narrowed integer index range bound.
type BoundKind uint8

const (
	BoundEmpty BoundKind = iota
	BoundExact
	BoundRange
	BoundAll
)

// NumericBound represents an exact integer B+Tree range narrowed from a numeric comparison.
type NumericBound struct {
	Kind           BoundKind
	Lower          *int64
	LowerInclusive bool
	Upper          *int64
	UpperInclusive bool
}

const (
	// minInt64Float is -2^63, which is exactly representable as IEEE-754 float64.
	minInt64Float float64 = -0x1p63
	// maxInt64PlusOneFloat is +2^63, the smallest float64 strictly greater than math.MaxInt64.
	maxInt64PlusOneFloat float64 = 0x1p63
)

// Compare3VL compares a and b under 3VL semantics using canonical PostgreSQL NaN
// ordering (NaN == NaN > +Inf), -0.0 == +0.0, and 2^53-exact int64/float64 comparison.
func Compare3VL(a, b record.Value) (TriBool, int, error) {
	return Compare3VLWithOptions(a, b, CompareOptions{})
}

// Compare3VLWithOptions compares a and b under 3VL semantics with enum ID validation.
func Compare3VLWithOptions(a, b record.Value, opts CompareOptions) (TriBool, int, error) {
	if a.IsToast() || b.IsToast() {
		return TriUnknown, 0, fmt.Errorf(
			"%w: TOAST value must be detoasted before comparison",
			record.ErrInvalidArgument,
		)
	}
	if a.IsNull() || b.IsNull() {
		return TriUnknown, 0, nil
	}
	return compareNonNull3VL(a, b, opts.LeftEnumID, opts.RightEnumID)
}

func compareNonNull3VL(a, b record.Value, leftEnumID, rightEnumID int) (TriBool, int, error) {
	if a.IsToast() || b.IsToast() {
		return TriUnknown, 0, fmt.Errorf(
			"%w: TOAST value must be detoasted before comparison",
			record.ErrInvalidArgument,
		)
	}
	if a.IsNull() || b.IsNull() {
		return TriUnknown, 0, nil
	}
	if a.Type() == record.TypeStruct && b.Type() == record.TypeStruct {
		fa, fb := a.StructFields(), b.StructFields()
		if len(fa) != len(fb) {
			return TriUnknown, 0, fmt.Errorf(
				"%w: struct field count %d != %d",
				record.ErrTypeMismatch,
				len(fa),
				len(fb),
			)
		}
		for i := range fa {
			tri, c, err := compareNonNull3VL(fa[i], fb[i], 0, 0)
			if err != nil {
				return TriUnknown, 0, err
			}
			if tri == TriUnknown {
				return TriUnknown, 0, nil
			}
			if c != 0 {
				return TriFalse, c, nil
			}
		}
		return TriTrue, 0, nil
	}
	c, err := compareScalarValues(a, b, leftEnumID, rightEnumID)
	if err != nil {
		return TriUnknown, 0, err
	}
	if c == 0 {
		return TriTrue, 0, nil
	}
	return TriFalse, c, nil
}

// Equal3VL evaluates 3VL equality between a and b, applying SQL AND-chain
// semantics across struct fields so (NULL, 1) == (NULL, 2) evaluates to TriFalse.
func Equal3VL(a, b record.Value) (TriBool, error) {
	return Equal3VLWithOptions(a, b, CompareOptions{})
}

// Equal3VLWithOptions evaluates 3VL equality between a and b with enum ID validation.
func Equal3VLWithOptions(a, b record.Value, opts CompareOptions) (TriBool, error) {
	if a.IsToast() || b.IsToast() {
		return TriUnknown, fmt.Errorf("%w: TOAST value must be detoasted before comparison", record.ErrInvalidArgument)
	}
	if a.IsNull() || b.IsNull() {
		return TriUnknown, nil
	}
	return equalNonNull3VL(a, b, opts.LeftEnumID, opts.RightEnumID)
}

func equalNonNull3VL(a, b record.Value, leftEnumID, rightEnumID int) (TriBool, error) {
	if a.IsToast() || b.IsToast() {
		return TriUnknown, fmt.Errorf("%w: TOAST value must be detoasted before comparison", record.ErrInvalidArgument)
	}
	if a.IsNull() || b.IsNull() {
		return TriUnknown, nil
	}
	if a.Type() == record.TypeStruct && b.Type() == record.TypeStruct {
		fa, fb := a.StructFields(), b.StructFields()
		if len(fa) != len(fb) {
			return TriUnknown, fmt.Errorf("%w: struct field count %d != %d", record.ErrTypeMismatch, len(fa), len(fb))
		}
		acc := TriTrue
		for i := range fa {
			eq, err := equalNonNull3VL(fa[i], fb[i], 0, 0)
			if err != nil {
				return TriUnknown, err
			}
			acc = acc.And(eq)
		}
		return acc, nil
	}
	c, err := compareScalarValues(a, b, leftEnumID, rightEnumID)
	if err != nil {
		return TriUnknown, err
	}
	if c == 0 {
		return TriTrue, nil
	}
	return TriFalse, nil
}

// CompareOrder compares a and b under a deterministic total ordering suitable for
// sorting, TopN, grouping, and B+Tree keys. NullsFirst is preserved at both the
// top level and inside nested TypeStruct fields regardless of Desc.
func CompareOrder(a, b record.Value, opts OrderOptions) (int, error) {
	if a.IsToast() || b.IsToast() {
		return 0, fmt.Errorf("%w: TOAST value must be detoasted before comparison", record.ErrInvalidArgument)
	}
	if a.IsNull() || b.IsNull() {
		if a.IsNull() && b.IsNull() {
			return 0, nil
		}
		if a.IsNull() {
			if opts.NullsFirst {
				return -1, nil
			}
			return 1, nil
		}
		if opts.NullsFirst {
			return 1, nil
		}
		return -1, nil
	}
	if a.Type() == record.TypeStruct && b.Type() == record.TypeStruct {
		fa, fb := a.StructFields(), b.StructFields()
		if len(fa) != len(fb) {
			return 0, fmt.Errorf("%w: struct field count %d != %d", record.ErrTypeMismatch, len(fa), len(fb))
		}
		fieldOpts := OrderOptions{
			Desc:       opts.Desc,
			NullsFirst: opts.NullsFirst,
		}
		for i := range fa {
			c, err := CompareOrder(fa[i], fb[i], fieldOpts)
			if err != nil {
				return 0, err
			}
			if c != 0 {
				return c, nil
			}
		}
		return 0, nil
	}
	c, err := compareScalarValues(a, b, opts.LeftEnumID, opts.RightEnumID)
	if err != nil {
		return 0, err
	}
	if opts.Desc {
		c = -c
	}
	return c, nil
}

func compareScalarValues(a, b record.Value, leftEnumID, rightEnumID int) (int, error) {
	at, bt := a.Type(), b.Type()
	if (at == record.TypeInt || at == record.TypeFloat) && (bt == record.TypeInt || bt == record.TypeFloat) {
		switch {
		case at == record.TypeInt && bt == record.TypeInt:
			return cmp.Compare(a.Int64(), b.Int64()), nil
		case at == record.TypeFloat && bt == record.TypeFloat:
			return CompareFloat64(a.Float64(), b.Float64()), nil
		case at == record.TypeInt && bt == record.TypeFloat:
			return compareIntFloat(a.Int64(), b.Float64()), nil
		default:
			return -compareIntFloat(b.Int64(), a.Float64()), nil
		}
	}
	if at != bt {
		return 0, fmt.Errorf("%w: cannot compare %s and %s", record.ErrTypeMismatch, at, bt)
	}

	switch at {
	case record.TypeBool:
		if a.Bool() == b.Bool() {
			return 0, nil
		}
		if !a.Bool() {
			return -1, nil
		}
		return 1, nil
	case record.TypeText:
		return cmp.Compare(a.Text(), b.Text()), nil
	case record.TypeBlob:
		return bytes.Compare(a.Bytes(), b.Bytes()), nil
	case record.TypeDate:
		return cmp.Compare(a.DateDays(), b.DateDays()), nil
	case record.TypeTime:
		return cmp.Compare(a.TimeNanos(), b.TimeNanos()), nil
	case record.TypeTimestamp:
		as, an := a.Timestamp()
		bs, bn := b.Timestamp()
		return cmp.Or(cmp.Compare(as, bs), cmp.Compare(an, bn)), nil
	case record.TypeUUID:
		au, bu := a.UUID(), b.UUID()
		return bytes.Compare(au[:], bu[:]), nil
	case record.TypeEnum:
		if leftEnumID != 0 && rightEnumID != 0 && leftEnumID != rightEnumID {
			return 0, fmt.Errorf("%w: enum ID %d != %d", record.ErrTypeMismatch, leftEnumID, rightEnumID)
		}
		return cmp.Compare(a.Enum(), b.Enum()), nil
	case record.TypeJSON:
		return compareJSONB(a.Bytes(), b.Bytes(), 0)
	default:
		return 0, fmt.Errorf("%w: unsupported type %s", record.ErrTypeMismatch, at)
	}
}

// CompareFloat64 compares two float64 values using total-order semantics
// (NaN == NaN > +Inf and -0.0 == +0.0).
func CompareFloat64(a, b float64) int {
	aNaN, bNaN := math.IsNaN(a), math.IsNaN(b)
	if aNaN && bNaN {
		return 0
	}
	if aNaN {
		return 1
	}
	if bNaN {
		return -1
	}
	if a == 0 && b == 0 {
		return 0
	}
	return cmp.Compare(a, b)
}

// CompareIntFloat compares an int64 with a float64 using exact numerical ordering.
func CompareIntFloat(i int64, f float64) int {
	return compareIntFloat(i, f)
}

func compareIntFloat(i int64, f float64) int {
	if math.IsNaN(f) || math.IsInf(f, 1) {
		return -1
	}
	if math.IsInf(f, -1) {
		return 1
	}
	if f < minInt64Float {
		return 1
	}
	if f == minInt64Float {
		if i == math.MinInt64 {
			return 0
		}
		return 1
	}
	if f >= maxInt64PlusOneFloat {
		return -1
	}

	trunc := math.Trunc(f)
	if trunc == f {
		return cmp.Compare(i, int64(f))
	}
	ti := int64(trunc)
	if f > 0 {
		if i <= ti {
			return -1
		}
		return 1
	}
	if i >= ti {
		return 1
	}
	return -1
}

// FloatAsExactInt64 returns (i, true) iff f equals an exact int64 value.
func FloatAsExactInt64(f float64) (int64, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f == minInt64Float {
		return math.MinInt64, true
	}
	if f > minInt64Float && f < maxInt64PlusOneFloat && math.Trunc(f) == f {
		return int64(f), true
	}
	return 0, false
}

const (
	hashTagNull uint64 = iota + 1
	hashTagBool
	hashTagNumInt
	hashTagNumFloat
	hashTagText
	hashTagBlob
	hashTagDate
	hashTagTime
	hashTagTimestamp
	hashTagUUID
	hashTagEnum
	hashTagJSON
	hashTagStruct
)

func mix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func hashStep(h, v uint64) uint64 {
	return mix64(h ^ v)
}

func hashBytes(h uint64, b []byte) uint64 {
	h = hashStep(h, uint64(len(b)))
	for len(b) >= 8 {
		h = hashStep(h, binary.LittleEndian.Uint64(b[:8]))
		b = b[8:]
	}
	if len(b) > 0 {
		var tail uint64
		for i, by := range b {
			tail |= uint64(by) << (8 * i)
		}
		h = hashStep(h, tail)
	}
	return h
}

func hashFloatCanonical(h uint64, f float64) uint64 {
	if i, ok := FloatAsExactInt64(f); ok {
		h = hashStep(h, hashTagNumInt)
		return hashStep(h, uint64(i))
	}
	var bits uint64
	if math.IsNaN(f) {
		bits = record.CanonicalNaNBits
	} else {
		bits = math.Float64bits(f)
	}
	h = hashStep(h, hashTagNumFloat)
	return hashStep(h, bits)
}

// HashInit initializes an unboxed hash accumulator from seed.
func HashInit(seed uint64) uint64 {
	return mix64(seed ^ 0xd6e8feb86659fd93)
}

// HashNull mixes a NULL tag into h.
func HashNull(h uint64) uint64 {
	return hashStep(h, hashTagNull)
}

// HashBool mixes a boolean value into h.
func HashBool(h uint64, b bool) uint64 {
	h = hashStep(h, hashTagBool)
	if b {
		return hashStep(h, 1)
	}
	return hashStep(h, 0)
}

// HashInt mixes an int64 value into h.
func HashInt(h uint64, v int64) uint64 {
	return hashStep(hashStep(h, hashTagNumInt), uint64(v))
}

// HashFloat mixes a float64 value into h with canonical -0.0, NaN, and exact-int equivalence.
func HashFloat(h uint64, f float64) uint64 {
	return hashFloatCanonical(h, f)
}

// HashTextBytes mixes UTF-8 text bytes into h identically to TypeText HashValue.
func HashTextBytes(h uint64, b []byte) uint64 {
	return hashBytes(hashStep(h, hashTagText), b)
}

// HashBlobBytes mixes blob bytes into h identically to TypeBlob HashValue.
func HashBlobBytes(h uint64, b []byte) uint64 {
	return hashBytes(hashStep(h, hashTagBlob), b)
}

// HashDate mixes a TypeDate day count into h.
func HashDate(h uint64, days int32) uint64 {
	return hashStep(hashStep(h, hashTagDate), uint64(days))
}

// HashTime mixes a TypeTime nanosecond value into h.
func HashTime(h uint64, nanos int64) uint64 {
	return hashStep(hashStep(h, hashTagTime), uint64(nanos))
}

// HashTimestamp mixes a TypeTimestamp (sec, nsec) pair into h.
func HashTimestamp(h uint64, sec int64, nsec uint32) uint64 {
	h = hashStep(h, hashTagTimestamp)
	h = hashStep(h, uint64(sec))
	return hashStep(h, uint64(nsec))
}

// HashUUIDBytes mixes a 16-byte UUID payload into h.
func HashUUIDBytes(h uint64, b []byte) uint64 {
	h = hashStep(h, hashTagUUID)
	h = hashStep(h, binary.LittleEndian.Uint64(b[0:8]))
	return hashStep(h, binary.LittleEndian.Uint64(b[8:16]))
}

// HashEnum mixes a TypeEnum ordinal into h.
func HashEnum(h uint64, v int16) uint64 {
	return hashStep(hashStep(h, hashTagEnum), uint64(v))
}

// HashValue computes a deterministic 64-bit hash guaranteeing that whenever
// CompareOrder(a, b, opts) == 0 (or mixed int64/float64 equality holds),
// HashValue(seed, a) == HashValue(seed, b).
func HashValue(seed uint64, v record.Value) (uint64, error) {
	return hashValueWithSeed(HashInit(seed), v)
}

func hashValueWithSeed(h uint64, v record.Value) (uint64, error) {
	if v.IsToast() {
		return 0, fmt.Errorf("%w: TOAST value must be detoasted before hashing", record.ErrInvalidArgument)
	}
	if v.IsNull() {
		return HashNull(h), nil
	}

	switch v.Type() {
	case record.TypeBool:
		return HashBool(h, v.Bool()), nil
	case record.TypeInt:
		return HashInt(h, v.Int64()), nil
	case record.TypeFloat:
		return HashFloat(h, v.Float64()), nil
	case record.TypeText:
		h = hashStep(h, hashTagText)
		s := v.Text()
		h = hashStep(h, uint64(len(s)))
		for len(s) >= 8 {
			w := uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
				uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
			h = hashStep(h, w)
			s = s[8:]
		}
		if len(s) > 0 {
			var tail uint64
			for i := range len(s) {
				tail |= uint64(s[i]) << (8 * i)
			}
			h = hashStep(h, tail)
		}
		return h, nil
	case record.TypeBlob:
		return HashBlobBytes(h, v.Bytes()), nil
	case record.TypeDate:
		return HashDate(h, v.DateDays()), nil
	case record.TypeTime:
		return HashTime(h, v.TimeNanos()), nil
	case record.TypeTimestamp:
		sec, nsec := v.Timestamp()
		return HashTimestamp(h, sec, nsec), nil
	case record.TypeUUID:
		u := v.UUID()
		return HashUUIDBytes(h, u[:]), nil
	case record.TypeEnum:
		return HashEnum(h, v.Enum()), nil
	case record.TypeJSON:
		h = hashStep(h, hashTagJSON)
		return hashJSONB(h, v.Bytes(), 0)
	case record.TypeStruct:
		fields := v.StructFields()
		h = hashStep(h, hashTagStruct)
		h = hashStep(h, uint64(len(fields)))
		var err error
		for i := range fields {
			h, err = hashValueWithSeed(h, fields[i])
			if err != nil {
				return 0, err
			}
		}
		return h, nil
	default:
		return 0, fmt.Errorf("%w: unsupported type %s", record.ErrTypeMismatch, v.Type())
	}
}

func narrowIntBound(op CompareOp, b int64) (NumericBound, error) {
	switch op {
	case OpEq:
		return NumericBound{
			Kind:           BoundExact,
			Lower:          new(b),
			LowerInclusive: true,
			Upper:          new(b),
			UpperInclusive: true,
		}, nil
	case OpNeq:
		return NumericBound{Kind: BoundAll}, nil
	case OpLt:
		if b == math.MinInt64 {
			return NumericBound{Kind: BoundEmpty}, nil
		}
		return NumericBound{Kind: BoundRange, Upper: new(b - 1), UpperInclusive: true}, nil
	case OpLte:
		return NumericBound{Kind: BoundRange, Upper: new(b), UpperInclusive: true}, nil
	case OpGt:
		if b == math.MaxInt64 {
			return NumericBound{Kind: BoundEmpty}, nil
		}
		return NumericBound{Kind: BoundRange, Lower: new(b + 1), LowerInclusive: true}, nil
	case OpGte:
		return NumericBound{Kind: BoundRange, Lower: new(b), LowerInclusive: true}, nil
	default:
		return NumericBound{}, fmt.Errorf("%w: invalid compare op %d", record.ErrInvalidArgument, op)
	}
}

func narrowAboveAllInts(op CompareOp) (NumericBound, error) {
	switch op {
	case OpLt, OpLte, OpNeq:
		return NumericBound{Kind: BoundAll}, nil
	case OpEq, OpGt, OpGte:
		return NumericBound{Kind: BoundEmpty}, nil
	default:
		return NumericBound{}, fmt.Errorf("%w: invalid compare op %d", record.ErrInvalidArgument, op)
	}
}

func narrowBelowAllInts(op CompareOp) (NumericBound, error) {
	switch op {
	case OpGt, OpGte, OpNeq:
		return NumericBound{Kind: BoundAll}, nil
	case OpEq, OpLt, OpLte:
		return NumericBound{Kind: BoundEmpty}, nil
	default:
		return NumericBound{}, fmt.Errorf("%w: invalid compare op %d", record.ErrInvalidArgument, op)
	}
}

// NarrowNumericBound converts a scalar comparison `col <op> bound` against an
// int64 indexed column into an exact integer B+Tree range bound without float64
// rounding drift.
func NarrowNumericBound(op CompareOp, bound record.Value) (NumericBound, error) {
	if op > OpGte {
		return NumericBound{}, fmt.Errorf("%w: invalid compare op %d", record.ErrInvalidArgument, op)
	}
	if bound.IsToast() {
		return NumericBound{}, fmt.Errorf("%w: TOAST value cannot be a numeric bound", record.ErrInvalidArgument)
	}
	if bound.IsNull() {
		return NumericBound{Kind: BoundEmpty}, nil
	}

	switch bound.Type() {
	case record.TypeInt:
		return narrowIntBound(op, bound.Int64())
	case record.TypeFloat:
		f := bound.Float64()
		if math.IsNaN(f) || math.IsInf(f, 1) || f >= maxInt64PlusOneFloat {
			return narrowAboveAllInts(op)
		}
		if math.IsInf(f, -1) || f < minInt64Float {
			return narrowBelowAllInts(op)
		}
		if f == minInt64Float {
			return narrowIntBound(op, math.MinInt64)
		}
		trunc := math.Trunc(f)
		if trunc == f {
			return narrowIntBound(op, int64(f))
		}
		ti := int64(trunc)
		floorVal, ceilVal := ti, ti+1
		if f < 0 {
			floorVal, ceilVal = ti-1, ti
		}
		switch op {
		case OpEq:
			return NumericBound{Kind: BoundEmpty}, nil
		case OpNeq:
			return NumericBound{Kind: BoundAll}, nil
		case OpLt, OpLte:
			return NumericBound{Kind: BoundRange, Upper: new(floorVal), UpperInclusive: true}, nil
		case OpGt, OpGte:
			return NumericBound{Kind: BoundRange, Lower: new(ceilVal), LowerInclusive: true}, nil
		default:
			return NumericBound{}, fmt.Errorf("%w: invalid compare op %d", record.ErrInvalidArgument, op)
		}
	default:
		return NumericBound{}, fmt.Errorf(
			"%w: numeric bound requires int or float, got %s",
			record.ErrTypeMismatch,
			bound.Type(),
		)
	}
}
