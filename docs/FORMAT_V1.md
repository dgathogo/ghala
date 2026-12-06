# Ghala Format v1 Architectural Specification

> **Status:** High-Level Architectural Contract (Phase 0)  
> **Note:** Cross-phase architectural invariants are frozen here. Concrete byte-offset tables and wire protocols are marked **Pinned in Phase 1** (`docs/PHASE_1_PLAN.md`) and will be finalized alongside `page`, `pager`, `record`, and `btree` implementation and `simvfs` DST verification.

---

## 1. File & Sidecar Naming

Given a base database path `<db>`:

- **Base database file:** `<db>`
- **MVCC Write-Ahead Log:** `<db>-wal`
- **Temporary atomic WAL reset file:** `<db>-wal.tmp` — deleted on **`rw` open** if leftover from a crash; ignored on `mode=ro`, read-only, or `embed.FS` opens (zero disk writes).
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

- Page 0 keeps an unencrypted header prefix (planned `128` bytes) so an opener can inspect magic (`"GHALA01\x00"`), `FormatMajor = 1`, `PageSize = 8192`, `ReservedBytesPerPage`, `HeaderFlags`, `ReadCompatFlags`, `WriteCompatFlags`, `DBSalt != 0`, and `KDFSalt` before decrypting any page.
- **Compatibility bitmasks:**
  - Any unknown bit set in `ReadCompatFlags` refuses open (`rw` and `ro`).
  - Any unknown bit set in `WriteCompatFlags` allows `mode=ro` while refusing `rw`.
- **Immutable-AAD key verifier:** When encryption is enabled (`HeaderFlags` encryption bit symmetric with `ReadCompatFlags` encryption bit), Page 0 holds an AES-256-GCM verifier block whose AAD binds **only** immutable creation fields (`Magic`, `FormatMajor`, `PageSize`, `ReservedBytesPerPage`, `HeaderFlags`, `ReadCompatFlags`, `WriteCompatFlags`, `DBSalt`, `KDFSalt`)—never mutable fields such as `CheckpointLSN`, `TotalPages`, `FreeListHead`, `SchemaEpoch`, or `WALGeneration`.

---

## 4. Universal Page Envelope, MVCC WAL & Recovery Principles *(Byte Offsets Pinned in Phase 1)*

- Every non-superblock page (`1 <= PageID <= 0xFFFFFFFE`) shares a 32-byte envelope (`PageType`, `PageFlags`, `CRC32C`, `PageLSN`, 16-byte `TypeHeader`) followed by payload up to `UsableSize` and optional `ReservedTail`.
- **MVCC WAL invariants:**
  - WAL `LSN` is globally monotonic across WAL resets (`firstFrameLSN = BaseCheckpointLSN + 1`).
  - Frame types cover `Page` (including `PageID == 0` superblock updates), `Commit`, `RollbackTo` (savepoint unwind within an active `TxID`), and `Abort`.
  - Recovery stops at the first invalid or torn frame and truncates `<db>-wal` to the end of the last valid frame on `rw` open.
  - Recovery replays ONLY committed `TxID`s whose `Commit.LSN > basePage0.CheckpointLSN` (excluding frames unwound by `RollbackTo` within that `TxID`).
  - **Atomic WAL reset:** Checkpointing (1) writes all dirty base data/tree pages up to `CheckpointLSN` and syncs `<db>`, (2) increments `Page0.WALGeneration`, updates `Page0.CheckpointLSN`, writes Page 0, and syncs `<db>`, and (3) writes the new WAL header to `<db>-wal.tmp`, syncs it, atomically `Rename`s `<db>-wal.tmp` → `<db>-wal`, and `SyncDir`s the parent directory.

> **Non-Normative Phase 1 Input Notes (Pinned in Phase 1):**
> - Use a full `uint64` (8 B) `RollbackTargetLSN` in the WAL frame header (e.g., 48-byte aligned header).
> - Treat `WALHeader.WALGeneration < Page0.WALGeneration` on open as an obsolete pre-reset WAL (empty/reset on `rw` open), while rejecting `WALHeader.WALGeneration > Page0.WALGeneration`.
> - On replay, `Commit.DBTotalPages` is authoritative for `TotalPages`, and `PageID == 0` WAL replay must never advance or regress `base.CheckpointLSN` or `base.WALGeneration`.
> - For `uint16` `EndOffsets` (`MaxColumns = 2048`), the encoder must iteratively TOAST variable-length columns `> 20 B` into 20-byte TOAST pointers whenever total payload exceeds `65535 B` or cell size exceeds `MaxInlineCellSize` (e.g., `1900 B`), before any whole-row external overflow fallback. Inner TOAST pointers inside nested `Struct` values are disallowed (TOAST the outer struct column instead).
> - Unique indexes append big-endian `RowKey` whenever any indexed column is `NULL` so multiple `NULL` tuples coexist without key collisions.

---

## 5. Row Format v1, TOAST & Clustered B+Tree Principles *(Layouts Pinned in Phase 1)*

- **Row Format v1 (`internal/record`):** `O(1)` column-offset random access, compact integer encodings via `SerialTypes`, `O(1)` trailing missing columns via catalog `initialDefault`, and per-column TOAST pointers (`> 2048 B` default threshold) with whole-row external overflow fallback for ultra-wide rows.
- **Clustered B+Tree tables (`internal/btree`):** Single-column `int primary_key` tables cluster directly on the primary key; all other tables cluster on a monotonic `int64` `RowKey` with a secondary unique B+Tree for the declared primary key. Secondary B+Trees support optional `INCLUDE` covering payloads and merge/rebalance freed pages into the persistent freelist.
- **Catalog (`sys_schema`):** Stored as a normal B+Tree rooted at `Page0.SchemaRootPageID`, storing canonical DDL text plus minimal metadata so schema changes participate directly in MVCC WAL transactions.
