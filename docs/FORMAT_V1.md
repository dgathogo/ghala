# Ghala Format v1 Architectural Specification

> **Status:** High-Level Architectural Contract & Frozen Structural Limits  
> **Note:** Cross-phase architectural invariants and physical/cryptographic limits are frozen here. Concrete byte-offset tables are pinned and verified alongside **`docs/PHASE_1_PLAN.md`** (`page`, `pager`, MVCC WAL), **`docs/PHASE_3_PLAN.md`** (`record`, TOAST, memcomparable keys), **`docs/PHASE_4_PLAN.md`** (`btree`), and **`docs/PHASE_13_PLAN.md`** (`ftsindex`).

---

## 1. File, Sidecar & Process-Locking Conventions

Given a base database path `<db>`:

- **Base database file:** `<db>`
- **MVCC Write-Ahead Log:** `<db>-wal` — reused in place across checkpoints via dual 4 KiB-isolated ping-pong WAL headers (no `.tmp` sidecar or `Rename` churn on checkpoint reset; shrunk/truncated during `VACUUM`).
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

## 3. Page 0 Superblock & Compatibility Flags *(Byte Offsets Pinned in Phase 1)*

- Page 0 separates an immutable unencrypted 128-byte creation prefix (`0..127`: `Magic = "GHALA01\x00"`, `FormatMajor = 1`, `PageSize = 8192`, `ReservedBytesPerPage`, `HeaderFlags`, `ReadCompatFlags`, `WriteCompatFlags`, `DBSalt != 0`, `KDFSalt`, `KeyVerifier`, `PrefixCRC32C`) from **two 4 KiB-isolated 512-byte ping-pong mutable slots** (`512..1023` and `4096..4607`) so `<db>` Page 0 is tear-proof across 512 B and 4096 B sector power-loss crashes.
- **Compatibility bitmasks:**
  - Any unknown bit set in `ReadCompatFlags` refuses open (`rw` and `ro`).
  - Any unknown bit set in `WriteCompatFlags` allows `mode=ro` while refusing `rw`.
- **Immutable-AAD key verifier:** When encryption is enabled (`HeaderFlags` encryption bit symmetric with `ReadCompatFlags` encryption bit), `KeyVerifier` seals a fixed 16-byte verifier token under `verifierKey` whose AAD binds **only** immutable creation fields (`Page0[0:64]`), distinguishing wrong keys (`ErrInvalidKey`) from header bit-rot (`PrefixCRC32C` → `ErrCorruptSuperblock`).

---

## 4. Universal Page Envelope, MVCC WAL & Recovery Principles *(Byte Offsets Pinned in Phases 1–2)*

- Every non-superblock page (`1 <= PageID <= 0xFFFFFFFE`) shares a 32-byte envelope (`Kind`, `Flags`, `Reserved`, `CRC32C`, `PageLSN`, 16-byte `TypeHeader`) followed by payload up to `UsableSize` and optional `ReservedTail`.
- **8192-byte Dual 4 KiB-Isolated Ping-Pong WAL Header:** `<db>-wal` begins with an `8192`-byte header isolating two 48-byte header slots in separate 4 KiB sectors (`0..47` and `4096..4143`), followed by 48-byte-headed WAL frames starting at page-aligned byte offset `8192`.
- **MVCC WAL invariants:**
  - WAL `LSN` is globally monotonic across WAL resets (`firstFrameLSN = BaseCheckpointLSN + 1`).
  - Frame types cover `Page` (including `PageID == 0` metadata updates), `Commit` (carrying authoritative `DBTotalPages` and cumulative `TxDigest` over all live `FramePage`s of `TxID`), `RollbackTo`, and `Abort`.
  - **Savepoint-guarded in-place uncommitted WAL slot reuse:** Re-spilling a `PageID` that already has an uncommitted WAL frame in the current `WriteTx` at an LSN strictly after the latest active savepoint overwrites that uncommitted WAL frame offset in place—bounding `<db>-wal` growth per transaction to `O(unique dirty pages)`.
  - Recovery replays ONLY committed `TxID`s whose `Commit.LSN > basePage0.CheckpointLSN`. `Commit.DBTotalPages` is authoritative for `TotalPages`, and `PageID == 0` WAL replay never modifies `base.CheckpointLSN` or `base.WALGeneration`.
  - **Power-loss-safe incremental checkpoint & in-place WAL reset:** Checkpointing (1) issues `wal.Sync(SyncFull)` unconditionally, writes committed dirty pages up to `safeCommitLSN <= minActiveReaderSnapshotLSN` to `<db>`, and issues `db.Sync(SyncFull)`, (2) writes the alternate 512 B Page 0 ping-pong slot (`CheckpointLSN = safeCommitLSN`, incrementing `WALGeneration` iff resetting `<db>-wal`) and issues `db.Sync(SyncFull)`, and (3) when resetting `<db>-wal` (`activeReaders == 0`), writes the new `WALGeneration` and `BaseCheckpointLSN` into the alternate 4 KiB-isolated WAL header slot and issues `wal.Sync(SyncFull)`.

---

## 5. Row Format v1, TOAST & Clustered B+Tree Principles *(Layouts Pinned in Phases 3–4)*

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
