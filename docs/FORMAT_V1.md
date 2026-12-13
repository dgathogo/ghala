# Ghala Format v1 Specification

> **Status:** Format v1 Architectural Contract & Structural Limits  
> **Scope:** Defines the on-disk file layout principles, durability invariants, encryption model, and frozen structural limits for Ghala Format v1. Subsystem byte-offset tables (`page`, `pager`, `record`, `btree`, `ftsindex`) are recorded here as each storage subsystem is finalized.

---

## 1. File, Sidecar & Process-Locking Conventions

Given a base database path `<db>`:

- **Base database file:** `<db>`
- **MVCC Write-Ahead Log:** `<db>-wal` — reused in place across checkpoints via dual 4 KiB-isolated ping-pong WAL headers (no `.tmp` sidecar or `Rename` churn on checkpoint reset; shrunk/truncated during `VACUUM`).
- **Online `VACUUM` staging & commit sidecars (transient):**
  - `<db>.vacuum-build` holds an uncommitted compaction build (`rw` open removes any leftover `<db>.vacuum-build` and `<db>.vacuum-build-wal`; zero-write `ro` open ignores them).
  - `<db>.vacuum-tmp` is produced only by `SyncFull` followed by atomic rename from `<db>.vacuum-build` and `SyncDir`, marking a durable committed compacted image. To preserve advisory file locks held directly on `<db>`, live replacement and `rw` crash recovery copy `<db>.vacuum-tmp` into `<db>` in place, truncate, sync `<db>`, reset `<db>-wal`, and unlink `<db>.vacuum-tmp` (`SyncDir`). If `<db>.vacuum-tmp` is present during a zero-write `ro` open, the `ro` reader holds `LockShared` on `<db>` and reads `<db>.vacuum-tmp` directly without replaying pre-vacuum `<db>-wal`.
- **Process coordination:** Whole-file advisory locking (`flock` on Unix, `LockFileEx` on Windows) directly on `<db>` with **no `-lock` or `-shm` sidecar**:
  - **Cross-process concurrency:** `1 rw` OS process (`LockExclusive`) **OR** `N` concurrent `ro` OS processes (`LockShared`). Lock-free cross-process readers alongside an active `rw` process are out of scope for Format v1 (live external inspection uses online `Backup` from the owning `rw` process).
  - **In-process concurrency:** Unlimited non-blocking snapshot `ReadTx` goroutines concurrently with `1` active `WriteTx` (`SWMR`).

---

## 2. Global Constants, Checksums & Encryption Model

- **Page size:** Fixed `8192` bytes (`PageSize = 8192`).
- **Endianness:** Little-endian everywhere on disk, except memcomparable B+Tree index keys and big-endian `RowKey` suffixes inside index keys.
- **Checksums:** Hardware-accelerated `CRC32C` (Castagnoli).
- **PageID domain:** Valid database `PageID`s span `0 .. 0xFFFFFFFE` (`MaxTotalPages = 4,294,967,295` ≈ **32 TiB** maximum base file size), reserving `0xFFFFFFFF` strictly as the WAL control-frame sentinel. Page `0` is the database superblock; B+Tree, catalog, overflow, freelist, and FTS pages start at `PageID = 1`.
- **Monotonic `uint64` counters:** `LSN`, `TxID`, `WALGeneration`, `MetaSeq`, and `SchemaEpoch` span `0 .. math.MaxUint64 - 1` (`0xFFFFFFFFFFFFFFFF` is rejected by decoders as a wraparound sentinel).
- **Reserved tail & encryption at rest:**
  - `ReservedBytesPerPage` is `0` when plaintext (`UsableSize = 8192`) and `28 .. 256` when encrypted (`7936 <= UsableSize <= 8164`; default encrypted `28`).
  - Encryption uses pure-Go stdlib `AES-256-GCM` with `HKDF-SHA256` key derivation (`KDFSalt[0:32] || LE64(DBSalt)`) and domain-separated 256-bit subkeys (`verifierKey` vs. `pageKey`).
  - **Contiguous `[Tag:16B][Nonce:12B]` AEAD tail & zero plaintext checksum leakage:** On write, `CRC32C` is computed over `(PageID || DBSalt || envelopePrefix || PageLSN || TypeHeader || Payload)`. When encrypted, `(CRC32C || PageLSN || TypeHeader || Payload)` is sealed in place via `AES-256-GCM` (`AAD = PageID || DBSalt || envelopePrefix`) with `[Tag:16B][Nonce:12B]` written at `[UsableSize .. UsableSize+28]` (zeroing any remaining bytes `[UsableSize+28 .. 8192)`). On read, AEAD authentication/decryption runs **before** `CRC32C` verification.
  - **AES-256-GCM 96-bit random nonce write budget:** Each `(KDFSalt, DBSalt)` key derivation enforces the NIST SP 800-38D cap of **$2^{32}$ encrypted page writes** (~32 TiB cumulative write volume). Online `VACUUM` automatically rotates `(KDFSalt, DBSalt)` under the caller's 32-byte master key to reset the write budget.

---

## 3. Page 0 Superblock & Compatibility Flags

- Page 0 separates an immutable unencrypted 128-byte creation prefix (`0..127`: `Magic = "GHALA01\x00"`, `FormatMajor = 1`, `PageSize = 8192`, `ReservedBytesPerPage`, `HeaderFlags`, `ReadCompatFlags`, `WriteCompatFlags`, `DBSalt != 0`, `KDFSalt`, `KeyVerifier`, `PrefixCRC32C`) from **two 4 KiB-isolated 512-byte ping-pong mutable slots** (`512..1023` and `4096..4607`) so `<db>` Page 0 is tear-proof across 512 B and 4096 B sector power-loss crashes.
- **Compatibility bitmasks:**
  - Any unknown bit set in `ReadCompatFlags` refuses open (`rw` and `ro`).
  - Any unknown bit set in `WriteCompatFlags` allows `mode=ro` while refusing `rw`.
- **Immutable-AAD key verifier:** When encryption is enabled (`HeaderFlags` encryption bit symmetric with `ReadCompatFlags` encryption bit), `KeyVerifier` seals a fixed 16-byte verifier token under `verifierKey` whose AAD binds **only** immutable creation fields (`Page0[0:64]`), distinguishing wrong keys (`ErrInvalidKey`) from header bit-rot (`PrefixCRC32C` → `ErrCorruptSuperblock`).

---

## 4. Universal Page Envelope, MVCC WAL & Recovery Principles

- Every non-superblock page (`1 <= PageID <= 0xFFFFFFFE`) shares a 32-byte envelope (`Kind`, `Flags`, `Reserved`, `CRC32C`, `PageLSN`, 16-byte `TypeHeader`) followed by payload up to `UsableSize` and optional `ReservedTail`.
- **8192-byte Dual 4 KiB-Isolated Ping-Pong WAL Header:** `<db>-wal` begins with an `8192`-byte header isolating two 48-byte header slots in separate 4 KiB sectors (`0..47` and `4096..4143`), followed by 48-byte-headed WAL frames starting at page-aligned byte offset `8192`.
- **MVCC WAL invariants:**
  - WAL `LSN` is globally monotonic across WAL resets (`firstFrameLSN = BaseCheckpointLSN + 1`).
  - Frame types cover `Page` (including `PageID == 0` metadata updates), `Commit` (carrying authoritative `DBTotalPages` and cumulative `TxDigest` over all live `FramePage`s of `TxID`), `RollbackTo`, and `Abort`.
  - **Savepoint-guarded in-place uncommitted WAL slot reuse:** Re-spilling a `PageID` that already has an uncommitted WAL frame in the current `WriteTx` at an LSN strictly after the latest active savepoint overwrites that uncommitted WAL frame offset in place—bounding `<db>-wal` growth per transaction to `O(unique dirty pages)`.
  - Recovery replays ONLY committed `TxID`s whose `Commit.LSN > basePage0.CheckpointLSN`. `Commit.DBTotalPages` is authoritative for `TotalPages`, and `PageID == 0` WAL replay never modifies `base.CheckpointLSN` or `base.WALGeneration`.
  - **Power-loss-safe incremental checkpoint & in-place WAL reset:** Checkpointing (1) issues `wal.Sync(SyncFull)` unconditionally, writes committed dirty pages up to `safeCommitLSN <= minActiveReaderSnapshotLSN` to `<db>`, and issues `db.Sync(SyncFull)`, (2) writes the alternate 512 B Page 0 ping-pong slot (`CheckpointLSN = safeCommitLSN`, incrementing `WALGeneration` iff resetting `<db>-wal`) and issues `db.Sync(SyncFull)`, and (3) when resetting `<db>-wal` (`activeReaders == 0`), writes the new `WALGeneration` and `BaseCheckpointLSN` into the alternate 4 KiB-isolated WAL header slot and issues `wal.Sync(SyncFull)`.

---

## 5. Row Format v1, TOAST & Clustered B+Tree Principles

- **Header-Lean Row Format v1 (`internal/record`):**
  - Layout: `[FormatTag:1][Flags:1][ColCount:2][NullBitmap:ceil(ColCount/8)][ToastBitmap:ceil(ColCount/8) (present iff Flags & FlagHasToast != 0)][EndOffsets: 2*ColCount][Payload]`.
  - `NullBitmap` tracks NULLs, `EndOffsets` gives `O(1)` column slicing (`len = EndOffsets[i] - start(i)`), compact `0/1/2/4/8`-byte integer/boolean widths are inferred from `len` and schema column types, and `ToastBitmap` marks variable-length columns carrying a 20-byte TOAST pointer (`uint32` byte length + head overflow `PageID` + integrity fields).
  - Iteratively TOASTs variable-length columns `> 20 B` whenever total inline payload exceeds `65535 B` or leaf cell size exceeds `MaxInlineCellSize` (`1900 B`), before falling back to whole-row external overflow. Nested `Struct` columns use Row Format v1 recursively without inner TOAST pointers (`MaxStructBytes = 65535`).
  - Trailing columns (`colIdx >= ColCount`) added via `ALTER TABLE ADD COLUMN` resolve to catalog `initialDefault` in `O(1)`.
- **Clustered & secondary B+Trees (`internal/btree`):** Single-column `int primary_key` tables cluster directly on the primary key; all other tables cluster on a monotonic signed `int64` `RowKey` with a secondary unique B+Tree for the declared primary key. Unique indexes append big-endian `RowKey` whenever any indexed column is `NULL` so multiple `NULL` tuples coexist cleanly. Secondary B+Trees enforce `MaxIndexKeyBytes = 1900` (guaranteeing interior fanout `>= 4` across all `ReservedBytesPerPage`), support optional `INCLUDE` covering payloads, and merge/rebalance freed pages into the persistent freelist.
- **Catalog (`sys_schema`):** Stored as a normal B+Tree rooted at `Page0.SchemaRootPageID`, storing canonical DDL text plus minimal metadata so schema changes participate directly in MVCC WAL transactions.

---

## 6. Frozen Format v1 Physical, Structural & Cryptographic Limits

The limits below are fixed by Format v1's binary widths, page geometry, and cryptographic parameters:

| Layer | Limit / Constant | Frozen Value | Governing Format v1 Rule |
| :--- | :--- | :--- | :--- |
| **Database size** | `MaxTotalPages` / max `<db>` size | `4,294,967,295` pages (**~32 TiB**) | `uint32` `PageID` (`0 .. 0xFFFFFFFE`; `0xFFFFFFFF` reserved for WAL control frames) |
| **Page geometry** | `PageSize` / `UsableSize` | `8,192 B` (`7,936 .. 8,192 B` usable) | `ReservedBytesPerPage` = `0` (plaintext) or `28 .. 256` (encrypted) |
| **Table cardinality** | Max clustered `RowKey` / sequence | `9,223,372,036,854,775,807` (`2^63 - 1`) | Signed `int64` clustered table key and sequence domain |
| **WAL & metadata counters** | Max `LSN` / `TxID` / `WALGeneration` / `MetaSeq` | `2^64 - 2` (`< math.MaxUint64`) | `uint64` counters; `0xFFFFFFFFFFFFFFFF` reserved as invalid wraparound sentinel |
| **Table width** | `MaxColumns` | **`2,048` columns per table** | Guarantees worst-case TOASTed inline payload (`2048 × 20 B = 40,960 B`) fits `uint16` `EndOffsets` (`<= 65,535 B`) |
| **Nested `Struct` column** | `MaxStructBytes` | **`65,535 B` (`64 KiB - 1`)** | Nested Row Format v1 uses `uint16` `EndOffsets` and disallows inner TOAST pointers |
| **TOAST value wire width** | Wire length field | `uint32` (`<= 4 GiB` wire) | Subject to configurable runtime allocation guard (`MaxValueBytes = 256 MiB` default) |
| **B+Tree index key** | `MaxIndexKeyBytes` | **`1,900 B`** | Guarantees interior B+Tree node fanout `>= 4` with inline separator keys at `MinUsableSize = 7,936 B` |
| **AES-256-GCM key budget** | Max encrypted page writes per salt pair | **`2^32` writes (~32 TiB written)** | NIST SP 800-38D 96-bit random nonce bound per `(KDFSalt, DBSalt)`; rotated automatically by `VACUUM` |
| **Cross-process locking** | Concurrent OS processes on `<db>` | **`1 rw` OR `N ro` processes** | Whole-file advisory locks on `<db>` (no `-shm` lock-free cross-process reader sidecar) |

---

## 7. Storage Binary Byte-Offset Tables

All multi-byte integer fields in the storage layouts below are **little-endian**. Checksums use Castagnoli `CRC32C`.

### 7.1 Page 0 Superblock Layout (`PageID == 0`, `8,192` bytes)

Page 0 separates an immutable unencrypted 128-byte creation prefix (`0..127`) from two 4 KiB-isolated 512-byte ping-pong mutable slots. Unused padding regions (`128..511`, `1024..4095`, `4608..8191`) are zeroed on full page writes and ignored on read so sector tears or bit-rot in unused padding never invalidate an intact prefix and slot.

| Page 0 Byte Range | Size | Purpose |
| :--- | :---: | :--- |
| `0 .. 127` | 128 B | **Immutable Unencrypted Prefix** (sealed once at DB creation, preserved verbatim on open) |
| `128 .. 511` | 384 B | Unused padding (`0x00` on write, ignored on read; isolates `0..511` in 512 B sector 0) |
| `512 .. 1023` | 512 B | **Mutable Superblock Slot 0** (first 4 KiB page `[0..4095]`, 512 B sector 1; holds odd `MetaSeq`: `1, 3, 5, ...`) |
| `1024 .. 4095` | 3072 B | Unused padding (`0x00` on write, ignored on read) |
| `4096 .. 4607` | 512 B | **Mutable Superblock Slot 1** (second 4 KiB page `[4096..8191]`, 512 B sector 8; holds even `MetaSeq`: `2, 4, 6, ...`) |
| `4608 .. 8191` | 3584 B | Unused padding (`0x00` on write, ignored on read) |

#### A. Immutable Unencrypted Prefix (`0 .. 127`)

| Offset | Size | Field | Spec / Validation |
| :---: | :---: | :--- | :--- |
| `0..7` | 8 B | `Magic` | `"GHALA01\x00"` |
| `8..9` | 2 B | `FormatMajor` | `uint16 = 1` |
| `10..11` | 2 B | `PageSize` | `uint16 = 8192` |
| `12..13` | 2 B | `ReservedBytesPerPage` | `uint16`: `0` if plaintext; `28..256` if encrypted |
| `14..15` | 2 B | `HeaderFlags` | `uint16`: bit `0` = `HeaderFlagEncrypted (1 << 0)` |
| `16..19` | 4 B | `ReadCompatFlags` | `uint32`: bit `0` = `ReadCompatEncrypted (1 << 0)` |
| `20..23` | 4 B | `WriteCompatFlags` | `uint32`: `0` in initial Format v1 |
| `24..31` | 8 B | `DBSalt` | `uint64 != 0` |
| `32..63` | 32 B | `KDFSalt` | `[32]byte` (must be all `0x00` if plaintext) |
| `64..107` | 44 B | `KeyVerifier` | Plaintext: `[44]byte{0}`. Encrypted: `[Ciphertext:16B][Tag:16B][Nonce:12B]` sealing `"GHALA01-VERIFIER"` under `verifierKey` with `AAD = Page0[0:64]` |
| `108..123` | 16 B | `ReservedImmutable` | `[16]byte` (`0x00` on creation; preserved verbatim on open) |
| `124..127` | 4 B | `PrefixCRC32C` | `uint32 = CRC32C(Page0[0:124])` |

#### B. Mutable Superblock Slots (`Slot 0` at `512..1023`, `Slot 1` at `4096..4607`, 512 B each)

| Slot Offset | Size | Field | Spec / Validation |
| :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `SlotCRC32C` | `CRC32C(byte(slotIdx) \|\| RawPrefix[0:128] \|\| slotPlaintext[4:484])` |
| `4..11` | 8 B | `MetaSeq` | `1 <= MetaSeq < math.MaxUint64`; must satisfy `int((MetaSeq - 1) % 2) == slotIdx` |
| `12..19` | 8 B | `CheckpointLSN` | `CheckpointLSN < math.MaxUint64` (`0` at DB creation) |
| `20..27` | 8 B | `WALGeneration` | `1 <= WALGeneration < math.MaxUint64` (`1` at DB creation) |
| `28..31` | 4 B | `TotalPages` | `uint32` (`1 <= TotalPages <= MaxTotalPages`) |
| `32..35` | 4 B | `SchemaRootPageID` | `uint32` (`0` or `1 <= id < TotalPages`) |
| `36..43` | 8 B | `SchemaEpoch` | `uint64` (`< math.MaxUint64`) |
| `44..47` | 4 B | `FreeListHead` | `uint32` (`0` or `1 <= id < TotalPages`) |
| `48..51` | 4 B | `FreeListTotalPages` | `uint32`: `(FreeListHead == 0) == (FreeListTotalPages == 0)` and `FreeListTotalPages < TotalPages` |
| `52..59` | 8 B | `EncryptedPageWrites` | `uint64`: `0` when plaintext; `1 <= val <= 2^32` when encrypted |
| `60..483` | 424 B | `ReservedMutable` | `[424]byte` (`0x00` on write; covered by `SlotCRC32C` on read) |
| `484..511` | 28 B | `SlotAEADTail` | Plaintext: `[28]byte{0}`. Encrypted: `[Tag:16B][Nonce:12B]` sealing `slot[0:484]` under `pageKey` with `AAD = "GHALA01-SB-SLOT" \|\| byte(slotIdx) \|\| RawPrefix[0:128]` |

### 7.2 Universal 32-Byte Page Envelope (`1 <= PageID <= 0xFFFFFFFE`)

| Offset | Size | Field | Description |
| :---: | :---: | :--- | :--- |
| `0` | 1 B | `Kind` | `1=TableLeaf`, `2=TableInterior`, `3=IndexLeaf`, `4=IndexInterior`, `5=Overflow`, `6=FreeListTrunk`, `7=FTSSegment`, `8=FTSManifest` |
| `1` | 1 B | `Flags` | `uint8` kind-specific flags |
| `2..3` | 2 B | `Reserved` | `uint16` (`0`; non-zero rejected on read and seal) |
| `4..7` | 4 B | `CRC32C` | `CRC32C(LE32(uint32(PageID)) \|\| LE64(DBSalt) \|\| buf[0:4] \|\| buf[8:UsableSize])` |
| `8..15` | 8 B | `PageLSN` | `uint64` WAL LSN that produced this page image |
| `16..31` | 16 B | `TypeHeader` | `[16]byte` kind-owned header |
| `32..UsableSize-1` | `UsableSize-32` | `Payload` | `7,904 .. 8,160` bytes |
| `UsableSize..8191` | `ReservedBytesPerPage` | `ReservedTail` | Plaintext: `0` B. Encrypted: `[Tag:16B][Nonce:12B]` at `[UsableSize .. UsableSize+28]`, followed by `ReservedBytesPerPage-28` zero-padded bytes |

### 7.3 FreeList Trunk Page Layout (`KindFreeListTrunk = 6`)

| Offset | Size | Field | Description |
| :---: | :---: | :--- | :--- |
| `0` | 1 B | `Kind` | `6` (`KindFreeListTrunk`) |
| `1` | 1 B | `Flags` | `0` (non-zero rejected) |
| `2..3` | 2 B | `Reserved` | `0` (non-zero rejected) |
| `16..19` | 4 B | `NextTrunkPageID` | `TypeHeader[0..3]`: `0` if tail trunk, else `1 <= id <= 0xFFFFFFFE` (`0xFFFFFFFF` rejected) |
| `20..23` | 4 B | `EntryCount` | `TypeHeader[4..7]`: `uint32 <= (UsableSize - 32) / 4` |
| `24..31` | 8 B | `Reserved` | `TypeHeader[8..15]`: `[8]byte{0}` (non-zero rejected) |
| `32..32+4*EntryCount-1` | `4*EntryCount` B | `Entries` | `EntryCount` little-endian `uint32` free leaf `PageID`s (`1 <= id <= 0xFFFFFFFE`) |

### 7.4 Dual-Slot Ping-Pong WAL Header (`8,192` bytes)

- **WAL Header Slot 0:** bytes `0 .. 47` (`48..4095` zero-padded; holds odd `WALGeneration`: `1, 3, 5, ...`).
- **WAL Header Slot 1:** bytes `4096 .. 4143` (`4144..8191` zero-padded; holds even `WALGeneration`: `2, 4, 6, ...`).

| Slot Offset | Size | Field | Spec / Validation |
| :---: | :---: | :--- | :--- |
| `0..7` | 8 B | `Magic` | `"GHALAWAL"` |
| `8..9` | 2 B | `WALFormatVersion` | `uint16 = 1` |
| `10..11` | 2 B | `PageSize` | `uint16 = 8192` |
| `12..15` | 4 B | `Flags` | `uint32`: bit `0` = `WALFlagEncrypted (1 << 0)` |
| `16..23` | 8 B | `DBSalt` | `uint64 != 0` |
| `24..31` | 8 B | `WALGeneration` | `1 <= WALGeneration < math.MaxUint64`; must satisfy `int((WALGeneration - 1) % 2) == slotIdx` |
| `32..39` | 8 B | `BaseCheckpointLSN` | `BaseCheckpointLSN < math.MaxUint64` (`firstFrameLSN = BaseCheckpointLSN + 1`) |
| `40..43` | 4 B | `Reserved` | `uint32 = 0` |
| `44..47` | 4 B | `HeaderCRC32C` | `CRC32C(byte(slotIdx) \|\| slot[0:44])` |

### 7.5 48-Byte WAL Frame Header (`offset >= 8192`)

- `Page` (`FrameType = 1`) is `48 + 8192 = 8,240` bytes (`0 <= PageID <= 0xFFFFFFFE`).
- Control frames (`Commit = 2`, `RollbackTo = 3`, `Abort = 4`) are `48` bytes (`PayloadSize = 0`, `PageID = 0xFFFFFFFF`).

| Offset | Size | Field | Spec / Validation |
| :---: | :---: | :--- | :--- |
| `0` | 1 B | `FrameType` | `1=Page`, `2=Commit`, `3=RollbackTo`, `4=Abort` |
| `1` | 1 B | `FrameFlags` | `uint8 = 0` (non-zero invalid) |
| `2..3` | 2 B | `Reserved` | `uint16 = 0` (non-zero invalid) |
| `4..7` | 4 B | `PageID` | `0..0xFFFFFFFE` iff `Page`; `0xFFFFFFFF` iff control frame |
| `8..15` | 8 B | `LSN` | `uint64 < math.MaxUint64` |
| `16..23` | 8 B | `TxID` | `1 <= TxID < math.MaxUint64` |
| `24..31` | 8 B | `Aux64` | `RollbackTo`: `RollbackTargetLSN < LSN`. `Commit`: `EncryptedPageWrites` (`0` if plaintext; `<= 2^32` if encrypted). `0` on `Page` / `Abort` |
| `32..35` | 4 B | `DBTotalPages` | `uint32 >= 1` on `Commit` (authoritative post-tx `TotalPages`); `0` otherwise |
| `36..39` | 4 B | `TxDigest` | `uint32` on `Commit` (`0` otherwise): `CRC32C` over `(LE64(uint64(walOffset)) \|\| LE32(HeaderCRC32C) \|\| LE32(PayloadCRC32C))` across every non-unwound `Page` frame of `TxID` in ascending `walOffset` order |
| `40..43` | 4 B | `PayloadCRC32C` | `Page`: `CRC32C(LE64(DBSalt) \|\| LE64(WALGeneration) \|\| onDiskPage[0:8192])`; control frames: `0` |
| `44..47` | 4 B | `HeaderCRC32C` | `CRC32C(LE64(DBSalt) \|\| LE64(WALGeneration) \|\| frameHdr[0:44])` |

### 7.6 Overflow Page Layout (`KindOverflow = 5`)

Every out-of-line TOAST or overflow chain page (`Kind = 5`, `Flags = 0`, `Reserved = 0`) uses the standard 32-byte envelope followed by `ChunkBytes` payload bytes:

| `TypeHeader` Offset | Page Offset | Size | Field | Spec & Validation |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | `16..19` | 4 B | `NextOverflowPageID` | `uint32` LE: `0` on the final chunk (`ChainSeq == ChunkCount - 1`), else `1 <= id < TotalPages` (`id != SchemaRootPageID`) |
| `4..5` | `20..21` | 2 B | `ChunkBytes` | `uint16` LE: `1 <= ChunkBytes <= UsableSize - 32` (`7,904 .. 8,160` bytes) |
| `6..7` | `22..23` | 2 B | `Reserved` | `uint16` LE: `0` on write; non-zero rejected on read |
| `8..11` | `24..27` | 4 B | `ChainSeq` | `uint32` LE: `0`-based chunk sequence number (`0 .. ChunkCount - 1`) |
| `12..15` | `28..31` | 4 B | `Reserved2` | `uint32` LE: `0` on write; non-zero rejected on read |
| — | `32..32+ChunkBytes-1` | `ChunkBytes` | `Payload` | Raw slice of the TOASTed value; unused tail bytes in `[32+ChunkBytes .. UsableSize)` are zeroed on write |

### 7.7 Clustered Table B+Tree Page Layouts (`KindTableLeaf = 1`, `KindTableInterior = 2`)

Both table B+Tree page kinds (`Flags = 0`, `Reserved = 0`) share a uniform slotted-page layout inside `Payload` (`[32 .. UsableSize-1]`, length `PayloadLen = UsableSize - 32`, `7,904 .. 8,160` bytes): a little-endian `uint16` `SlotDirectory` growing upward from payload offset `0` (`2 * CellCount` bytes) and packed variable- or fixed-size cells growing downward from `PayloadLen` starting at `CellContentStart`. Tree depth is bounded by `MaxTreeDepth = 32`.

#### A. Table Leaf Page (`KindTableLeaf = 1`)

| `TypeHeader` Offset | Page Offset | Size | Field | Spec & Validation |
| :---: | :---: | :---: | :--- | :--- |
| `0..1` | `16..17` | 2 B | `CellCount` | `uint16` LE: number of live slots (`2*CellCount <= CellContentStart`) |
| `2..3` | `18..19` | 2 B | `CellContentStart` | `uint16` LE: payload-relative start of cell area (`<= PayloadLen`) |
| `4..5` | `20..21` | 2 B | `FragmentedFree` | `uint16` LE: reclaimed gap bytes inside `[CellContentStart .. PayloadLen)` |
| `6..7` | `22..23` | 2 B | `Reserved` | `uint16` LE: `0` on write; non-zero rejected on read |
| `8..11` | `24..27` | 4 B | `PrevLeaf` | `uint32` LE `PageID`: `0` on leftmost leaf, else `1 <= id < TotalPages` |
| `12..15` | `28..31` | 4 B | `NextLeaf` | `uint32` LE `PageID`: `0` on rightmost leaf, else `1 <= id < TotalPages` |

Each `SlotDirectory[i]` (`uint16` LE at `Payload[2*i : 2*i+2]`) points to a leaf cell in strictly ascending `Key` order:

| Cell Offset | Size | Field | Spec & Validation |
| :---: | :---: | :--- | :--- |
| `0..7` | 8 B | `Key` | `int64` clustered row key stored as `uint64` LE |
| `8` | 1 B | `CellFlags` | `0 = InlineRow`, `1 = OverflowToastPointer`; values `> 1` rejected |
| `9..10` | 2 B | `PayloadLen` | `uint16` LE: `0 <= PayloadLen <= 1900` (`MaxInlineCellSize`) when `CellFlags = 0`; `20` (`ToastPointerSize`) when `CellFlags = 1` |
| `11..11+PayloadLen-1` | `PayloadLen` B | `CellPayload` | Raw inline row bytes (`CellFlags = 0`) or 20-byte `ToastPointer` (`CellFlags = 1`) |

At `MinUsableSize = 7,936` B (`PayloadLen = 7,904` B), up to `4` maximum-size inline cells (`4 × (11 + 1900 + 2) = 7,652 <= 7,904`) fit on one leaf page. Rows exceeding `1,900` B fall back automatically to whole-row out-of-line `KindOverflow` chains referenced by the 20-byte `ToastPointer`.

#### B. Table Interior Page (`KindTableInterior = 2`)

| `TypeHeader` Offset | Page Offset | Size | Field | Spec & Validation |
| :---: | :---: | :---: | :--- | :--- |
| `0..1` | `16..17` | 2 B | `CellCount` | `uint16` LE: number of separator cells (`CellCount + 1` total children) |
| `2..3` | `18..19` | 2 B | `CellContentStart` | `uint16` LE: payload-relative start of cell area (`<= PayloadLen`) |
| `4..5` | `20..21` | 2 B | `FragmentedFree` | `uint16` LE: reclaimed gap bytes inside `[CellContentStart .. PayloadLen)` |
| `6..7` | `22..23` | 2 B | `Reserved` | `uint16` LE: `0` on write; non-zero rejected on read |
| `8..11` | `24..27` | 4 B | `RightChild` | `uint32` LE `PageID`: `1 <= id < TotalPages` (subtree for keys `>= SeparatorKey[CellCount-1]`) |
| `12..15` | `28..31` | 4 B | `Reserved2` | `uint32` LE: `0` on write; non-zero rejected on read |

Each `SlotDirectory[i]` (`uint16` LE at `Payload[2*i : 2*i+2]`) points to a fixed `12`-byte interior cell in strictly ascending `SeparatorKey` order:

| Cell Offset | Size | Field | Spec & Validation |
| :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `LeftChild` | `uint32` LE `PageID`: `1 <= id < TotalPages` (subtree for keys `< SeparatorKey`) |
| `4..11` | 8 B | `SeparatorKey` | `int64` separator key stored as `uint64` LE |

At `MinUsableSize = 7,936` B (`PayloadLen = 7,904` B), a `TableInterior` page holds up to `564` separator cells (`565` child pointers, far exceeding the minimum fanout of `4`).

### 7.8 Secondary, Unique & Covering Index B+Tree Page Layouts (`KindIndexLeaf = 3`, `KindIndexInterior = 4`)

Secondary, unique, and covering (`INCLUDE`) index B+Tree pages (`Flags = 0`, `Reserved = 0`) use the same slotted-page structure inside `Payload` (`[32 .. UsableSize-1]`, length `PayloadLen = UsableSize - 32`, `7,904 .. 8,160` bytes) and `MaxTreeDepth = 32` bound as Table B+Tree pages.

- **Key domain & total order:** Keys are unsigned lexicographic memcomparable byte slices (`0 <= KeyLen <= MaxIndexKeyBytes = 1,900`). Every B+Tree entry carries `(Key, RowKey)` ordered lexicographically by `Key` (`bytes.Compare`) with ties broken by signed `int64` `RowKey`.
- **Dynamic expression key encoding (`Dynamic = true`):** Keys whose static expression type is `TypeUnknown` (such as `json.get`) encode `NULL` with the standard `0x00`/`0x02` marker (`NullsFirst`/`NullsLast`) and non-`NULL` values with `0x01` (`keyNonNull`) followed by a 1-byte family tag and type payload (all bit-inverted via `^byte` across tag and payload when `Desc = true`):
  - `0x01`: `Bool` (`0x00`/`0x01`, 1 B)
  - `0x02`: unified `Number` (`Int64` + `Float64`), encoded as 8-byte sortable canonical IEEE-754 `float64` (`-0.0 -> +0.0`, `NaN -> canonical NaN`) followed by a 2-byte big-endian signed residual delta (`int16(delta) ^ 0x8000`, `0` for `Float64` or exact `Int64`, `-512..+512` for non-exact `Int64`, with `2^63` saturating `int64` differences computed unsigned above `MaxInt64 - 512`) so `Int(1)` and `Float(1.0)` share identical key bytes
  - `0x03`: `Text` (`0x00`-escaped UTF-8 + `0x00 0x00`)
  - `0x04`: `Blob` (`0x00`-escaped bytes + `0x00 0x00`)
  - `0x05`: `Date` (`int32` sign-flipped, 4 B)
  - `0x06`: `Time` (`uint64` nanoseconds, 8 B)
  - `0x07`: `Timestamp` (8-byte `sec` sign-flipped + 4-byte `nsec`, 12 B)
  - `0x08`: `UUID` (16 B)
  - `0x09`: `Enum` (`int16` sign-flipped, 2 B)
- **Unique vs. non-unique & `NULL` disambiguation:** Non-unique indexes order and store entries by `(Key, RowKey)`. Unique indexes set `HasNullKey` (`CellFlags` bit `1`) whenever any indexed column is `NULL` so multiple `NULL`-containing tuples coexist cleanly ordered by `(Key, RowKey)`, whereas entries without `HasNullKey` enforce uniqueness on `Key` alone.

#### A. Index Leaf Page (`KindIndexLeaf = 3`)

| `TypeHeader` Offset | Page Offset | Size | Field | Spec & Validation |
| :---: | :---: | :---: | :--- | :--- |
| `0..1` | `16..17` | 2 B | `CellCount` | `uint16` LE: number of live slots (`2*CellCount <= CellContentStart`) |
| `2..3` | `18..19` | 2 B | `CellContentStart` | `uint16` LE: payload-relative start of cell area (`<= PayloadLen`) |
| `4..5` | `20..21` | 2 B | `FragmentedFree` | `uint16` LE: reclaimed gap bytes inside `[CellContentStart .. PayloadLen)` |
| `6..7` | `22..23` | 2 B | `Reserved` | `uint16` LE: `0` on write; non-zero rejected on read |
| `8..11` | `24..27` | 4 B | `PrevLeaf` | `uint32` LE `PageID`: `0` on leftmost leaf, else `1 <= id < TotalPages` (`id != SelfID`, `PrevLeaf != NextLeaf` when non-zero) |
| `12..15` | `28..31` | 4 B | `NextLeaf` | `uint32` LE `PageID`: `0` on rightmost leaf, else `1 <= id < TotalPages` (`id != SelfID`, `PrevLeaf != NextLeaf` when non-zero) |

Each `SlotDirectory[i]` (`uint16` LE at `Payload[2*i : 2*i+2]`) points to an index leaf cell in strictly ascending `(Key, RowKey)` order:

| Cell Offset | Size | Field | Spec & Validation |
| :---: | :---: | :--- | :--- |
| `0..1` | 2 B | `KeyLen` | `uint16` LE: `0 <= KeyLen <= 1,900` (`MaxIndexKeyBytes`) |
| `2..9` | 8 B | `RowKey` | `int64` clustered table row key stored as `uint64` LE |
| `10` | 1 B | `CellFlags` | Bit `0` (`0x01`): `IncludeOverflow` (`0 = InlineInclude`, `1 = OverflowToastPointer`); bit `1` (`0x02`): `HasNullKey`; bits `2..7` must be `0` (`> 3` rejected) |
| `11..12` | 2 B | `IncludeLen` | `uint16` LE: inline `INCLUDE` byte length (`13 + KeyLen + IncludeLen <= 1,900` when `IncludeLen > 0` and `IncludeOverflow = 0`), or `20` (`ToastPointerSize`) when `IncludeOverflow = 1` |
| `13..13+KeyLen-1` | `KeyLen` B | `Key` | Unsigned lexicographic memcomparable key bytes |
| `13+KeyLen..13+KeyLen+IncludeLen-1` | `IncludeLen` B | `IncludePayload` | Raw inline `INCLUDE` bytes (`IncludeOverflow = 0`) or 20-byte `ToastPointer` (`IncludeOverflow = 1`) |

When `IncludePayload` is non-empty and `13 + KeyLen + len(include) > 1,900` (`MaxInlineCellSize`), the entire `INCLUDE` payload is written out-of-line to a `KindOverflow` chain referenced by its 20-byte `ToastPointer`. At `MinUsableSize = 7,936` B (`PayloadLen = 7,904` B), a worst-case leaf cell (`KeyLen = 1,900` plus a 20-byte `ToastPointer` = `1,933` B + `2` B slot = `1,935` B) fits `floor(7,904 / 1,935) = 4` cells per leaf page (`4 × 1,935 = 7,740 <= 7,904`).

#### B. Index Interior Page (`KindIndexInterior = 4`)

| `TypeHeader` Offset | Page Offset | Size | Field | Spec & Validation |
| :---: | :---: | :---: | :--- | :--- |
| `0..1` | `16..17` | 2 B | `CellCount` | `uint16` LE: number of separator cells (`CellCount + 1` total children) |
| `2..3` | `18..19` | 2 B | `CellContentStart` | `uint16` LE: payload-relative start of cell area (`<= PayloadLen`) |
| `4..5` | `20..21` | 2 B | `FragmentedFree` | `uint16` LE: reclaimed gap bytes inside `[CellContentStart .. PayloadLen)` |
| `6..7` | `22..23` | 2 B | `Reserved` | `uint16` LE: `0` on write; non-zero rejected on read |
| `8..11` | `24..27` | 4 B | `RightChild` | `uint32` LE `PageID`: `1 <= id < TotalPages` (subtree for entries `>= (SeparatorKey[CellCount-1], SeparatorRowKey[CellCount-1])`) |
| `12..15` | `28..31` | 4 B | `Reserved2` | `uint32` LE: `0` on write; non-zero rejected on read |

Each `SlotDirectory[i]` (`uint16` LE at `Payload[2*i : 2*i+2]`) points to a variable-length interior separator cell in strictly ascending `(SeparatorKey, SeparatorRowKey)` order:

| Cell Offset | Size | Field | Spec & Validation |
| :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `LeftChild` | `uint32` LE `PageID`: `1 <= id < TotalPages` (subtree for entries `< (SeparatorKey, SeparatorRowKey)`) |
| `4..5` | 2 B | `KeyLen` | `uint16` LE: `0 <= KeyLen <= 1,900` (`MaxIndexKeyBytes`) |
| `6..13` | 8 B | `SeparatorRowKey` | `int64` separator row key stored as `uint64` LE |
| `14..14+KeyLen-1` | `KeyLen` B | `SeparatorKey` | Unsigned lexicographic memcomparable separator key bytes |

At `MinUsableSize = 7,936` B (`PayloadLen = 7,904` B), a worst-case interior separator cell (`KeyLen = 1,900`) occupies `14 + 1,900 = 1,914` B (`+ 2` B slot = `1,916` B), yielding `floor(7,904 / 1,916) = 4` separator cells (`4 × 1,916 = 7,664 <= 7,904`, `240` B spare) and `5` child pointers, strictly satisfying the Format v1 minimum interior fanout of `4` across all `ReservedBytesPerPage` settings (`0` and `28..256`).

### 7.9 Full-Text Index Layouts (`KindFTSSegment = 7`, `KindFTSManifest = 8`)

Both full-text index page kinds (`Flags = 0`, `Reserved = 0`) use the universal 32-byte envelope and stream contiguous little-endian logical byte buffers across linked chains of `ChunkLen`-sized payload slices (`PayloadLen = UsableSize - 32`, `7,904 .. 8,160` bytes; unused tail `[32+ChunkLen .. UsableSize)` is zeroed on write).

#### A. Shared Linked-Chain `TypeHeader` (`KindFTSSegment = 7` and `KindFTSManifest = 8`)

| `TypeHeader` Offset | Page Offset | Size | Field | Spec & Validation |
| :---: | :---: | :---: | :--- | :--- |
| `0..3` | `16..19` | 4 B | `NextPageID` | `uint32` LE: `0` on tail page, else `1 <= id < TotalPages` (`id != SchemaRootPageID`, `id != SelfID`) |
| `4..5` | `20..21` | 2 B | `ChunkLen` | `uint16` LE: `1 <= ChunkLen <= PayloadLen` |
| `6..7` | `22..23` | 2 B | `Reserved` | `uint16` LE: `0` on write; non-zero rejected on read |
| `8..11` | `24..27` | 4 B | `PageSeq` | `uint32` LE: `0`-based chunk sequence number (`0 .. PageCount - 1`) |
| `12..15` | `28..31` | 4 B | `Reserved2` | `uint32` LE: `0` on write; non-zero rejected on read |
| — | `32..32+ChunkLen-1` | `ChunkLen` B | `Payload` | Contiguous slice of the logical manifest or segment stream |

#### B. Manifest Stream (`KindFTSManifest = 8`)

The manifest stream starts at `manifestID` (`PageSeq = 0`) and spans continuation pages when `FieldCount` (up to `2,048`) or `SegmentCount` exceeds one page.

| Stream Offset | Size | Field | Spec & Validation |
| :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `Magic` | `"GFTM"` |
| `4..5` | 2 B | `Version` | `uint16` LE = `1` |
| `6` | 1 B | `TokenizerKind` | `1 = words`, `2 = trigram`; other values rejected |
| `7` | 1 B | `Reserved` | `uint8 = 0`; non-zero rejected |
| `8..11` | 4 B | `FieldCount` | `uint32` LE: `1 <= FieldCount <= 2,048` |
| `12..19` | 8 B | `LiveDocCount` | `uint64` LE: exact live document count across all segments |
| `20..27` | 8 B | `NextSegmentID` | `uint64` LE: `1 <= NextSegmentID < math.MaxUint64` |
| `28..31` | 4 B | `SegmentCount` | `uint32` LE: number of `SegmentMeta` records following `TotalFieldLens` |
| `32..35` | 4 B | `StreamCRC32C` | `uint32` LE: Castagnoli `CRC32C(stream[0:32] \|\| stream[36:end])` |
| `36..39` | 4 B | `Reserved2` | `uint32` LE = `0`; non-zero rejected |
| `40..40+8*FieldCount-1` | `8*FieldCount` B | `TotalFieldLens` | `FieldCount` `uint64` LE total token counts across live documents |
| `40+8*FieldCount..end` | `36*SegmentCount` B | `Segments` | `SegmentCount` fixed `36`-byte `SegmentMeta` records in strictly ascending `SegmentID` order |

Each `36`-byte `SegmentMeta` record is laid out as:

| Record Offset | Size | Field | Spec & Validation |
| :---: | :---: | :--- | :--- |
| `0..7` | 8 B | `SegmentID` | `uint64` LE: `1 <= SegmentID < NextSegmentID`, strictly ascending |
| `8` | 1 B | `Tier` | `uint8` compaction tier (`0` for fresh flushes) |
| `9` | 1 B | `Reserved` | `uint8 = 0`; non-zero rejected |
| `10..11` | 2 B | `Reserved2` | `uint16` LE = `0`; non-zero rejected |
| `12..15` | 4 B | `DocCount` | `uint32` LE: number of `DocMeta` entries in this segment |
| `16..19` | 4 B | `TombstoneCount` | `uint32` LE: number of sorted tombstoned `RowKey`s in this segment |
| `20..23` | 4 B | `HeadPageID` | `uint32` LE `PageID`: `1 <= id < TotalPages` (`id != SchemaRootPageID`) |
| `24..27` | 4 B | `PageCount` | `uint32` LE >= `1` |
| `28..35` | 8 B | `StreamByteLen` | `uint64` LE >= `88` |

#### C. Segment Stream (`KindFTSSegment = 7`)

Each immutable segment encodes an `88`-byte header followed contiguously by `DocMeta`, `Tombstones`, `TermDictionary`, `BlockDirectory`, and `Postings`. Across active segments, the newest `SegmentID` containing a `RowKey` in either `DocMeta` or `Tombstones` supersedes all older segments for that `RowKey`.

| Stream Offset | Size | Field | Spec & Validation |
| :---: | :---: | :--- | :--- |
| `0..3` | 4 B | `Magic` | `"GFTS"` |
| `4..5` | 2 B | `Version` | `uint16` LE = `1` |
| `6` | 1 B | `TokenizerKind` | `1 = words`, `2 = trigram` (must match manifest) |
| `7` | 1 B | `Flags` | `uint8 = 0`; non-zero rejected |
| `8..15` | 8 B | `SegmentID` | `uint64` LE (must match `SegmentMeta.SegmentID`) |
| `16..19` | 4 B | `FieldCount` | `uint32` LE: `1 <= FieldCount <= 2,048` (must match manifest) |
| `20..23` | 4 B | `DocCount` | `uint32` LE |
| `24..27` | 4 B | `TombstoneCount` | `uint32` LE |
| `28..31` | 4 B | `TermCount` | `uint32` LE (`0` when `DocCount == 0`) |
| `32..39` | 8 B | `DocMetaOffset` | `uint64` LE = `88` |
| `40..47` | 8 B | `TombstoneOffset` | `uint64` LE = `88 + DocCount * (8 + 4 * FieldCount)` |
| `48..55` | 8 B | `DictOffset` | `uint64` LE = `TombstoneOffset + TombstoneCount * 8` |
| `56..63` | 8 B | `BlockDirOffset` | `uint64` LE >= `DictOffset` |
| `64..71` | 8 B | `PostingsOffset` | `uint64` LE >= `BlockDirOffset` |
| `72..79` | 8 B | `TotalByteLen` | `uint64` LE >= `PostingsOffset` (must equal `SegmentMeta.StreamByteLen`) |
| `80..83` | 4 B | `StreamCRC32C` | `uint32` LE: Castagnoli `CRC32C(stream[0:80] \|\| stream[84:TotalByteLen])` |
| `84..87` | 4 B | `Reserved` | `uint32` LE = `0`; non-zero rejected |

1. **Sorted `DocMeta` (`DocMetaOffset .. TombstoneOffset`):** `DocCount` entries of `8 + 4 * FieldCount` bytes in strictly ascending `RowKey` (`int64` as `uint64` LE) order, each storing `(RowKey uint64 LE, FieldLens [FieldCount]uint32 LE)`.
2. **Sorted `Tombstones` (`TombstoneOffset .. DictOffset`):** `TombstoneCount` `uint64` LE `RowKey`s in strictly ascending `int64` order, disjoint from `DocMeta` within the same segment.
3. **Sorted `TermDictionary` (`DictOffset .. BlockDirOffset`):** `TermCount` entries in strictly ascending UTF-8 `Term` byte order:
   - `TermLen` (`uint32` LE >= `1`) | `Term` (valid UTF-8) | `DocFreq` (`uint32` LE in `1..DocCount`) | `BlockStartIdx` (`uint32` LE sequential index into `BlockDirectory`) | `BlockCount` (`uint32` LE = `ceil(DocFreq / 128)`) | `TermFieldBounds` (`FieldCount` × `(MaxTF uint32 LE, MinFieldLen uint32 LE)`).
4. **Block Directory (`BlockDirOffset .. PostingsOffset`, `BlockSize = 128` docs/block):** `totalBlocks` fixed entries of `20 + 8 * FieldCount` bytes:
   - `0..7` (`8` B): `MaxRowKey` (`int64` as `uint64` LE, strictly ascending across blocks of a term)
   - `8..15` (`8` B): `PostingsRelOffset` (`uint64` LE relative to `PostingsOffset`)
   - `16..19` (`4` B): `PostingsLen` (`uint32` LE >= `1`)
   - `20..20+8*FieldCount-1`: `FieldBounds` (`FieldCount` × `(MaxTF uint32 LE, MinFieldLen uint32 LE)` computed strictly over documents in the block where `tf[f] > 0`; `MaxTF = 0, MinFieldLen = 0` when no document in the block matches in field `f`).
5. **Postings (`PostingsOffset .. TotalByteLen`):** Contiguous delta-varint posting blocks. Within each block (`m = min(128, DocFreq - b*128)` entries):
   - Entry `0` `RowKey`: ZigZag `varint(RowKey)`; entry `i > 0`: `uvarint(uint64(RowKey) - uint64(prevRowKey))` (`>= 1`).
   - `activeFieldCount`: `uvarint` (`1..FieldCount`), followed by `activeFieldCount` entries in strictly ascending `fieldIdx` order: `fieldIdx` (`uvarint`), `tf` (`uvarint >= 1`), and when `TokenizerKind = words`, `tf` ascending token positions encoded as `uvarint(pos_0)` followed by `tf - 1` positive deltas `uvarint(pos_j - pos_{j-1})` (`>= 1`; omitted for `TokenizerKind = trigram`).
