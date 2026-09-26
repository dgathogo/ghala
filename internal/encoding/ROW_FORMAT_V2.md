# ZenithDB Row Format v2 Specification

## 1. Overview

Row Format v2 is a compact, schema-ordered, tag-free binary representation designed for 8KB heap slotted pages. It achieves zero allocations during encoding, predictable byte footprints, and constant-time field indexing.

## 2. Layout Structure

Each row consists of four sequential sections:

```text
┌──────────────────────┬──────────────────────┬───────────────────────────────┬─────────────────────────────┐
│ Header (4 bytes)     │ Physical Col Count   │ Null Bitmap                   │ Data Payload                │
│ FormatTag (0x02)     │ (uint16 LE)          │ (Leaf Bits + Parent Bits)     │ Sequential column values    │
│ ParentCount (uint8)  │                      │                               │ in schema order (no tags)   │
└──────────────────────┴──────────────────────┴───────────────────────────────┴─────────────────────────────┘
```

### 2.1 Header (4 bytes)
* `Byte 0`: `FormatVersion` (fixed `0x02` for Row Format v2).
* `Byte 1-2`: `PhysicalColumnCount` (uint16 Little-Endian). Represents the total number of flattened leaf columns plus top-level primitive columns.
* `Byte 3`: `ParentCount` (uint8). Represents the number of composite parent columns tracked for explicit parent-null flags.

### 2.2 Null Bitmap
The null bitmap follows immediately after the 4-byte header.
* `LeafNullBytes = ceil(PhysicalColumnCount / 8)`
* `ParentNullBytes = ceil(ParentCount / 8)`
* `TotalBitmapBytes = LeafNullBytes + ParentNullBytes`

Bit semantics:
* `1` = NULL
* `0` = Not NULL

In the leaf bitmap, bit `i` corresponds to physical column `i`.
In the parent bitmap, bit `p` corresponds to composite parent `p`. When bit `p` is set (parent is NULL), all corresponding leaf bits are also set to `1`.

### 2.3 Data Payload
The data payload begins at byte offset `4 + TotalBitmapBytes`. Non-null values are written sequentially in schema order. If a column's bit in the null bitmap is `1`, zero bytes are written to the data payload for that column.

Field encodings:
* `INT` (TypeID 1): 8 bytes, signed int64, Little-Endian.
* `BOOLEAN` (TypeID 2): 1 byte (strictly `0x00` for false, `0x01` for true).
* `DOUBLE` (TypeID 3): 8 bytes, IEEE 754 float64, Little-Endian.
* `UUID` (TypeID 4): 16 bytes raw binary array.
* `TIMESTAMPTZ` (TypeID 5): 10 bytes (8B UTC Epoch nanos int64 LE + 2B offset minutes int16 LE).
* `DECIMAL` (TypeID 6): 9 bytes (8B unscaled int64 LE + 1B scale int8).
* `VARCHAR` (TypeID 7): 2 bytes Little-Endian length prefix `N` + `N` bytes UTF-8 string.
* `BLOB` (TypeID 8): 2 bytes Little-Endian length prefix `N` + `N` raw bytes.
* `JSONB` (TypeID 10): 2 bytes Little-Endian length prefix `N` + `N` binary JSONB bytes.
* `ENUM` (TypeID >= 100): 4 bytes (2B TypeID uint16 LE + 2B ValueIndex uint16 LE). `0xFFFF` is the NULL sentinel.

## 3. Constraints & Validation Rules

1. **Maximum Row Size**: Total row size (header + bitmap + payload) cannot exceed `8100` bytes. Encodes exceeding 8100 bytes return `ErrRowTooLarge`.
2. **Tag-Free Integrity**: Decoding consumes the exact payload length. Trailing bytes or unconsumed bytes return `ErrCorruptedRow`.
3. **Consistency Tagging**: For enum columns, the 2-byte embedded TypeID must match the expected schema TypeID. A mismatch returns `ErrCorruptedRow`.
4. **UTF-8 Enforcement**: All string payloads must be valid UTF-8. Non-UTF-8 bytes return `ErrCorruptedRow`.
