# ZenithDB Row Format Specification

> **Status: alpha row format** (inline tag `0x03`, overflow slot tag `0x04`). Both the file format version and row format tags will reset to **Row Format v1** alongside the `v0.8.0` v1 format freeze ahead of `v1.0.0`.

## 1. Overview

ZenithDB Row Format is a compact, schema-ordered, tag-free binary representation designed for 8KB heap slotted pages. It achieves zero allocations during encoding, predictable byte footprints, and constant-time field indexing.

## 2. Layout Structure

Each row consists of four sequential sections:

```text
┌──────────────────────┬──────────────────────┬───────────────────────────────┬─────────────────────────────┐
│ Header (4 bytes)     │ Physical Col Count   │ Null Bitmap                   │ Data Payload                │
│ FormatTag (0x03)     │ (uint16 LE)          │ (Leaf Bits + Parent Bits)     │ Sequential column values    │
│ ParentCount (uint8)  │                      │                               │ in schema order (no tags)   │
└──────────────────────┴──────────────────────┴───────────────────────────────┴─────────────────────────────┘
```

### 2.1 Header (4 bytes)
* `Byte 0`: `FormatVersion` (fixed `0x03` for the alpha inline row format).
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
* `VARCHAR` (TypeID 7): 4 bytes Little-Endian length prefix `N` + `N` bytes UTF-8 string.
* `BLOB` (TypeID 6): 4 bytes Little-Endian length prefix `N` + `N` raw bytes (no UTF-8 validation).
* `ENUM` (TypeID 9 or >= 100): 2 bytes Little-Endian int16 carrying the declared member value directly. NULL is owned by the null bitmap.
* `JSONB` (TypeID 10): 4 bytes Little-Endian length prefix `N` + `N` binary JSONB bytes.
* `DATE` (TypeID 12): 4 bytes Little-Endian int32 days since Unix epoch.
* `TIME` (TypeID 13): 8 bytes Little-Endian int64 nanoseconds of the day [0, 86400e9).

## 2.4 Overflow Rows (alpha overflow slot header, tag `0x04`)

A row whose encoded size exceeds `8100` bytes is not stored inline. The table
layer splits the full inline row payload across a chain of `PageTypeOverflow` pages
and stores a 9-byte overflow header in the heap slot instead:

```text
┌──────────────┬───────────────────────┬──────────────────────────────┐
│ Tag (1 byte) │ Total Length (uint32) │ First Overflow Page (uint32) │
│ 0x04         │ LE                    │ LE                           │
└──────────────┴───────────────────────┴──────────────────────────────┘
```

Each overflow page is a slotted page of type `PageTypeOverflow` whose slot 0
holds a chunk (at most `MaxRowSize` bytes) and whose header `Next Page ID`
points at the next chunk (0 terminates the chain). The table layer reassembles
the full inline row payload before calling `DecodeRow`, so `internal/encoding` stays
I/O-free. A chain whose reassembled length disagrees with `Total Length`, or
that revisits a page, is rejected as `ErrCorruptedRow`.

## 3. Constraints & Validation Rules

1. **Maximum Row Size**: Total inline row size (header + bitmap + payload) cannot exceed `8100` bytes. Encodes exceeding 8100 bytes return `ErrRowTooLarge`; the table layer then uses `EncodeRowUnbounded` and splits the row across overflow pages (see 2.4).
2. **Tag-Free Integrity**: Decoding consumes the exact payload length. Trailing bytes or unconsumed bytes return `ErrCorruptedRow`.
3. **UTF-8 Enforcement**: All string payloads must be valid UTF-8. Non-UTF-8 bytes return `ErrCorruptedRow`.
