# Ghala Roadmap to v1.0

> **Updated:** 2026-12-07 · **Baseline:** `v0.3.0` (`main`) · **Active Branch:** `arch/v1-core`  
> **Scope:** Clean-sheet `v1-core` architecture and right-sized phased campaign to `v1.0.0`. No backwards compatibility with `v0.2`/`v0.3` alpha internals, on-disk formats, or legacy syntax warts is preserved during this reset.

Ghala is a pure-Go (`CGO_ENABLED=0`), zero-dependency, local-first embedded relational database engine powered by **PRQL**. Every milestone prioritizes data safety, predictable performance, clean composability, and operational maturity without overfitting to any single application.

During the `arch/v1-core` campaign, the storage-free PRQL front-end (`internal/prql`, cleaned up in Phase 5 to remove legacy SQLisms and dead AST nodes), leaf utilities (`internal/jsonb`, `internal/csvread`, `internal/telemetry`), and end-to-end oracle/benchmark harnesses (`golden_test.go`, `ghala_test.go`, `benchmarks/e2e`) serve as our behavioral and performance baseline while the storage, transaction, catalog, optimizer, execution, and Go API layers are rebuilt cleanly from the ground up.

---

## What `v1.0` Means (The Four Commitments)

1. **On-disk format stability & upgradeability:** A frozen Format v1 file format with feature-flag compatibility bits, `ReservedBytesPerPage`, explicit wire/structural limits, and logical dump/restore tooling.
2. **Data safety, bounded resources & crash resilience:** Proven crash and power-loss durability verified by deterministic simulation testing (DST) and chaos suites, strict memory bounds (fixed `32 MiB` default buffer pool + configurable per-query `WorkMem` cap + optional `MaxWALSize` backpressure), automatic space reclamation, AES-GCM key-salt rotation on `VACUUM`, and transactional DDL.
3. **Stable Go API & PRQL core:** Frozen native `*ghala.DB` API, `database/sql` compatibility adapter, and a formal, cohesive PRQL-native DDL/DML/query grammar and error semantics.
4. **Operational completeness:** First-class CLI tooling for inspection and maintenance, built-in observability (including long-lived reader & WAL telemetry), and predictable end-to-end performance without pathological cliffs.

---

## Locked Architectural Decisions (`v1-core`)

The clean-sheet `v1-core` design rests on seven locked architectural decisions:

1. **Unified `VFS`, Format v1 `Page` Envelope & Single `Pager` / MVCC WAL:**
   - **Composable `VFS` (`internal/vfs`):** Splits `ReadOnlyFile` (`ReadAt`, `Size`, `Close`) from `File` (`WriteAt`, `Sync(SyncOS|SyncFull)`, `Truncate`, advisory locks). Disk, `:memory:`, `fs.FS`/`io.ReaderAt` (`embed.FS`), and deterministic fault/crash simulation (`simvfs`) implement one contract. Cross-process coordination uses whole-file advisory locks (`1 rw process` OR `N concurrent ro processes`), while in-process MVCC supports unlimited non-blocking `ReadTx` snapshots alongside an active `WriteTx`.
   - **Format v1 Page Envelope (`internal/page`):** Built in from day 1 with Page 0 feature-flag bitmasks (`ReadCompatFlags`, `WriteCompatFlags`), dual 4 KiB-isolated 512 B ping-pong mutable superblock slots, `ReservedBytesPerPage`, `SchemaRootPageID`, `FreeListHead`, hardware-accelerated `CRC32C` (Castagnoli), AES-256-GCM page encryption (`EncryptedPageWrites` budget tracking), and a universal 32-byte envelope across every non-superblock page type.
   - **Single `Pager` + Page-Level MVCC WAL (`internal/pager`):** One unified Clock buffer pool (32 MiB default) owns all page residency, pins, dirty state, allocation, and two-chain freelist reclamation. Writers append dirty pages to an append-only WAL headed by an **8192-byte dual 4 KiB-isolated ping-pong WAL header** (reused in place across checkpoints with zero `.tmp` rename churn) and indexed by an in-memory `WALIndex`. Unbounded transactions spill dirty pages cleanly under fixed RAM, **overwriting uncommitted WAL frame slots in place** when the active `WriteTx` re-spills a page after the latest active savepoint (`O(unique dirty pages)` WAL footprint). Checkpointing always issues `wal.Sync(SyncFull)` before writing dirty pages to `<db>` so even default `process-crash` durability is corruption-proof on power loss, and optional `MaxWALSizeBytes` backpressures writers when a long-lived `ReadTx` pins `<db>-wal`.
2. **Clustered B+Tree Tables, Header-Lean Row Format v1 & Per-Column TOAST (`internal/record`, `internal/btree`):**
   - Single-column `int primary_key` tables cluster directly on that column. All other tables cluster on an internal monotonic `int64` `RowKey` with a secondary unique B+Tree for the declared PK.
   - Secondary B+Trees live directly in the unified `Pager` (`MaxIndexKeyBytes = 1900`), supporting `INCLUDE` covering payloads and rebalancing/merging with transactional freelist reclamation.
   - Row Format v1 (`internal/record`, `MaxColumns = 2048`) uses `NullBitmap + optional ToastBitmap (present iff FlagHasToast) + EndOffsets`—providing compact `0/1/2/4/8`-byte integers inferred from `end - start` and column types, `O(1)` column-offset random access, per-column TOAST overflow (`MaxValueBytes = 256 MiB` runtime allocation cap) plus whole-row overflow fallback, and `O(1)` `ALTER TABLE ADD COLUMN ... NOT NULL DEFAULT` via `colCount` + `initialDefault`.
3. **Composite Types Without Storage Flattening:**
   - Declared composite types (`create type Address = { ... }`) are stored as a **single schema-validated binary struct column** (1:1 logical-to-physical column mapping, nested Row Format v1 without inner TOAST pointers, `MaxStructBytes = 65535`).
   - Preserves PRQL dot notation (`location.zip`), `ScanStruct`, and scalar expression indexes (`create index on users { location.zip }`) without disabling projection pushdown or vectorized scans.
4. **Cohesive PRQL Grammar & Canonical-DDL `sys_schema` B+Tree Catalog (`internal/prql`, `internal/catalog`):**
   - Cleans up legacy SQLisms and `v0.2` leftovers: `filter` everywhere (replacing SQL `where`), piped `| returning { ... }`, `=` strictly for assignments vs. `:` strictly for named options, `primary_key { ... }`, `join side:(inner|left|right|full|semi|anti)`, and removal of `flush` and unexecuted `module`/`import`/`internal`/`into`/`s"..."`.
   - Stores canonical DDL in a single `sys_schema` B+Tree parsed into an immutable `*Catalog` snapshot via `atomic.Pointer[Catalog]` for transactional DDL and lock-free schema reads.
5. **Logical Optimizer, Typed Vectorized Execution & Per-Query `WorkMem` (`internal/plan`, `internal/exec`):**
   - `prql.Pipeline` lowers into a relational logical algebra (`internal/plan`) optimized via composable passes (view expansion, `side:semi`/`side:anti` & anti-join recognition, predicate pushdown, `OR`-union planning, column pruning, covering and scalar expression index selection, join ordering).
   - Physical execution (`internal/exec`) uses typed columnar `Chunk` vectors, uniform operator traits (`Children()`, `Explain()`, `Stats()`, `Rebind()`), and a configurable per-query working-memory budget (`MemoryAccount` / `WithWorkMem`, failing cleanly with `ErrMemoryLimitExceeded` rather than OOMing on large unindexed sorts, joins, or aggregations).
6. **Native `*ghala.DB` Go API + Thin `database/sql` Adapter (`ghala`, `internal/db`, `internal/driver`):**
   - `*ghala.DB` (`ghala.Open(path, opts...)`) is the primary public Go API with typed functional `Option`s (`WithDurability`, `WithCacheSize`, `WithWorkMem`, `WithMaxWALSize`, `WithReadOnly`, `WithFS`, `WithEncryption`, `WithCommitHook`), zero-allocation `rows.ScanStruct(&u)`, actionable lock diagnostics, and explicit instance ownership.
   - `database/sql` interoperability sits cleanly on top via `ghala.OpenSQL` / `db.SQLDB()` / `driver.Connector`.
7. **Right-Sized Phases & Clean Cutover:**
   - Every phase is scoped to **one cohesive subsystem (`~1.5k–2.5k` non-test LOC, at most one concurrency/persistence state machine)**. Milestone tags (`v0.4.0`, `v0.5.0`, …; continuing past `v0.9.0` to `v0.10.0+` as needed before `v1.0.0`) correspond to end-to-end runnable product milestones once `*ghala.DB` cuts over in Phase 11.

---

## Right-Sized Phased Campaign & Release Arc (`Phase 0` → `Phase 17` / `v1.0.0`)

### Legacy Alpha Baseline *(Superseded by `arch/v1-core`)*
- **`v0.1.0`–`v0.3.0`** *(Shipped on `main`)* — Initial slotted-page, heap-staged `Workspace`, in-memory B+Tree, and `[]any` Volcano prototype; established the PRQL front-end, test/golden suites, and SQLite differential oracle baseline.

---

### Milestone `v0.4.0` — `v1-core` Engine Cutover (`Phases 0–11`)

#### Phase 0 — High-Level Architecture Contracts, VFS & DST Harness *(Shipped on `arch/v1-core`)*
- High-level architectural contracts in `docs/FORMAT_V1.md` and `docs/PRQL_GRAMMAR.md`.
- Implemented `internal/vfs` (`OSFS`, `MemFS`, `FSAdapter`, `ReaderAtFile`) and `internal/vfs/simvfs` (3-tier durability, parent-tracked `SyncDir` pruning, sector-granular torn writes, `CrashProcess`/`CrashOS`/`CrashPowerLoss`, fault injection, virtual `Clock`).

#### Phase 1 — Format v1 Codecs, Crypto & Core MVCC Pager (`internal/page`, core `internal/pager`)
- Pin Page 0 superblock (128 B immutable prefix + dual 4 KiB-isolated 512 B ping-pong mutable slots), 32-byte universal page envelope, `CRC32C`, AES-256-GCM + HKDF-SHA256 (`[Tag:16B][Nonce:12B]` tails, `EncryptedPageWrites` counter & $2^{32}$ nonce-exhaustion guard), `KindFreeListTrunk`, and 8192 B dual 4 KiB-isolated ping-pong WAL header + 48 B frame codecs.
- Implement core `internal/pager`: 32 MiB Clock buffer pool with ticketed MVCC `versionLSN` pin isolation, SWMR non-blocking `ReadTx` + single `WriteTx` (bump `AllocPage`), `WALIndex`, savepoints (`Savepoint`/`RollbackTo`/`ReleaseSavepoint`), unbounded transaction spilling with in-place uncommitted WAL slot reuse, crash recovery, and zero-write `ReadOnly` / `OpenReaderAt`.
- **Exit gate:** `simvfs` DST crash/power-loss/fault-injection matrix passes across plaintext and encrypted DBs; unbounded dirty transactions stay within fixed pool RAM and `O(unique dirty pages)` WAL size.

#### Phase 2 — Pager Lifecycle: Transactional Freelist, Checkpointer, Group Commit & Backup (`internal/pager`)
- Implement two-chain transactional freelist (`availFree` vs. `pendingFree`, gap-free newly extended freed pages, `VerifyFreeList`).
- Implement incremental `CheckpointPassive` & `CheckpointRestart` (two-stage reader drain, `SyncFull` barrier, in-place ping-pong WAL reset, background auto-checkpointer, `OldestReaderAge`/`WALSizeBytes` stats, and optional `MaxWALSizeBytes` writer backpressure).
- Implement pipelined group commit (`Pager.Update(ctx, func(rw PageReadWriter) error)`) and streaming pool-bypassing online `Pager.Backup`.
- **Exit gate:** Concurrent group-commit writers + snapshot readers + background/restart checkpoints + `Backup` pass multi-seed `simvfs` power-loss DST and `-race` with `VerifyFreeList` clean.

#### Phase 3 — Row Format v1, Memcomparable Keys & Per-Column TOAST (`internal/record`)
- Pin Row Format v1 (`NullBitmap + optional ToastBitmap + EndOffsets`), TOAST pointer/overflow chain, and memcomparable key layouts in `docs/FORMAT_V1.md`, freezing `MaxColumns = 2048`, `MaxStructBytes = 65535`, and `MaxIndexKeyBytes = 1900`.
- Implement `internal/record`: `O(1)` column projection, compact integer widths, trailing `initialDefault` resolution, nested binary `Struct` values, per-column TOAST chains on `Pager` (enforcing `MaxValueBytes = 256 MiB` against hostile/oversized allocations), and composite/NULL memcomparable key encoding/decoding.
- **Exit gate:** Hostile-decoder, boundary-size, and `simvfs` crash-consistent TOAST overflow allocation/free property tests pass.

#### Phase 4 — Clustered & Secondary B+Trees (`internal/btree`)
- Pin clustered table and secondary/unique/covering B+Tree leaf & interior page layouts in `docs/FORMAT_V1.md`.
- Implement `internal/btree` on `internal/pager`: clustered `int64` table B+Tree, secondary/unique/covering B+Trees (`NULL`-tuple `RowKey` suffix disambiguation), whole-row external overflow fallback, split/merge/rebalance into `Pager` freelist, forward/reverse range cursors, batch-sorted bulk loader, and structural `btree.Verify`.
- **Exit gate:** Randomized B+Tree state-machine + `simvfs` crash tests match an in-memory reference model across splits, merges, overflow rows, and freelist reuse with `btree.Verify` clean.

#### Phase 5 — PRQL `v1.0` Grammar Cleanup & Canonical DDL Normalizer (`internal/prql`)
- Apply `v1.0` grammar breaking changes in `internal/prql` (`filter` replacing `where`, piped `| returning`, `=` vs. `:`, single-form `create type`/`create enum`, `primary_key { ... }`, `join side:semi`/`side:anti`, `create view`, index `include`/exprs, `create text index tokenizer:`, `search`, `vacuum`, removing `flush` and dead `module`/`import`/`internal`/`into`/`s"..."`) and freeze `docs/PRQL_GRAMMAR.md`.
- Implement the idempotent canonical DDL emitter (`Canonical(Parse(Canonical(stmt))) == Canonical(stmt)`), and retire superseded `v0.3` internal storage/exec packages while preserving E2E/golden test suites for Phase 11 re-enablement so Phases 6–10 build directly at canonical package paths.
- **Exit gate:** Parser/sema golden tests and canonical DDL round-trip idempotence property tests pass with `0` storage dependencies.

#### Phase 6 — Transactional `sys_schema` Catalog & DDL Engine (`internal/catalog`)
- Implement `sys_schema` B+Tree storage on `internal/btree`, immutable `*Catalog` snapshots published via `atomic.Pointer[Catalog]`, transactional `create`/`alter`/`drop` (tables, indexes, composite types, enums, views), and persistent sequence/autoincrement watermarks.
- **Exit gate:** Transactional DDL commit, savepoint `RollbackTo`, full rollback, and `simvfs` power-loss recovery matrices pass with lock-free concurrent reader schema isolation.

#### Phase 7 — Typed Columnar `Chunk` Runtime, Scalar Evaluator & `WorkMem` (`internal/exec` foundation)
- Implement typed columnar `Chunk` vectors (`[]int64`, `[]float64`, `[]bool`, flat `[]byte` + offsets, validity bitmaps, selection vectors), 3VL/NULL/mixed-numeric/NaN/enum comparison semantics, the vectorized scalar expression evaluator (math, text, temporal, JSONB, nested struct paths, enums), and `exec.MemoryAccount` (`WorkMem` byte-budget accounting + `ErrMemoryLimitExceeded`).
- **Exit gate:** Exhaustive 3VL, type-coercion, JSONB/struct/temporal scalar evaluation, zero-boxing allocation checks, and `WorkMem` limit tests pass.

#### Phase 8 — Core Logical Planner & Single-Table Vectorized Operators (`internal/plan` core, `internal/exec` scans/sort)
- Implement core `internal/plan` relational logical algebra & baseline single-table passes (predicate pushdown, schema-narrowing column pruning, PK/secondary range index selection).
- Implement physical `TableScan`, `IndexScan`, `Values`, `Filter`, `Project`, `Sort`/`TopN` (`WorkMem`-bounded), and `Limit` with uniform operator traits (`Children()`, `Explain()`, `Stats()`, `Rebind()`).
- **Exit gate:** Indexed vs. full-scan differential parity, `Rebind` plan reuse, and `WorkMem` sort cap tests pass.

#### Phase 9 — Vectorized Joins, Aggregations, Windows & Set Operators (`internal/plan` multi-table, `internal/exec` stateful ops)
- Implement multi-table planner passes (anti-join recognition, `side:semi`/`side:anti` lowering, baseline join ordering) and `WorkMem`-bounded physical operators: `HashJoin` (`inner`/`left`/`right`/`full`/`semi`/`anti`), `IndexNestedLoopJoin`, `HashAggregate`, `Window` (`row_number`, `rank`, `rolling`, `lag`/`lead`), and `Append`/`Remove`/`Intersect`.
- **Exit gate:** Multi-table join/null/window/aggregate/set-op parity and `WorkMem` budget enforcement tests pass under `-race`.

#### Phase 10 — Transactional DML, Constraints & CSV Bulk Import (`internal/stmt`)
- Implement `insert`, `on conflict ... filter ...`, `update`, `delete`, `| returning { ... }`, foreign keys (`cascade`/`restrict`/`set null`), `CHECK` constraints, `ALTER TABLE` data validation/backfill, CSV bulk-load (`from_csv`/`from_text`), and batch-sorted secondary index maintenance (including actionable `create text index` error hints when `ErrIndexKeyTooLarge` occurs on `text` columns).
- **Exit gate:** Full DML, constraint, savepoint, and crash-consistent FK/index verification tests pass (`btree.Verify` clean).

#### Phase 11 (`v0.4.0`) — Public `*ghala.DB`, `database/sql` Driver & E2E Cutover (`ghala`, `internal/db`, `internal/informationschema`, `internal/driver`)
- Implement `internal/db` and root `package ghala` (`*ghala.DB`, `WithDurability`, `WithCacheSize`, `WithWorkMem`, `WithMaxWALSize`, `WithReadOnly`, `WithFS`, `WithEncryption`, `WithCommitHook`, zero-alloc `ScanStruct`, full-page-coverage `VerifyFile`, actionable cross-process `ErrLocked` diagnostics), `internal/informationschema`, and thin `internal/driver` (`database/sql` `driver.Connector`).
- Migrate and re-enable `golden_test.go`, `ghala_test.go`, `internal/driver` compliance suites, and convert `benchmarks/e2e` dual-engine query pairs into the fast `go test` differential SQLite oracle (`oracle_test.go`). Sync `docs/ARCHITECTURE.md` and tag **`v0.4.0`**.
- **Exit gate:** 100% of E2E, golden, `database/sql`, and SQLite differential oracle suites pass on `v1-core`.

---

### Post-Cutover Feature, Tooling & GA Milestones (`Phases 12–17`, `v0.5.0` → `v1.0.0`)

#### Phase 12 (`v0.5.0`) — Views & Advanced Relational Optimizer (`internal/plan` extensions)
- Add persisted view expansion (`create [or replace] view`), covering index-only scans (`include { ... }`), deterministic single-row scalar expression indexes (`{ location.zip }`, `{ (text.lower name) }`, `{ (json.get "$.kind" meta) }`), and `OR` index union planning. Tag **`v0.5.0`**.
- **Exit gate:** `Indexed / View / Expression-Indexed ≡ Full Scan Fallback` differential checks pass across all shapes.

#### Phase 13 — Native FTS Storage & Block-Max WAND Engine (`internal/fts`, `internal/ftsindex`)
- Pin FTS segment & manifest page formats in `docs/FORMAT_V1.md`.
- Implement `internal/fts` (pure-stdlib Unicode `words` + `trigram` tokenizers, FTS query parser with `mode:forgiving`/`strict`, BM25F scorer) and `internal/ftsindex` (immutable 8 KiB paged segments, dictionary/postings codecs, segment manifest & tiered compaction directly on `internal/pager`, Block-Max WAND Top-K iterator, structural `Verify`).
- **Exit gate:** `BMW Top-K ≡ Exhaustive DAAT` exact score/tie-break parity and crash-mid-compaction `simvfs` DST pass.

#### Phase 14 (`v0.6.0`) — PRQL `search` & `~` Planner, Operator & FTS DML Integration
- Wire transactional `create text index ... tokenizer:(words|trigram)` build & DML maintenance, PRQL `search` transform, unified `~` trigram substring index selection, planner Top-K pushdown, and vectorized `FTSSearch` execution. Tag **`v0.6.0`**.
- **Exit gate:** End-to-end FTS + relational join/filter/DDL/rollback/`VerifyFile` suites and SQLite differential checks pass.

#### Phase 15 (`v0.7.0`) — Online `VACUUM` (with AES-GCM Key Rotation) & Logical `Dump`/`Restore`
- Implement online `VACUUM` (compacted base-file rebuild across tables, indexes, `sys_schema`, and FTS segments; `<db>` and `<db>-wal` truncation; automatic AES-256-GCM `(KDFSalt, DBSalt)` re-keying rotation under the caller's `masterKey` to reset the $2^{32}$ nonce budget).
- Implement programmatic logical `Dump` (canonical DDL + consistent snapshot data) and transactional `Restore`. Tag **`v0.7.0`**.
- **Exit gate:** Sustained-churn space reclamation, encrypted `VACUUM` salt-rotation + `simvfs` crash atomicity, and semantic `Dump → Restore` equivalence tests pass.

#### Phase 16 (`v0.8.0`) — `cmd/ghala` CLI/REPL, CSV/JSON Export & Public API Audit
- Build `cmd/ghala` terminal CLI and interactive REPL (`query`, `schema`, `explain analyze`, `verify`, `backup`, `vacuum`, `dump`/`restore`, streaming CSV/JSON export, actionable `ErrLocked` live-DB messaging).
- Conduct final `ghala.Config` / DSN / sentinel-error / Go doc audit for `v1.0` API freeze readiness. Tag **`v0.8.0`**.
- **Exit gate:** CLI/REPL E2E workflows, large streaming export memory-bound checks, and public API surface audit pass.

#### Phase 17 (`v0.9.0` → `v1.0.0`, using `v0.10.0+` if needed) — Fuzzing Campaign, Workload Benchmarks & GA Freeze
- **Dedicated Fuzzing Campaign:** Continuous fuzzing across PRQL parser/lowerer, `record`/B+Tree/FTS binary codecs, MVCC WAL recovery, and differential SQLite query oracle fuzzing.
- **Proper End-to-End Workload Benchmark Suite:**
  - **Primary suite (native `*ghala.DB`):** Measure `p50`/`p99`/`p99.9` latency, bulk/concurrent throughput, heap allocations, RSS, and disk space amplification directly on `*ghala.DB` (`Query`, `ScanStruct`, `ReadTx`/`WriteTx`, MVCC reader-under-writer latency, constrained 32 MiB pool, large-tx bounded WAL/RAM, FTS, struct/enum columns) + one `driver_overhead` pair isolating `database/sql` adapter cost.
  - **Compact external anchor (~12 dual-engine SQLite/FTS5 cases):** `pk_point`, `index_range`, `ycsb`, `autocommit_insert`, `batch_insert_1k`, `upsert_batch`, `scan_filter_project`, `group_agg`, `hash_join`, `jsonb_extract_filter`, `fts_bm25_top_k` vs. SQLite FTS5, and `churn_space_amp`, followed by targeted metric hillclimbing (tagging `v0.9.0` / `v0.10.0+` RCs as needed).
- **Format & API Freeze:** Lock Format v1 and public Go API, commit golden cross-version `.ghala` compatibility fixtures in CI, run multi-hour chaos and `-race` soak validation, sync all documentation, and tag **`v1.0.0`**.

---

## Phase Delivery Workflow (Upfront Design Campaign + Phased Implementation)

### Stage A — Upfront Phase Design Campaign (`docs/PHASE_1_PLAN.md` … `docs/PHASE_17_PLAN.md`)
Before writing implementation code for Phases 1–17, every remaining phase is designed and adversarially reviewed in dependency order (`1 → 2 → … → 17`):

1. **Right-Level Phase Design Doc (`docs/PHASE_<N>_PLAN.md`):** Capture scope, package/depguard boundaries, high-level architecture, core invariants (concurrency, durability, memory, binary layouts owned by that phase), self-contained slices, and **exact exported Go interfaces and types** at package boundaries—without writing premature implementation code—so Phase `N+1` builds directly on concrete interfaces.
2. **Design Adversarial Review Loop (max 3 rounds):** Audit `docs/PHASE_<N>_PLAN.md` with a fresh, independent read-only reviewer each round (given only the phase doc, upstream approved phase boundary specs, and tracked specs). Fix every **Blocking** and **Major** finding and re-review up to **3 rounds**.
3. **Hard Halt & Rethink Rule:** If any **Blocking** or **Major** issues remain after **Round 3**, **all work halts immediately**. Pause to rethink the phase (whether to split, resize, or adjust scope/interfaces) and present a concrete recommendation to the user before proceeding.

### Stage B — Phased Red-Green Implementation & Delta Amendments
Once all phase plans are approved, execute `Phase 1` through `Phase 17` sequentially:

1. **Red-Green TDD Slices:** Build small, self-contained slices (failing table-driven/property/`simvfs` DST tests first → minimal, allocation-conscious implementation).
2. **Implementation Adversarial Review Loop (max 3 rounds):** Audit with a fresh independent read-only reviewer each round; fix all **Blocking** and **Major** findings with regression tests. **Halt all work** if Blocking/Major issues remain after Round 3.
3. **Design Delta Amendments Allowed:** When real implementation or DST uncovers a cleaner interface, physical simplification, or edge-case adjustment, update the active phase doc and tracked specs (`docs/FORMAT_V1.md`, `docs/PRQL_GRAMMAR.md`, `docs/ARCHITECTURE.md`) and propagate a concise **delta update (with a 1-round confirmation review)** to affected downstream `docs/PHASE_>N_PLAN.md` plans so downstream designs stay synchronized.
4. **Local CI Gate & Small Commits:** Run full `ghala-ci` and commit in small, self-contained logical units.

---

## Testing & Benchmarking Strategy

- **No low-value microbenchmarks or checked-in machine JSON bloat:** Legacy internal microbenchmarks, checked-in `v0.3` machine JSON baselines, custom CGo `libsqlite3` bindings, and artificial `Rollback()` write loops are removed.
- **SQLite stays isolated in `benchmarks/e2e` in two narrow roles:** (1) an un-timed `go test` differential correctness oracle (and Phase 17 differential query fuzzer), and (2) a compact ~12-case external reality-check anchor table (including FTS5). Native `*ghala.DB` workloads serve as the primary performance and allocation gate.
- **Correctness during buildout (Phases 1–16):** Rely on unit tests, property/state-machine tests, `simvfs` DST crash/concurrency matrices, `-race`, `VerifyFile`, differential oracle tests, and E2E suites.
- **Dedicated Fuzzing & Proper Benchmark Campaign at the end (Phase 17):** Comprehensive fuzz targets, `-race`/chaos soak runs, and the native `*ghala.DB` + 12-case SQLite/FTS5 anchor workload benchmarks driving final `v1.0.0` hillclimbing.

---

## Format Stability Guarantees

- **Feature-flag bitmasks in Page 0:** Major Version `1` paired with `ReadCompatFlags` and `WriteCompatFlags`.
- **Dynamic `sys_schema` B+Tree:** Eliminates hardcoded system page slots and binary catalog fragility.
- **`ReservedBytesPerPage` in Page 0:** Reserves trailing bytes per page (`0` default, `28..256` encrypted) cleanly inside `page`/`pager`.
- **Independent index & transient WAL versioning:** Indexes and the transient WAL are versioned independently from the base-file major version.
- **Cross-version CI fixtures:** Golden `.ghala` fixtures verified on every CI run starting at the `v1.0` format freeze.

---

## Post-`v1.0` (`v1.x`) & Out of Scope

- **Unlocked in `v1.x` via Format v1 feature flags / extensions:** Partial indexes (`filter <pred>` on `create index`), external disk-spilling `sort`/`hash join` operators beyond `WorkMem`, lock-free cross-process concurrent readers alongside a live `rw` writer (requiring shared-memory `-shm` / read-mark coordination), streaming incremental BLOB handles, and native vector similarity search (hybrid local search with FTS).
- **Out of Scope for `v1.0`:** Multi-process concurrent writers, cross-process lock-free readers while an `rw` writer holds `<db>` (in-process SWMR + `1 rw OR N ro` cross-process advisory locking is the `v1.0` model), SQL-style correlated `exists`/`in` filter subqueries (superseded by PRQL `join side:semi` / `side:anti`), SQL triggers, implicit `rowid` pseudo-columns, and distributed replication/clustering.

---

## Campaign & Release Tracker

| Phase | Target Tag | Theme | Status | Primary Outcome |
| :--- | :---: | :--- | :--- | :--- |
| **`v0.1`–`v0.3`** | `v0.3.0` | Legacy alpha baseline | Shipped (`main`) | Prototype engine, PRQL front-end, golden/E2E & SQLite oracle baseline |
| **Phase 0** | — | Contracts, VFS & DST | Shipped (`arch/v1-core`) | Format v1 & PRQL contracts, `internal/vfs` + `simvfs` crash harness |
| **Phase 1** | — | Codecs, crypto & core MVCC pager | Designing | Page 0/32B envelope, AES-256-GCM, 32 MiB pool, core MVCC WAL & recovery |
| **Phase 2** | — | Pager lifecycle & checkpointing | Planned | Two-chain freelist, incremental checkpointer, `MaxWALSize`, group commit, `Backup` |
| **Phase 3** | — | Row Format v1, keys & TOAST | Planned | Header-lean Row Format v1, TOAST (`256 MiB` cap), memcomparable keys (`1900 B` cap) |
| **Phase 4** | — | Clustered & secondary B+Trees | Planned | Clustered `int64` & secondary/covering B+Trees, split/merge/rebalance, `Verify` |
| **Phase 5** | — | PRQL `v1.0` cleanup & canonical DDL | Planned | Cohesive PRQL grammar, canonical DDL normalizer, `v0.3` internal retirement |
| **Phase 6** | — | Transactional `sys_schema` catalog | Planned | `sys_schema` B+Tree, `atomic.Pointer[Catalog]`, transactional DDL, sequences |
| **Phase 7** | — | Columnar `Chunk` runtime & `WorkMem` | Planned | Typed `Chunk` vectors, 3VL scalar evaluator, `MemoryAccount` (`WorkMem` cap) |
| **Phase 8** | — | Core planner & single-table scans | Planned | Logical algebra, pushdown/pruning, `TableScan`/`IndexScan`/`Filter`/`Sort`/`Limit` |
| **Phase 9** | — | Vectorized joins, aggs & windows | Planned | `WorkMem`-bounded `HashJoin`/`Semi`/`Anti`, `HashAggregate`, `Window`, set ops |
| **Phase 10** | — | Transactional DML, FKs & CSV | Planned | `insert`/`on conflict`/`update`/`delete`/`returning`, FKs, CHECKs, CSV bulk-load |
| **Phase 11** | **`v0.4.0`** | `*ghala.DB`, SQL driver & cutover | Planned | Public Go API, `database/sql` driver, `VerifyFile`, E2E & SQLite oracle cutover |
| **Phase 12** | **`v0.5.0`** | Views & advanced optimizer | Planned | Persisted views, covering `include` scans, scalar expression indexes, `OR` union |
| **Phase 13** | — | FTS segments & Block-Max WAND | Planned | `internal/fts` + `internal/ftsindex` on `Pager`, BM25F, compaction, BMW Top-K |
| **Phase 14** | **`v0.6.0`** | PRQL `search` & `~` FTS integration | Planned | Transactional text index DML, `search` & `~` planning, Top-K pushdown |
| **Phase 15** | **`v0.7.0`** | Online `VACUUM` & `Dump`/`Restore` | Planned | Online compaction, WAL/base truncation, AES-GCM key-salt rotation, `Dump`/`Restore` |
| **Phase 16** | **`v0.8.0`** | CLI/REPL, export & API audit | Planned | `cmd/ghala` CLI/REPL, streaming CSV/JSON export, `v1.0` API/error surface audit |
| **Phase 17** | **`v0.9.0+` → `v1.0.0`** | Fuzzing, workload bench & GA | Planned | Fuzzers, native `*ghala.DB` + SQLite/FTS5 anchor benchmarks, CI fixtures, `v1.0.0` |
