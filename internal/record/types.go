// Package record implements Ghala's Row Format v1 binary codec, O(1) column
// projection, schema evolution defaults, nested structs, and TOAST pointer hooks.
package record

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
)

// Format v1 row limits and constants.
const (
	RowFormatVersion uint8 = 1
	FlagHasToast     uint8 = 1 << 0

	MaxColumns               int    = 2048
	MaxStructBytes           int    = 65535
	MaxStructDepth           int    = 32
	MaxJSONBDepth            int    = jsonb.MaxDepth
	ToastPointerSize         int    = 20
	MinUsableSize            int    = page.PageSize - page.MaxEncryptedReserve
	MaxOverflowChunkBytes    int    = page.PageSize - page.EnvelopeSize
	DefaultInlineTargetBytes int    = 1900
	DefaultMaxValueBytes     uint32 = 256 * 1024 * 1024
	MaxAllowedValueBytes     uint32 = math.MaxInt32
	MaxIndexKeyBytes         int    = 1900
	MaxKeyColumns            int    = 32
	MaxTimeNanos             int64  = 86_400_000_000_000
	MaxTimestampNanos        uint32 = 999_999_999
	MaxTimezoneOffsetSec     int    = 86_340
	SecondsPerDay            int64  = 86_400
	NanosPerMicrosecond      int64  = 1_000
	NanosPerMillisecond      int64  = 1_000_000
	NanosPerSecond           int64  = 1_000_000_000
	NanosPerMinute           int64  = 60 * NanosPerSecond
	NanosPerHour             int64  = 3600 * NanosPerSecond
	CanonicalNaNBits         uint64 = 0x7ff8000000000000
)

var castagnoliTable = crc32.MakeTable(crc32.Castagnoli)

// Sentinel errors returned by internal/record codecs and validators.
var (
	ErrCorruptRecord            = errors.New("record: corrupt row payload")
	ErrNullConstraint           = errors.New("record: null value in non-nullable column")
	ErrTypeMismatch             = errors.New("record: value type does not match schema")
	ErrTooManyColumns           = errors.New("record: column count exceeds 2048 limit")
	ErrStructTooLarge           = errors.New("record: serialized struct exceeds 65535 bytes")
	ErrSchemaMismatch           = errors.New("record: schema specification or column count mismatch")
	ErrInvalidColumnIndex       = errors.New("record: column index out of bounds")
	ErrCorruptToast             = errors.New("record: corrupt TOAST pointer or overflow chain")
	ErrValueTooLarge            = errors.New("record: value or inline row exceeds maximum byte length")
	ErrIndexKeyTooLarge         = errors.New("record: encoded index key exceeds 1900 bytes")
	ErrInvalidArgument          = errors.New("record: invalid argument")
	ErrInvalidUTF8              = jsonb.ErrInvalidUTF8
	ErrInvalidJSONB             = errors.New("record: invalid binary JSONB value")
	ErrValueOutOfRange          = errors.New("record: scalar value out of valid domain")
	ErrStructDepthExceeded      = errors.New("record: nested struct depth exceeds limit")
	ErrToastInStruct            = errors.New("record: TOAST pointers are forbidden inside struct fields")
	ErrUnsupportedRecordVersion = errors.New("record: unsupported row format version")
	ErrInvalidKeySpec           = errors.New("record: invalid index key specification")
	ErrUnsupportedKeyType       = errors.New("record: column type cannot be encoded as B+Tree key")
	ErrCorruptKey               = errors.New("record: corrupt memcomparable index key")
)

// Type identifies the logical storage type of a column or Value.
type Type uint8

const (
	TypeNull Type = iota
	TypeBool
	TypeInt
	TypeFloat
	TypeText
	TypeBlob
	TypeDate
	TypeTime
	TypeTimestamp
	TypeUUID
	TypeEnum
	TypeJSON
	TypeStruct
)

// String returns the human-readable name of t.
func (t Type) String() string {
	switch t {
	case TypeNull:
		return "null"
	case TypeBool:
		return "bool"
	case TypeInt:
		return "int"
	case TypeFloat:
		return "float"
	case TypeText:
		return "text"
	case TypeBlob:
		return "blob"
	case TypeDate:
		return "date"
	case TypeTime:
		return "time"
	case TypeTimestamp:
		return "timestamp"
	case TypeUUID:
		return "uuid"
	case TypeEnum:
		return "enum"
	case TypeJSON:
		return "json"
	case TypeStruct:
		return "struct"
	default:
		return "unknown"
	}
}

// ValidColumnType reports whether t is one of the 12 storable column types.
func (t Type) ValidColumnType() bool {
	return t >= TypeBool && t <= TypeStruct
}

// ToastEligible reports whether values of type t may be stored out-of-line via TOAST.
func (t Type) ToastEligible() bool {
	return t == TypeText || t == TypeBlob || t == TypeJSON || t == TypeStruct
}

// KeyOrderable reports whether values of type t can participate in B+Tree index keys.
func (t Type) KeyOrderable() bool {
	return t >= TypeBool && t <= TypeEnum
}

// ToastPointer is the 20-byte on-disk reference stored for a TOASTed column.
// Wire layout (little-endian):
//
//	[0..3]   FirstPageID   (uint32)
//	[4..7]   TotalByteLen  (uint32)
//	[8..11]  ChunkCount    (uint32)
//	[12..15] PlainCRC32C   (uint32)
//	[16..19] PointerCRC32C (uint32 over bytes 0..15)
type ToastPointer struct {
	FirstPageID  page.ID
	TotalByteLen uint32
	ChunkCount   uint32
	PlainCRC32C  uint32
}

// ValidateToastPointer checks structural invariants of ptr without I/O.
func ValidateToastPointer(ptr ToastPointer) error {
	if ptr.FirstPageID == page.SuperblockPageID || ptr.FirstPageID > page.MaxPageID {
		return ErrCorruptToast
	}
	if ptr.TotalByteLen == 0 || ptr.ChunkCount == 0 || ptr.ChunkCount > ptr.TotalByteLen {
		return ErrCorruptToast
	}
	if uint64(ptr.TotalByteLen) > uint64(ptr.ChunkCount)*uint64(MaxOverflowChunkBytes) {
		return ErrCorruptToast
	}
	return nil
}

// EncodeToastPointer validates and appends the 20-byte wire form of ptr to dst.
func EncodeToastPointer(dst []byte, ptr ToastPointer) ([]byte, error) {
	if err := ValidateToastPointer(ptr); err != nil {
		return dst, err
	}
	var buf [ToastPointerSize]byte
	binary.LittleEndian.PutUint32(buf[0:4], uint32(ptr.FirstPageID))
	binary.LittleEndian.PutUint32(buf[4:8], ptr.TotalByteLen)
	binary.LittleEndian.PutUint32(buf[8:12], ptr.ChunkCount)
	binary.LittleEndian.PutUint32(buf[12:16], ptr.PlainCRC32C)
	binary.LittleEndian.PutUint32(buf[16:20], crc32.Checksum(buf[0:16], castagnoliTable))
	return append(dst, buf[:]...), nil
}

// DecodeToastPointer decodes and validates a 20-byte ToastPointer from src.
func DecodeToastPointer(src []byte) (ToastPointer, error) {
	if len(src) != ToastPointerSize {
		return ToastPointer{}, ErrCorruptToast
	}
	wantCRC := binary.LittleEndian.Uint32(src[16:20])
	if crc32.Checksum(src[0:16], castagnoliTable) != wantCRC {
		return ToastPointer{}, ErrCorruptToast
	}
	ptr := ToastPointer{
		FirstPageID:  page.ID(binary.LittleEndian.Uint32(src[0:4])),
		TotalByteLen: binary.LittleEndian.Uint32(src[4:8]),
		ChunkCount:   binary.LittleEndian.Uint32(src[8:12]),
		PlainCRC32C:  binary.LittleEndian.Uint32(src[12:16]),
	}
	if err := ValidateToastPointer(ptr); err != nil {
		return ToastPointer{}, err
	}
	return ptr, nil
}

// ToastColumn pairs a column index with its decoded 20-byte ToastPointer.
type ToastColumn struct {
	ColIdx  int
	Pointer ToastPointer
}

// RawCell is an O(1) borrowed column view into an encoded row buffer.
type RawCell struct {
	Type        Type
	IsNull      bool
	IsToast     bool
	UsedDefault bool
	RawBytes    []byte
	Default     Value
}

// ToastPointer decodes and returns the 20-byte ToastPointer when IsToast is true.
func (c RawCell) ToastPointer() (ToastPointer, error) {
	if !c.IsToast {
		return ToastPointer{}, ErrInvalidArgument
	}
	return DecodeToastPointer(c.RawBytes)
}
