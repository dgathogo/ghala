# Ghala Roadmap to v1.0

> **Updated:** 2026-12-07 · **Baseline:** `v0.3.0`  
> **Scope:** Clean-sheet `v1-core` architecture and milestone roadmap from `v0.4.0` to `v1.0.0`. No backwards compatibility with `v0.2`/`v0.3` alpha internals, on-disk formats, or legacy syntax warts is preserved.

Ghala is a pure-Go (`CGO_ENABLED=0`), zero-dependency, local-first embedded relational database engine powered by **PRQL**. Every milestone prioritizes data safety, predictable performance, clean composability, and operational maturity without overfitting to any single application.

---

## What `v1.0` Means (The Four Commitments)

1. **On-disk format stability & upgradeability:** A frozen Format v1 file format with feature-flag compatibility bits, `ReservedBytesPerPage`, explicit wire/structural limits, and logical dump/restore tooling.
2. **Data safety, bounded resources & crash resilience:** Proven crash and power-loss durability verified by deterministic simulation testing (DST) and chaos suites, strict memory bounds (fixed `32 MiB` default buffer pool + configurable per-query `WorkMem` cap + optional `MaxWALSize` backpressure), automatic space reclamation, AES-GCM key-salt rotation on `VACUUM`, and transactional DDL.
3. **Stable Go API & PRQL core:** Frozen native `*ghala.DB` API, `database/sql` compatibility adapter, and a formal, cohesive PRQL-native DDL/DML/query grammar and error semantics.
4. **Operational completeness:** First-class CLI tooling for inspection and maintenance, built-in observability (including long-lived reader & WAL telemetry), and predictable end-to-end performance without pathological cliffs.

---

## Locked Architectural Decisions (`v1-core`)

1. **Unified `VFS`, Format v1 `Page` Envelope & Single `Pager` / MVCC WAL:**
   - **Composable `VFS` (`internal/vfs`):** Splits `ReadOnlyFile` (`ReadAt`, `Size`, `Close`) from `File` (`WriteAt`, `Sync(SyncOS|SyncFull)`, `Truncate`, advisory locks). Disk, `:memory:`, `fs.FS`/`io.ReaderAt` (`embed.FS`), and deterministic fault/crash simulation (`simvfs`) implement one contract. Cross-process coordination uses whole-file advisory locks (`1 rw process` OR `N concurrent ro processes`), while in-process MVCC supports unlimited non-blocking `ReadTx` snapshots alongside an active `WriteTx`.
   - **Format v1 Page Envelope (`internal/page`):** Page 0 static and mutable-slot feature-flag bitmasks (`ReadCompatFlags`/`WriteCompatFlags` and `DynamicReadCompatFlags`/`DynamicWriteCompatFlags`), `CipherSuite`, dual 4 KiB-isolated 512 B ping-pong mutable superblock slots, `ReservedBytesPerPage`, `SchemaRootPageID`, `FreeListHead`, hardware-accelerated `CRC32C` (Castagnoli), AES-256-GCM page encryption (`EncryptedPageWrites` budget tracking), and a universal 32-byte envelope across every non-superblock page type.
   - **Single `Pager` + Page-Level MVCC WAL (`internal/pager`):** One unified Clock buffer pool (32 MiB default) owns all page residency, pins, dirty state, allocation, and two-chain freelist reclamation. Writers append dirty pages to an append-only WAL headed by an **8192-byte dual 4 KiB-isolated ping-pong WAL header** (reused in place across checkpoints with zero `.tmp` rename churn) and indexed by an in-memory `WALIndex`. Unbounded transactions spill dirty pages cleanly under fixed RAM, **overwriting uncommitted WAL frame slots in place** when the active `WriteTx` re-spills a page after the latest active savepoint (`O(unique dirty pages)` WAL footprint). Checkpointing always issues `wal.Sync(SyncFull)` before writing dirty pages to `<db>` so even default `process-crash` durability is corruption-proof on power loss, and optional `MaxWALSizeBytes` backpressures writers when a long-lived `ReadTx` pins `<db>-wal`.
2. **Clustered B+Tree Tables, Header-Lean Row Format v1 & Per-Column TOAST (`internal/record`, `internal/btree`):**
   - Single-column `int primary_key` tables cluster directly on that column. All other tables cluster on an internal monotonic `int64` `RowKey` with a secondary unique B+Tree for the declared PK.
   - Secondary B+Trees live directly in the unified `Pager` (`MaxIndexKeyBytes = 1900`), supporting `INCLUDE` covering payloads and rebalancing/merging with transactional freelist reclamation.
   - Row Format v1 (`internal/record`, `MaxColumns = 2048`) uses `NullBitmap + optional ToastBitmap (present iff FlagHasToast) + EndOffsets`—providing compact `0/1/2/4/8`-byte integers inferred from `end - start` and column types, `O(1)` column-offset random access, per-column TOAST overflow (`MaxValueBytes = 256 MiB` runtime allocation cap) plus whole-row overflow fallback, and `O(1)` `ALTER TABLE ADD COLUMN ... NOT NULL DEFAULT` via `colCount` + `initialDefault`.
3. **Composite Types Without Storage Flattening:**
   - Declared composite types (`create type Address = { ... }`) are stored as a **single schema-validated binary struct column** (1:1 logical-to-physical column mapping, nested Row Format v1 without inner TOAST pointers, `MaxStructBytes = 65535`), preserving PRQL dot notation (`location.zip`), `ScanStruct`, and scalar expression indexes (`create index on users { location.zip }`).
4. **Cohesive PRQL Grammar & Canonical-DDL `sys_schema` B+Tree Catalog (`internal/prql`, `internal/catalog`):**
   - PRQL-native grammar: `filter` everywhere (replacing SQL `where`), piped `| returning { ... }`, `=` strictly for assignments vs. `:` strictly for named options, `primary_key { ... }`, `join side:(inner|left|right|full|semi|anti)`, and removal of `flush` and unexecuted `module`/`import`/`internal`/`into`/`s"..."`.
   - Stores canonical DDL in a single `sys_schema` B+Tree parsed into an immutable `*Catalog` snapshot via `atomic.Pointer[Catalog]` for transactional DDL and lock-free schema reads.
5. **Logical Optimizer, Typed Vectorized Execution & Per-Query `WorkMem` (`internal/plan`, `internal/exec`):**
   - `prql.Pipeline` lowers into a relational logical algebra (`internal/plan`) optimized via composable passes (view expansion, `side:semi`/`side:anti` & anti-join recognition, predicate pushdown, `OR`-union planning, column pruning, covering and scalar expression index selection, join ordering).
   - Physical execution (`internal/exec`) uses typed columnar `Chunk` vectors, uniform operator traits (`Children()`, `Explain()`, `Stats()`, `Rebind()`), and a configurable per-query working-memory budget (`MemoryAccount` / `WithWorkMem`, failing cleanly with `ErrMemoryLimitExceeded` rather than OOMing on large unindexed sorts, joins, or aggregations).
6. **Native `*ghala.DB` Go API + Thin `database/sql` Adapter (`ghala`, `internal/db`, `internal/driver`):**
   - `*ghala.DB` (`ghala.Open(path, opts...)`) is the primary public Go API with typed functional `Option`s (`WithDurability`, `WithCacheSize`, `WithWorkMem`, `WithMaxWALSize`, `WithReadOnly`, `WithFS`, `WithEncryption`, `WithTraceHooks`), zero-allocation `rows.ScanStruct(&u)`, actionable lock diagnostics, and explicit instance ownership.
   - `database/sql` interoperability sits cleanly on top via `ghala.OpenSQL` / `db.SQLDB()` / `driver.Connector`.

---

## Milestone Roadmap (`v0.4.0` → `v1.0.0`)

### `v0.1.0`–`v0.3.0` — Legacy Alpha Baseline *(Shipped)*
- Initial slotted-page, heap-staged `Workspace`, in-memory B+Tree, and `[]any` Volcano prototype; established the PRQL front-end, test/golden suites, and SQLite differential oracle baseline.

### `v0.4.0` — Format v1 & Grammar Contracts, Composable VFS & Crash Simulation *(Shipped)*
- Format v1 (`docs/FORMAT_V1.md`) and Ghala-PRQL (`docs/PRQL_GRAMMAR.md`) specifications.
- `internal/vfs` (`OSFS`, `MemFS`, `FSAdapter`, `ReaderAtFile`) and `internal/vfs/simvfs` (3-tier durability, parent-tracked `SyncDir` pruning, sector-granular torn writes, `CrashProcess`/`CrashOS`/`CrashPowerLoss`, fault injection, virtual `Clock`).

### `v0.5.0` — Format v1 Page/WAL Codecs, Encryption & Core MVCC Pager (`internal/page`, `internal/pager`)
- Page 0 superblock (128 B immutable prefix + dual 4 KiB-isolated 512 B ping-pong mutable slots), 32-byte universal page envelope, `CRC32C`, AES-256-GCM + HKDF-SHA256 (`[Tag:16B][Nonce:12B]` tails, `EncryptedPageWrites` counter & $2^{32}$ nonce-exhaustion guard), `KindFreeListTrunk`, and 8192 B dual 4 KiB-isolated ping-pong WAL header + 48 B frame codecs.
- Core `internal/pager`: 32 MiB Clock buffer pool with ticketed MVCC `versionLSN` pin isolation, SWMR non-blocking `ReadTx` + single `WriteTx`, `WALIndex`, savepoints (`Savepoint`/`RollbackTo`/`ReleaseSavepoint`), unbounded transaction spilling with in-place uncommitted WAL slot reuse, crash recovery, and zero-write `ReadOnly` / `OpenReaderAt`.

### `v0.6.0` — Pager Lifecycle: Transactional Freelist, Checkpointer, Group Commit & Backup (`internal/pager`)
- Two-chain transactional freelist (`availFree` vs. `pendingFree`, gap-free newly extended freed pages, `VerifyFreeList`).
- Incremental `CheckpointPassive` & `CheckpointRestart` (two-stage reader drain, `SyncFull` barrier, in-place ping-pong WAL reset, background auto-checkpointer, `OldestReaderAge`/`WALSizeBytes` stats, and optional `MaxWALSizeBytes` writer backpressure).
- Pipelined group commit (`Pager.Update`) and streaming pool-bypassing online `Pager.Backup`.

### `v0.7.0` — Row Format v1, Memcomparable Keys & Per-Column TOAST (`internal/record`)
- Header-lean Row Format v1 (`NullBitmap + optional ToastBitmap + EndOffsets`), `O(1)` column projection, compact integer widths, trailing `initialDefault` resolution, nested binary `Struct` values (`MaxStructBytes = 65535`), per-column TOAST chains on `Pager` (`MaxValueBytes = 256 MiB` allocation cap), and composite/NULL memcomparable key encoding/decoding (`MaxIndexKeyBytes = 1900`).

### `v0.8.0` — Clustered & Secondary B+Trees (`internal/btree`)
- Clustered `int64` table B+Tree, secondary/unique/covering B+Trees (`NULL`-tuple `RowKey` suffix disambiguation), whole-row external overflow fallback, split/merge/rebalance into `Pager` freelist, forward/reverse range cursors, batch-sorted bulk loader, and structural `btree.Verify`.

### `v0.9.0` — PRQL `v1.0` Grammar Cleanup & Canonical DDL Normalizer (`internal/prql`)
- Cohesive `v1.0` PRQL grammar (`filter`, piped `| returning`, `=` vs. `:`, single-form `create type`/`create enum`, `primary_key { ... }`, `join side:semi`/`side:anti`, `create view`, index `include`/exprs, `create text index tokenizer:`, `search`, `vacuum`, removal of `flush` and unexecuted `module`/`import`/`internal`/`into`/`s"..."`) and idempotent canonical DDL emitter.

### `v0.10.0` — Transactional `sys_schema` Catalog & DDL Engine (`internal/catalog`)
- `sys_schema` B+Tree storage on `internal/btree`, immutable `*Catalog` snapshots published via `atomic.Pointer[Catalog]`, transactional `create`/`alter`/`drop` (tables, indexes, composite types, enums, views), and persistent sequence/autoincrement watermarks.

### `v0.11.0` — Typed Columnar `Chunk` Runtime, Scalar Evaluator & `WorkMem` (`internal/exec`)
- Typed columnar `Chunk` vectors (`[]int64`, `[]float64`, `[]bool`, flat `[]byte` + offsets, validity bitmaps, selection vectors), 3VL/NULL/mixed-numeric/NaN/enum comparison semantics, vectorized scalar expression evaluator (math, text, temporal, JSONB, nested struct paths, enums), and `exec.MemoryAccount` (`WorkMem` byte-budget accounting + `ErrMemoryLimitExceeded`).

### `v0.12.0` — Core Logical Planner & Single-Table Vectorized Operators (`internal/plan`, `internal/exec`)
- Core `internal/plan` relational logical algebra, single-table passes (predicate pushdown, schema-narrowing column pruning, PK/secondary range index selection), and physical `TableScan`, `IndexScan`, `Values`, `Filter`, `Project`, `Sort`/`TopN` (`WorkMem`-bounded), and `Limit` with uniform operator traits (`Children()`, `Explain()`, `Stats()`, `Rebind()`).

### `v0.13.0` — Vectorized Joins, Aggregations, Windows & Set Operators (`internal/plan`, `internal/exec`)
- Multi-table planner passes (anti-join recognition, `side:semi`/`side:anti` lowering, baseline join ordering) and `WorkMem`-bounded physical operators: `HashJoin` (`inner`/`left`/`right`/`full`/`semi`/`anti`), `IndexNestedLoopJoin`, `HashAggregate`, `Window` (`row_number`, `rank`, `rolling`, `lag`/`lead`), and `Append`/`Remove`/`Intersect`.

### `v0.14.0` — Transactional DML, Constraints & CSV Bulk Import (`internal/stmt`)
- `insert`, `on conflict ... filter ...`, `update`, `delete`, `| returning { ... }`, foreign keys (`cascade`/`restrict`/`set null`), `CHECK` constraints, `ALTER TABLE` data validation/backfill, CSV bulk-load (`from_csv`/`from_text`), and batch-sorted secondary index maintenance (with `create text index` error hints when `ErrIndexKeyTooLarge` occurs on `text` columns).

### `v0.15.0` — Public `*ghala.DB`, `database/sql` Driver & Engine Cutover (`ghala`, `internal/db`, `internal/informationschema`, `internal/driver`)
- `internal/db` and root `package ghala` (`*ghala.DB`, `WithDurability`, `WithCacheSize`, `WithWorkMem`, `WithMaxWALSize`, `WithReadOnly`, `WithFS`, `WithEncryption`, `WithTraceHooks`, zero-alloc `(*Rows).ScanStruct`, full-page-coverage `VerifyFile`, actionable cross-process `ErrLocked` diagnostics), `internal/informationschema`, thin `internal/driver` (`database/sql` `driver.Connector`), E2E/golden migration, and `go test` differential SQLite oracle (`oracle_test.go`).

### `v0.16.0` — Views & Advanced Relational Optimizer (`internal/plan`)
- Persisted view expansion (`create [or replace] view`), covering index-only scans (`include { ... }`), deterministic single-row scalar expression indexes (`{ location.zip }`, `{ (text.lower name) }`, `{ (json.get "$.kind" meta) }`), and `OR` index union planning.

### `v0.17.0` — Native FTS Storage & Block-Max WAND Engine (`internal/fts`, `internal/ftsindex`)
- Pure-stdlib Unicode `words` + `trigram` tokenizers, FTS query parser (`mode:forgiving`/`strict`), BM25F scorer, immutable 8 KiB paged segments, dictionary/postings codecs, segment manifest & tiered compaction directly on `internal/pager`, Block-Max WAND Top-K iterator, and structural `Verify`.

### `v0.18.0` — PRQL `search` & `~` Planner, Operator & FTS DML Integration
- Transactional `create text index ... tokenizer:(words|trigram)` build & DML maintenance, PRQL `search` transform, unified `~` trigram substring index selection, planner Top-K pushdown, and vectorized `FTSSearch` execution.

### `v0.19.0` — Online `VACUUM` (with AES-GCM Key Rotation) & Logical `Dump`/`Restore`
- Online `VACUUM` (compacted base-file rebuild across tables, indexes, `sys_schema`, and FTS segments; `<db>` and `<db>-wal` truncation; automatic AES-256-GCM `(KDFSalt, DBSalt)` re-keying rotation under the caller's `masterKey` to reset the $2^{32}$ nonce budget) and programmatic logical `Dump` / transactional `Restore`.

### `v0.20.0` — `cmd/ghala` CLI/REPL, CSV/JSON Export & Public API Audit
- `cmd/ghala` terminal CLI and interactive REPL (`query`, `schema`, `explain analyze`, `verify`, `backup`, `vacuum`, `dump`/`restore`, streaming CSV/JSON export, actionable `ErrLocked` live-DB messaging).
- **Public API & Grammar Audit:** Complete `ghala.Option` ↔ DSN parity and Go doc audit; separate `ghala.ErrUnsupportedFormat` from `ErrCorrupt` and `ghala.ErrBufferPoolExhausted` from `ErrMemoryLimitExceeded`; formalize `$name` (`NamedParam`) lexical/mixing rules in `docs/PRQL_GRAMMAR.md`; verify `v1.x` DDL keyword headroom and deterministic `ErrUnimplemented` on parsed-but-unexecuted PRQL constructs.

### `v1.0.0` — Fuzzing Campaign, Workload Benchmarks & Format/API Freeze
- **Dedicated Fuzzing Campaign:** Continuous fuzzing across PRQL parser/lowerer, `record`/B+Tree/FTS binary codecs, MVCC WAL recovery, and differential SQLite query oracle fuzzing.
- **End-to-End Workload Benchmark Suite:** Primary native `*ghala.DB` workload suite (`Query`, `ScanStruct`, `ReadTx`/`WriteTx`, MVCC reader-under-writer latency, constrained 32 MiB pool, large-tx bounded WAL/RAM, FTS, struct/enum columns, `driver_overhead`) + compact ~12-case external SQLite/FTS5 anchor (`pk_point`, `index_range`, `ycsb`, `autocommit_insert`, `batch_insert_1k`, `upsert_batch`, `scan_filter_project`, `group_agg`, `hash_join`, `jsonb_extract_filter`, `fts_bm25_top_k`, `churn_space_amp`), followed by targeted metric hillclimbing.
- **Pre-Freeze Format v1 Hardening:** Widen Page 0's immutable creation prefix to `256 B` (within 512 B sector 0) with a `CipherSuite` ID (`0` = none, `1` = `AES-256-GCM`, reserving future built-in suites such as `AES-256-GCM-SIV` / `XChaCha20-Poly1305` and custom AEAD ranges) and `64 B` key-verifier headroom; add `DynamicReadCompatFlags` + `DynamicWriteCompatFlags` (`uint64` each) in the `512 B` ping-pong mutable slot with a `40 B` `SlotAEADTail` and strict non-zero rejection on unused `ReservedMutable` bytes; raise the encrypted default `ReservedBytesPerPage` to `40 B` (`[Tag:16B][Nonce:24B]` headroom). Clarify in `docs/FORMAT_V1.md` that new `sys_schema` DDL syntax or `SysRowKind`s use `ReadCompatFlags` (reserving `WriteCompatFlags` for read-transparent storage/write-path extensions), and add complete §7 byte-offset tables for `Row Format v1` and `sys_schema` v1.
- **Pre-Freeze Release Candidate (`v1.0.0-rc.1`):** Before permanently locking Format v1 and the public Go API, cut a `v1.0.0-rc.1` pre-freeze candidate for cross-platform validation (`linux`/`darwin`/`windows`, `amd64`/`arm64`, WASM `MemFS`), clean-checkout verification, and real-application dogfood soak.
- **Format & API Freeze:** Lock Format v1 and public Go API, commit golden cross-version `.ghala` compatibility fixtures in CI, run chaos and `-race` soak validation, sync all documentation, and tag **`v1.0.0`**.

---

## Testing & Benchmarking Strategy

- **No low-value microbenchmarks or checked-in machine JSON bloat:** Legacy internal microbenchmarks, machine-specific JSON baselines, custom CGo `libsqlite3` bindings, and artificial `Rollback()` write loops are excluded.
- **SQLite isolated in `benchmarks/e2e` in two narrow roles:** (1) an un-timed `go test` differential correctness oracle (and differential query fuzzer), and (2) a compact ~12-case external reality-check anchor table (including FTS5). Native `*ghala.DB` workloads serve as the primary performance and allocation gate.
- **Correctness & durability verification:** Unit tests, property/state-machine tests, `simvfs` DST crash/power-loss/concurrency matrices, `-race`, `VerifyFile`, differential oracle tests, and end-to-end suites.

---

## Format Stability Guarantees

- **Feature-flag bitmasks in Page 0:** Major Version `1` paired with static creation-prefix compat flags (`ReadCompatFlags`, `WriteCompatFlags`) and mutable-slot dynamic compat flags (`DynamicReadCompatFlags`, `DynamicWriteCompatFlags`) for online `v1.x` feature activation.
- **Dynamic `sys_schema` B+Tree:** Eliminates hardcoded system page slots and binary catalog fragility.
- **`CipherSuite` & `ReservedBytesPerPage` in Page 0:** Identifies the active encryption suite and reserves trailing bytes per page (`0` plaintext, `40 B` default / `28..256 B` encrypted) cleanly inside `page`/`pager`.
- **Independent index & transient WAL versioning:** Indexes and the transient WAL are versioned independently from the base-file major version.
- **Cross-version CI fixtures:** Golden `.ghala` fixtures verified on every CI run starting at the `v1.0` format freeze.

---

## Post-`v1.0` (`v1.x`) & Out of Scope

- **Unlocked in `v1.x` via Format v1 feature flags / extensions:** Selectable and pluggable encryption suites (`XChaCha20-Poly1305`, `AES-256-GCM-SIV`, optional user-supplied `crypto/cipher.AEAD` providers, and online `VACUUM` cipher migration), partial indexes (`filter <pred>` on `create index`), external disk-spilling `sort`/`hash join` operators beyond `WorkMem`, lock-free cross-process concurrent readers alongside a live `rw` writer (requiring shared-memory `-shm` / read-mark coordination), streaming incremental BLOB handles, and native vector similarity search (hybrid local search with FTS).
- **Out of Scope for `v1.0`:** Multi-process concurrent writers, cross-process lock-free readers while an `rw` writer holds `<db>` (in-process SWMR + `1 rw OR N ro` cross-process advisory locking is the `v1.0` model), SQL-style correlated `exists`/`in` filter subqueries (superseded by PRQL `join side:semi` / `side:anti`), SQL triggers, implicit `rowid` pseudo-columns, and distributed replication/clustering.

---

## Release Tracker

| Milestone | Theme | Status | Primary Outcome |
| :--- | :--- | :--- | :--- |
| **`v0.1.0`–`v0.3.0`** | Legacy alpha baseline | Shipped | Prototype engine, PRQL front-end, golden/E2E & SQLite oracle baseline |
| **`v0.4.0`** | Contracts, VFS & DST | Shipped | Format v1 & PRQL specs, `internal/vfs` + `simvfs` crash harness |
| **`v0.5.0`** | Codecs, crypto & core MVCC pager | Shipped | Page 0/32B envelope, AES-256-GCM, 32 MiB pool, core MVCC WAL & recovery |
| **`v0.6.0`** | Pager lifecycle & checkpointing | Shipped | Two-chain freelist, incremental checkpointer, `MaxWALSize`, group commit, `Backup` |
| **`v0.7.0`** | Row Format v1, keys & TOAST | Shipped | Header-lean Row Format v1, TOAST (`256 MiB` cap), memcomparable keys (`1900 B` cap) |
| **`v0.8.0`** | Clustered & secondary B+Trees | Shipped | Clustered `int64` & secondary/covering B+Trees, split/merge/rebalance, `Verify` |
| **`v0.9.0`** | PRQL `v1.0` cleanup & canonical DDL | Shipped | Cohesive PRQL grammar, canonical DDL normalizer |
| **`v0.10.0`** | Transactional `sys_schema` catalog | Shipped | `sys_schema` B+Tree, `atomic.Pointer[Catalog]`, transactional DDL, sequences |
| **`v0.11.0`** | Columnar `Chunk` runtime & `WorkMem` | Shipped | Typed `Chunk` vectors, 3VL scalar evaluator, `MemoryAccount` (`WorkMem` cap) |
| **`v0.12.0`** | Core planner & single-table scans | Shipped | Logical algebra, pushdown/pruning, `TableScan`/`IndexScan`/`Filter`/`Sort`/`Limit` |
| **`v0.13.0`** | Vectorized joins, aggs & windows | Shipped | `WorkMem`-bounded `HashJoin`/`Semi`/`Anti`, `HashAggregate`, `Window`, set ops |
| **`v0.14.0`** | Transactional DML, FKs & CSV | Shipped | `insert`/`on conflict`/`update`/`delete`/`returning`, FKs, CHECKs, CSV bulk-load |
| **`v0.15.0`** | `*ghala.DB`, SQL driver & cutover | Shipped | Public Go API, `database/sql` driver, `VerifyFile`, E2E & SQLite oracle cutover |
| **`v0.16.0`** | Views & advanced optimizer | Shipped | Persisted views, covering `include` scans, scalar expression indexes, `OR` union |
| **`v0.17.0`** | FTS segments & Block-Max WAND | Shipped | `internal/fts` + `internal/ftsindex` on `Pager`, BM25F, compaction, BMW Top-K |
| **`v0.18.0`** | PRQL `search` & `~` FTS integration | Shipped | Transactional text index DML, `search` & `~` planning, Top-K pushdown |
| **`v0.19.0`** | Online `VACUUM` & `Dump`/`Restore` | Shipped | Online compaction, WAL/base truncation, AES-GCM key-salt rotation, `Dump`/`Restore` |
| **`v0.20.0`** | CLI/REPL, export & API audit | Shipped | `cmd/ghala` CLI/REPL, streaming CSV/JSON export, `v1.0` API/error surface audit |
| **`v1.0.0`** | Fuzzing, workload bench & GA | RC (`v1.0.0-rc.1`) | Fuzzers, native `*ghala.DB` + SQLite/FTS5 anchor benchmarks, CI fixtures, `v1.0.0-rc.1` |
