# Ghala Format v1 Architectural Specification

> **Status:** High-Level Architectural Contract (Updated Post-Audit)  
> **Note:** Cross-phase architectural invariants are frozen here. Concrete byte-offset tables and wire protocols are pinned in **`docs/PHASE_1_PLAN.md`** (`page`, `pager`, MVCC WAL) and **`docs/PHASE_2_PLAN.md`** (`record`, TOAST, `btree`), and updated here as those phases ship and pass `simvfs` DST verification.

---

## 1. File & Sidecar Naming

Given a base database path `<db>`:

- **Base database file:** `<db>`
- **MVCC Write-Ahead Log:** `<db>-wal` — reused in place across checkpoints via dual ping-pong WAL headers (no `.tmp` sidecar or `Rename`/`SyncDir` churn on checkpoint reset; shrunk/truncated only during `VACUUM`).
- **Process coordination:** Advisory file locking (`flock` on Unix, `LockFileEx` on Windows) directly on `<db>`. No separate `-lock` sidecar is used.

---

## 2. Global Constants, Checksums & Encryption Model

- **Page size:** Fixed `8192` bytes (`PageSize = 8192`).
- **Endianness:** Little-endian everywhere on disk, except memcomparable B+Tree index keys and big-endian `RowKey` suffixes inside index keys.
- **Checksums:** Hardware-accelerated `CRC32C` (Castagnoli).
- **PageID domain:** Valid database `PageID`s span `0 .. 0xFFFFFFFE` (~32 TiB maximum file size), reserving `0xFFFFFFFF` strictly as the WAL control-frame sentinel. Page `0` is the database superblock; system, B+Tree, overflow, freelist, and FTS pages start at `PageID = 1`.
- **Reserved tail & encryption at rest:**
  - `ReservedBytesPerPage` is `0` when plaintext and `28 .. 256` when encrypted (`UsableSize = PageSize - ReservedBytesPerPage >= 7936`).
  - Encryption uses pure-Go stdlib `AES-256-GCM` with `HKDF-SHA256` key derivation (`KDFSalt` + `DBSalt`) and domain-separated subkeys (`verifierKey` vs. `pageKey`).
  - **Full-page `CRC32C` + zero plaintext checksum leakage:** On write, `CRC32C` is computed over `(PageID || DBSalt || envelopePrefix || PageLSN || TypeHeader || Payload)` so `PageLSN` and `TypeHeader` are protected in both plaintext and encrypted modes. When encryption is enabled, `(CRC32C || PageLSN || TypeHeader || Payload)` is encrypted together via AEAD (with `AAD = PageID || DBSalt || envelopePrefix`), writing `[Nonce || Tag]` into `ReservedTail`. On read, AEAD authentication/decryption runs before `CRC32C` verification.

---

## 3. Page 0 Superblock & Compatibility Flags *(Byte Offsets Pinned in Phase 1)*

- Page 0 keeps an unencrypted header prefix (128 bytes) so an opener can inspect magic (`"GHALA01\x00"`), `FormatMajor = 1`, `PageSize = 8192`, `ReservedBytesPerPage`, `HeaderFlags`, `ReadCompatFlags`, `WriteCompatFlags`, `DBSalt != 0`, and `KDFSalt` before decrypting any page.
- **Compatibility bitmasks:**
  - Any unknown bit set in `ReadCompatFlags` refuses open (`rw` and `ro`).
  - Any unknown bit set in `WriteCompatFlags` allows `mode=ro` while refusing `rw`.
- **Immutable-AAD key verifier:** When encryption is enabled (`HeaderFlags` encryption bit symmetric with `ReadCompatFlags` encryption bit), Page 0 holds an AES-256-GCM verifier block whose AAD binds **only** immutable creation fields (`Magic`, `FormatMajor`, `PageSize`, `ReservedBytesPerPage`, `HeaderFlags`, `ReadCompatFlags`, `WriteCompatFlags`, `DBSalt`, `KDFSalt`)—never mutable fields such as `CheckpointLSN`, `TotalPages`, `FreeListHead`, `SchemaEpoch`, or `WALGeneration`.

---

## 4. Universal Page Envelope, MVCC WAL & Recovery Principles *(Byte Offsets Pinned in Phase 1)*

- Every non-superblock page (`1 <= PageID <= 0xFFFFFFFE`) shares a 32-byte envelope (`PageType`, `PageFlags`, `CRC32C`, `PageLSN`, 16-byte `TypeHeader`) followed by payload up to `UsableSize` and optional `ReservedTail`.
- **96-byte Dual Ping-Pong WAL Header:** `<db>-wal` begins with two 48-byte header slots (`0..47` and `48..95`), followed by 48-byte-headed WAL frames starting at byte offset `96`. The active WAL header is the valid-CRC slot with the higher `WALGeneration` (allowing tear-proof in-place WAL generation resets without file creation, `Rename`, or `SyncDir`).
- **MVCC WAL invariants:**
  - WAL `LSN` is globally monotonic across WAL resets (`firstFrameLSN = BaseCheckpointLSN + 1`).
  - Frame types cover `Page` (including `PageID == 0` superblock updates), `Commit`, `RollbackTo` (savepoint unwind within an active `TxID`, carrying 8-byte `uint64` `RollbackTargetLSN`), and `Abort`.
  - **In-place uncommitted WAL slot reuse:** Because uncommitted frames of the single active `WriteTx` are invisible to snapshot readers, re-spilling a `PageID` that already has an uncommitted WAL frame in the current `WriteTx` at an LSN strictly after the latest active savepoint overwrites that uncommitted WAL frame offset in place—bounding `<db>-wal` growth per transaction to `O(unique dirty pages)`.
  - Recovery treats `WALHeader.WALGeneration < Page0.WALGeneration` (or zero valid header slots when `Page0.CheckpointLSN` is current and WAL is uninitialized) as an obsolete pre-reset WAL (empty/reset on `rw` open), rejects `WALHeader.WALGeneration > Page0.WALGeneration`, and otherwise scans frames from offset `96`, stopping at the first invalid/torn/stale-generation frame (since `WALGeneration` is mixed into each frame's `HeaderCRC32C`).
  - Recovery replays ONLY committed `TxID`s whose `Commit.LSN > basePage0.CheckpointLSN` (excluding frames unwound by `RollbackTo` within that `TxID`). `Commit.DBTotalPages` is authoritative for `TotalPages`, and `PageID == 0` WAL replay never advances or regresses `base.CheckpointLSN` or `base.WALGeneration`.
  - **Power-loss-safe checkpoint & in-place WAL reset:** Checkpointing (1) issues `wal.Sync(SyncFull)` first (even when commit durability is `process-crash`), writes dirty base data/tree pages up to `CheckpointLSN`, and issues `db.Sync(SyncFull)`, (2) increments `Page0.WALGeneration` (when resetting WAL), updates `Page0.CheckpointLSN`, writes Page 0, and issues `db.Sync(SyncFull)`, and (3) writes the new `WALGeneration` and `BaseCheckpointLSN` into the alternate ping-pong WAL header slot and syncs `<db>-wal`.

---

## 5. Row Format v1, TOAST & Clustered B+Tree Principles *(Layouts Pinned in Phase 2)*

- **Header-Lean Row Format v1 (`internal/record`):**
  - Layout: `[FormatTag:1][Flags:1][ColCount:2][NullBitmap:ceil(ColCount/8)][ToastBitmap:ceil(ColCount/8) (present iff Flags & FlagHasToast != 0)][EndOffsets: 2*ColCount][Payload]`.
  - Eliminates per-column `SerialTypes` overhead: `NullBitmap` tracks NULLs, `EndOffsets` gives true `O(1)` column slicing (`len = EndOffsets[i] - start(i)`), compact `0/1/2/4/8`-byte integer/boolean widths are inferred directly from `len` and catalog column types, and `ToastBitmap` marks variable-length columns carrying a 20-byte TOAST pointer instead of inline bytes.
  - Iteratively TOASTs variable-length columns `> 20 B` whenever total payload exceeds `65535 B` or leaf cell size exceeds `MaxInlineCellSize` (`1900 B`), before falling back to whole-row external overflow. Nested `Struct` columns use Row Format v1 recursively without inner TOAST pointers (oversized structs TOAST at the outer column).
  - Trailing columns (`colIdx >= ColCount`) added via `ALTER TABLE ADD COLUMN` resolve to catalog `initialDefault` in `O(1)`.
- **Clustered B+Tree tables (`internal/btree`):** Single-column `int primary_key` tables cluster directly on the primary key; all other tables cluster on a monotonic `int64` `RowKey` with a secondary unique B+Tree for the declared primary key. Unique indexes append big-endian `RowKey` whenever any indexed column is `NULL` so multiple `NULL` tuples coexist cleanly. Secondary B+Trees support optional `INCLUDE` covering payloads and merge/rebalance freed pages into the persistent freelist.
- **Catalog (`sys_schema`):** Stored as a normal B+Tree rooted at `Page0.SchemaRootPageID`, storing canonical DDL text plus minimal metadata so schema changes participate directly in MVCC WAL transactions.
