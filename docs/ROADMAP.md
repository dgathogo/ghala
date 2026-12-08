# Ghala Roadmap to v1.0

> **Updated:** 2026-12-07 · **Baseline:** `v0.3.0` (`main`) · **Active Branch:** `arch/v1-core`  
> **Scope:** Clean-sheet `v1-core` architecture and phased campaign to `v1.0.0`. No backwards compatibility with `v0.2`/`v0.3` alpha internals, on-disk formats, or legacy syntax warts is preserved during this reset.

Ghala is a pure-Go (`CGO_ENABLED=0`), zero-dependency, local-first embedded relational database engine powered by **PRQL**. Every milestone prioritizes data safety, predictable performance, clean composability, and operational maturity without overfitting to any single application.

During the `arch/v1-core` campaign, the storage-free PRQL front-end (`internal/prql`, cleaned up in Phase 3 to remove legacy SQLisms and dead AST nodes), leaf utilities (`internal/jsonb`, `internal/csvread`, `internal/telemetry`), and end-to-end oracle/benchmark harnesses (`golden_test.go`, `ghala_test.go`, `benchmarks/e2e`) serve as our behavioral and performance baseline while the storage, transaction, catalog, optimizer, execution, and Go API layers are rebuilt cleanly from the ground up.

---

## What `v1.0` Means (The Four Commitments)

1. **On-disk format stability & upgradeability:** A frozen Format v1 file format with feature-flag compatibility bits, `ReservedBytesPerPage`, and logical dump/restore tooling.
2. **Data safety & crash resilience:** Proven crash and power-loss durability verified by deterministic simulation testing (DST) and chaos suites, bounded memory and bounded WAL growth under unbounded transactions, automatic space reclamation, and transactional DDL.
3. **Stable Go API & PRQL core:** Frozen native `*ghala.DB` API, `database/sql` compatibility adapter, and a formal, cohesive PRQL-native DDL/DML/query grammar and error semantics.
4. **Operational completeness:** First-class CLI tooling for inspection and maintenance, built-in observability, and predictable end-to-end performance without pathological cliffs.

---

## Locked Architectural Decisions (`v1-core`)

The clean-sheet `v1-core` design rests on seven locked architectural decisions:

1. **Unified `VFS`, Format v1 `Page` Envelope & Single `Pager` / MVCC WAL:**
   - **Composable `VFS` (`internal/vfs`):** Splits `ReadOnlyFile` (`ReadAt`, `Size`, `Close`) from `File` (`WriteAt`, `Sync(SyncOS|SyncFull)`, `Truncate`, advisory locks). Disk, `:memory:`, `fs.FS`/`io.ReaderAt` (`embed.FS`), and deterministic fault/crash simulation (`simvfs`) implement one contract.
   - **Format v1 Page Envelope (`internal/page`):** Built in from day 1 with Page 0 feature-flag bitmasks (`ReadCompatFlags`, `WriteCompatFlags`), `ReservedBytesPerPage`, `SchemaRootPageID`, `FreeListHead`, hardware-accelerated `CRC32C` (Castagnoli), AES-256-GCM page encryption, and a universal 32-byte envelope across every non-superblock page type (tables, indexes, catalog, FTS segments, overflow, freelist).
   - **Single `Pager` + Page-Level MVCC WAL (`internal/pager`):** One unified Clock buffer pool (32 MiB default) owns all page residency, pins, dirty state, allocation, and freelist reclamation. Writers append dirty pages to an append-only WAL headed by a **96-byte dual 48B ping-pong WAL header** (reused in place across checkpoints with zero `.tmp` rename or `SyncDir` churn) and indexed by an in-memory WAL-Index (`PageID → [(LSN, TxID, walOffset)]`). Unbounded transactions spill dirty pages cleanly under fixed RAM, **overwriting uncommitted WAL frame slots in place** when the active `WriteTx` re-spills a page after the latest active savepoint (bounding `<db>-wal` size to unique dirty pages). Readers capture `snapshotLSN` at `Begin` without blocking or being blocked by writers. Checkpointing always issues `wal.Sync(SyncFull)` before writing dirty pages to `<db>` so even default `process-crash` durability is corruption-proof on power loss.
2. **Clustered B+Tree Tables, Header-Lean Row Format v1 & Per-Column TOAST (`internal/btree`, `internal/record`):**
   - Single-column `int primary_key` tables cluster directly on that column (eliminating the separate PK tree). All other tables (composite PK, `text`/`uuid` PK, or keyless) cluster on an internal monotonic `int64` `RowKey` with a secondary unique B+Tree for the declared PK.
   - Secondary B+Trees live directly in the unified `Pager`, supporting `INCLUDE` covering payloads and rebalancing/merging with transactional freelist reclamation.
   - Row Format v1 (`internal/record`) drops redundant per-column `SerialTypes` in favor of `NullBitmap + optional ToastBitmap (present iff FlagHasToast) + EndOffsets`—providing compact `0/1/2/4/8`-byte integers inferred from `end - start` and schema column types, `O(1)` column-offset random access, per-column TOAST overflow (plus whole-row overflow fallback for ultra-wide rows), and `O(1)` `ALTER TABLE ADD COLUMN ... NOT NULL DEFAULT` via `colCount` + `initialDefault`.
3. **Composite Types Without Storage Flattening:**
   - Declared composite types (`create type Address = { ... }`) are stored as a **single schema-validated binary struct column** (1:1 logical-to-physical column mapping, nested Row Format v1 without inner TOAST pointers).
   - Preserves PRQL dot notation (`location.zip`), `ScanStruct`, and scalar expression indexes (`create index on users { location.zip }`) without `LeafColumnSchema`, `ParentNullBytes`, or disabling projection pushdown and vectorized batch scans.
4. **Cohesive PRQL Grammar & Canonical-DDL `sys_schema` B+Tree Catalog (`internal/prql`, `internal/catalog`):**
   - Cleans up legacy SQLisms and `v0.2` leftovers: `filter` everywhere (replacing SQL `where`), piped `| returning { ... }`, `=` strictly for field/column/type/view assignments vs. `:` strictly for named transform/option arguments, `primary_key { ... }`, `join side:(inner|left|right|full|semi|anti)`, and removal of `flush` and unexecuted `module`/`import`/`internal`/`into`/`s"..."`.
   - Replaces the five hardcoded `sys_*` page codecs and byte arena with a single `sys_schema` B+Tree storing `(obj_id, kind, name, table_name, root_page_id, canonical_ddl, meta_jsonb)`, parsed into an immutable `*Catalog` snapshot via `atomic.Pointer[Catalog]` for automatic **transactional DDL** and lock-free schema reads.
5. **Logical Optimizer & Typed Vectorized Execution (`internal/plan`, `internal/exec`):**
   - `prql.Pipeline` lowers into a relational logical algebra (`internal/plan`) optimized via composable passes (view expansion, PRQL `side:semi`/`side:anti` & anti-join recognition, predicate pushdown, `OR`-union planning, schema-narrowing column pruning, covering and deterministic single-row scalar expression index selection, join ordering).
   - Physical execution (`internal/exec`) uses typed columnar `Chunk` vectors (`[]int64`, `[]float64`, `[]bool`, flat `[]byte` + offsets, validity bitmaps, selection vectors) and uniform operator traits (`Children()`, `Explain()`, `Stats()`, `Rebind()`).
6. **Native `*ghala.DB` Go API + Thin `database/sql` Adapter (`ghala`, `internal/db`, `internal/driver`):**
   - `*ghala.DB` (`ghala.Open(path, opts...)`) is the primary public Go API with typed functional `Option`s (`WithDurability`, `WithCacheSize`, `WithReadOnly`, `WithFS`, `WithEncryption`, `WithCommitHook`), zero-allocation `rows.ScanStruct(&u)` directly from column vectors, and explicit instance ownership.
   - `database/sql` interoperability sits cleanly on top via `ghala.OpenSQL` / `db.SQLDB()` / `driver.Connector`.
7. **Right-Sized Bottom-Up Cutover (`arch/v1-core`):**
   - Build bottom-up across right-sized Phases 0–5 before cutting over `ghala` and `internal/driver` in Phase 5 and deleting replaced legacy packages and obsolete microbenchmarks.

---

## Phased Campaign & Release Arc (`Phase 0` → `Phase 9` / `v1.0.0`)

### Legacy Alpha Baseline *(Superseded by `arch/v1-core`)*
- **`v0.2.0` & `v0.3.0`** *(Shipped on `main`)* — Initial slotted-page, heap-staged `Workspace`, in-memory B+Tree, and `[]any` Volcano prototype; established the PRQL front-end, test/golden suites, and SQLite E2E benchmark baseline.

### Phase 0 — High-Level Architecture Contracts, VFS & DST Harness *(Shipped on `arch/v1-core`)*
- High-level architectural contracts in `docs/FORMAT_V1.md` and `docs/PRQL_GRAMMAR.md`.
- Implemented `internal/vfs` (`OSFS`, `MemFS`, `FSAdapter`, `ReaderAtFile`) and `internal/vfs/simvfs` (3-tier durability, parent-tracked `SyncDir` pruning, sector-granular torn writes, `CrashProcess`/`CrashOS`/`CrashPowerLoss`, fault injection, virtual `Clock`).

### Phase 1 — Page Envelope, Encryption & MVCC Pager (`internal/page`, `internal/pager`)
- Pin Page 0 superblock, 32-byte universal page envelope, AES-256-GCM encryption + HKDF key derivation, and MVCC WAL binary layouts (96B dual ping-pong WAL header + 48B frame header).
- Implement `internal/page` and `internal/pager`: 32 MiB default Clock buffer pool, page-level MVCC WAL + in-memory WAL-Index, savepoint-guarded in-place uncommitted WAL slot reuse, `RollbackTo` unwind, group commit, background checkpointer (`SyncFull` barrier), and transactional freelist.
- **Exit gate:** Randomized `simvfs` DST crash/power-loss and concurrent snapshot-reader/writer runs pass with zero corruption; unbounded multi-million-page transactions stay within fixed pool RAM and bounded WAL size.

### Phase 2 — Row Codec, TOAST & B+Trees (`internal/record`, `internal/btree`)
- Pin Row Format v1 (`NullBitmap + optional ToastBitmap + EndOffsets`), TOAST pointer/overflow chain, and clustered/secondary B+Tree page layouts in `docs/FORMAT_V1.md`.
- Implement `internal/record` (`O(1)` column offsets, compact integer widths, nested binary `Struct` values, per-column TOAST, `initialDefault` trailing columns) and `internal/btree` (clustered `int64` table B+Tree, secondary/unique/covering B+Trees, split/merge/rebalance, whole-row external overflow fallback, structural `Verify`).
- **Exit gate:** Randomized B+Tree state-machine + `simvfs` crash tests pass with exact model parity and structural `Verify` clean across splits, merges, TOAST chains, and freelist reuse.

### Phase 3 — PRQL Grammar Cleanup, Transactional Catalog & DDL (`internal/prql`, `internal/catalog`)
- Apply the clean `v1.0` grammar breaking changes in `internal/prql` (`filter` replacing `where`, piped `| returning { ... }`, `=` vs. `:` unification, single-form `create type`/`create enum`, `primary_key { ... }`, `join side:semi`/`side:anti`, removing `flush` and dead `module`/`import`/`internal`/`into`/`s"..."`) and pin `docs/PRQL_GRAMMAR.md`.
- Implement canonical DDL normalization and `internal/catalog` (`sys_schema` B+Tree on `internal/btree`, immutable `atomic.Pointer[Catalog]` snapshots, transactional `create`/`alter`/`drop` schema evolution, persistent sequence/autoincrement watermarks).
- **Exit gate:** Canonical DDL idempotence fuzz/property tests and transactional DDL commit/savepoint/rollback/`simvfs`-crash matrices pass with lock-free snapshot schema visibility.

### Phase 4 — Core Vectorized Execution, Logical Planner & DML (`internal/plan`, `internal/exec`, `internal/stmt`)
- Implement `internal/exec` typed columnar `Chunk` vectors, expression evaluator, and physical operators (clustered/index scans, filter, project, sort, limit, hash/semi/anti joins, hash aggregate, window, set ops) with uniform operator traits (`Children()`, `Explain()`, `Stats()`, `Rebind()`).
- Implement core `internal/plan` logical algebra & baseline passes (predicate pushdown, schema-narrowing column pruning, PK/secondary index selection, anti-join rewrite, baseline join ordering) and `internal/stmt` DML (`insert`, `on conflict ... filter ...`, `update`, `delete`, `| returning { ... }`, foreign keys, CHECK constraints, CSV bulk-load, batch-sorted secondary index maintenance).
- **Exit gate:** Full relational & DML execution suite passes with zero `[]any` row-boxing on hot paths and crash-consistent FK/constraint enforcement.

### Phase 5 — Public `*ghala.DB` API, `database/sql` Adapter & Legacy Cutover (`ghala`, `internal/db`, `internal/driver`, `internal/informationschema`)
- Implement `internal/db` and root `package ghala` (`*ghala.DB`, functional `Option`s, `WriteTx`, non-blocking `ReadTx` snapshots, zero-alloc `ScanStruct`, online `Backup`, `VerifyFile`, `?mode=ro` & `embed.FS` zero-write opens, commit/change hooks) plus `internal/informationschema` and the thin `internal/driver` (`database/sql` `driver.Connector`).
- **Cutover:** Migrate preserved E2E/golden/driver tests to the cleaned `v1.0` PRQL grammar, convert the ~55 dual-engine SQL-vs-PRQL query variations in `benchmarks/e2e` into a fast un-timed `go test` differential SQLite correctness oracle (`oracle_test.go`), switch root `ghala` onto the new stack, and delete all replaced legacy packages (`storage`, `buffer`, `wal`, `encoding`, `index`, `table`, `composite`, legacy `catalog`/`engine`/`exec`).
- **Exit gate:** 100% of E2E, golden, `database/sql` compliance, and SQLite differential oracle tests pass on the new engine.

### Phase 6 — Advanced Relational Optimizer (`internal/plan` extensions)
- Add persisted views (`create [or replace] view`) and view expansion.
- Add covering index-only scans (`include { ... }`), deterministic single-row scalar expression indexes (`{ location.zip }`, `{ (text.lower name) }`, `{ (json.get "$.kind" meta) }`), and `OR` index union planning.
- **Exit gate:** Differential parity (`Indexed / View / Expression-Indexed ≡ Full Scan Fallback`) verified across all optimizer passes.

### Phase 7 (`v0.4.0`) — Native Full-Text Search (FTS5-Equivalent)
- Implement `internal/fts` (pure-stdlib normalized `words` + `trigram` tokenizers, query parser with `mode:forgiving`/`strict`, BM25F scoring) and `internal/ftsindex` (immutable 8 KiB paged segments and manifest stored **directly through `internal/pager`**).
- Wire `create text index ... tokenizer:(words|trigram)`, the `search` PRQL transform, unified `~` trigram substring matching, Block-Max WAND Top-K pruning, and planner Top-K pushdown.
- **Exit gate:** `Indexed BMW ≡ Indexed DAAT ≡ Scan Fallback` differential checks green; crash-mid-compaction `simvfs` DST green; SQLite FTS5 E2E benchmark suite competitive/beating FTS5.

### Phase 8 (`v0.5.0`) — Operational Tooling & `VACUUM`
- Implement online `VACUUM` (compacted base-file rebuild and base/WAL truncation).
- Build terminal CLI/REPL (`query`, `schema`, `explain analyze`, `verify`, `backup`, `vacuum`, logical `dump`/`restore`, CSV/JSON export) and finalize `ghala.Config` / DSN / sentinel-error surface audit.
- **Exit gate:** CLI E2E workflows, semantic `dump → restore` round-trip equivalence, and sustained-churn disk-space reclamation tests green.

### Phase 9 (`v0.9.0` → `v1.0.0`) — Fuzzing Campaign, Proper Workload Benchmarks & Format Freeze
- **Dedicated Fuzzing Campaign:** Continuous fuzzing across the PRQL parser/lowerer, `record`/B+Tree/FTS binary codecs, MVCC WAL recovery, and differential SQLite query oracle testing.
- **Proper End-to-End Workload Benchmark Suite:**
  - **Primary suite (native `*ghala.DB`):** Measure `p50`/`p99`/`p99.9` latency, bulk/concurrent throughput, heap allocations, RSS, and disk space amplification directly on `*ghala.DB` (`Query`, `ScanStruct`, `ReadTx`/`WriteTx`, MVCC reader-under-writer latency, constrained 32 MiB pool, large-tx bounded WAL/RAM, FTS, struct/enum columns), plus a single `driver_overhead` pair isolating `database/sql` adapter cost.
  - **Compact external anchor (~12 dual-engine SQLite/FTS5 cases):** Keep timed `modernc.org/sqlite` comparison strictly on a small, high-signal physical anchor table (`pk_point`, `index_range`, `ycsb`, `autocommit_insert`, `batch_insert_1k`, `upsert_batch`, `scan_filter_project`, `group_agg`, `hash_join`, `jsonb_extract_filter`, `fts_bm25_top_k` vs. SQLite FTS5, and `churn_space_amp`), followed by targeted metric hillclimbing.
- **Format & API Freeze:** Lock Format v1 and public Go API, commit golden cross-version `.ghala` compatibility fixtures in CI, run multi-hour chaos and `-race` soak validation, sync all documentation, and tag **`v1.0.0`**.

---

## Phase Delivery Workflow (Upfront Design Campaign + Phased Implementation)

### Stage A — Upfront Phase Design Campaign (`docs/PHASE_1_PLAN.md` … `docs/PHASE_9_PLAN.md`)
Before writing implementation code for Phases 1–9, every remaining phase is designed and adversarially reviewed in dependency order (`1 → 2 → … → 9`):

1. **Right-Level Phase Design Doc (`docs/PHASE_<N>_PLAN.md`):** Capture scope, package/depguard boundaries, high-level architecture, core invariants (concurrency, durability, memory, binary layouts owned by that phase), self-contained slices, and **exact exported Go interfaces and types** at package boundaries—without writing premature implementation code—so Phase `N+1` builds directly on concrete interfaces.
2. **Design Adversarial Review Loop (max 3 rounds):** Audit `docs/PHASE_<N>_PLAN.md` with a fresh, independent read-only reviewer each round (given only the phase doc, upstream approved phase boundary specs, and tracked specs). Fix every **Blocking** and **Major** finding and re-review up to **3 rounds**.
3. **Hard Halt & Rethink Rule:** If any **Blocking** or **Major** issues remain after **Round 3**, **all work halts immediately**. Pause to rethink the phase (whether to split, resize, or adjust scope/interfaces) and present a concrete recommendation to the user before proceeding.

### Stage B — Phased Red-Green Implementation & Delta Amendments
Once all phase plans are approved, execute `Phase 1` through `Phase 9` sequentially:

1. **Red-Green TDD Slices:** Build small, self-contained slices (failing table-driven/property/`simvfs` DST tests first → minimal, allocation-conscious implementation).
2. **Implementation Adversarial Review Loop (max 3 rounds):** Audit with a fresh independent read-only reviewer each round; fix all **Blocking** and **Major** findings with regression tests. **Halt all work** if Blocking/Major issues remain after Round 3.
3. **Design Delta Amendments Allowed:** When real implementation or DST uncovers a cleaner interface, physical simplification, or edge-case adjustment, update the active phase doc and tracked specs (`docs/FORMAT_V1.md`, `docs/PRQL_GRAMMAR.md`, `docs/ARCHITECTURE.md`) and propagate a concise **delta update (with a 1-round confirmation review)** to affected downstream `docs/PHASE_>N_PLAN.md` plans so downstream designs stay synchronized.
4. **Local CI Gate & Small Commits:** Run full `ghala-ci` and commit in small, self-contained logical units.

---

## Testing & Benchmarking Strategy

- **No low-value microbenchmarks or checked-in machine JSON bloat:** Legacy internal microbenchmarks, checked-in `v0.3` machine JSON baselines, custom CGo `libsqlite3` bindings, and artificial `Rollback()` write loops are removed.
- **SQLite stays isolated in `benchmarks/e2e` in two narrow roles:** (1) an un-timed `go test` differential correctness oracle (and Phase 9 differential query fuzzer), and (2) a compact ~12-case external reality-check anchor table (including FTS5). Native `*ghala.DB` workloads serve as the primary performance and allocation gate.
- **Correctness during buildout (Phases 1–8):** Rely on unit tests, property/state-machine tests, `simvfs` DST crash/concurrency matrices, `-race`, `VerifyFile`, differential oracle tests, and E2E suites.
- **Dedicated Fuzzing & Proper Benchmark Campaign at the end (Phase 9):** Comprehensive fuzz targets (differential SQLite oracle, codec/recovery fuzzers), `-race`/chaos soak runs, and the native `*ghala.DB` + 12-case SQLite/FTS5 anchor workload benchmarks driving final `v1.0.0` hillclimbing.

---

## Format Stability Guarantees

- **Feature-flag bitmasks in Page 0:** Major Version `1` paired with `ReadCompatFlags` and `WriteCompatFlags`.
- **Dynamic `sys_schema` B+Tree:** Eliminates hardcoded system page slots and binary catalog fragility.
- **`ReservedBytesPerPage` in Page 0:** Reserves trailing bytes per page (`0` default, `28..256` encrypted) cleanly inside `page`/`pager`.
- **Independent index & transient WAL versioning:** Indexes and the transient WAL are versioned independently from the base-file major version.
- **Cross-version CI fixtures:** Golden `.ghala` fixtures verified on every CI run starting at the `v0.9` freeze.

---

## Post-`v1.0` (`v1.x`) & Out of Scope

- **Unlocked in `v1.x` via Format v1 feature flags:** Partial indexes (`filter <pred>` on `create index`), native vector similarity search (hybrid local search with FTS), and additional index/function modules without breaking `v1.0` files.
- **Out of Scope for `v1.0`:** Multi-process concurrent writers (single-process SWMR remains the design center), SQL-style correlated `exists`/`in` filter subqueries (superseded by PRQL `join side:semi` / `side:anti`), SQL triggers, implicit `rowid` pseudo-columns, and distributed replication/clustering.

---

## Campaign & Release Tracker

| Phase / Version | Theme | Status | Primary Outcome |
| :--- | :--- | :--- | :--- |
| **`v0.2`–`v0.3`** | Legacy alpha baseline | Shipped (`main`) | Initial prototype, PRQL front-end, golden/E2E & SQLite benchmark baselines |
| **Phase 0** | High-level contracts, VFS & DST | Shipped (`arch/v1-core`) | Format v1 & PRQL grammar contracts, `internal/vfs` + `simvfs` crash harness |
| **Phase 1** | Page envelope, crypto & MVCC pager | Designing | Page 0/32B envelope, AES-256-GCM, 32 MiB pool, MVCC WAL + ping-pong reset |
| **Phase 2** | Row codec, TOAST & B+Trees | Planned | Header-lean Row Format v1, per-column TOAST, clustered & secondary B+Trees |
| **Phase 3** | PRQL cleanup & `sys_schema` DDL | Planned | Cohesive PRQL grammar, canonical DDL, transactional `sys_schema` catalog |
| **Phase 4** | Vectorized exec, planner & DML | Planned | Columnar `Chunk` operators, core logical planner, full DML/FKs/CHECKs/CSV |
| **Phase 5** | `*ghala.DB`, SQL driver & cutover | Planned | Public Go API, `database/sql` adapter, E2E parity, legacy & microbench removal |
| **Phase 6** | Advanced relational optimizer | Planned | Persisted views, covering scans, scalar expression indexes, `OR` index union |
| **Phase 7 (`v0.4`)** | Native FTS | Planned | `internal/fts` + `internal/ftsindex` on `Pager`, BM25F, Block-Max WAND, `search` & `~` |
| **Phase 8 (`v0.5`)** | Ops tooling & `VACUUM` | Planned | Online `VACUUM`, CLI/REPL, `dump`/`restore`, CSV/JSON export, API audit |
| **Phase 9 (`v0.9`–`v1.0`)** | Fuzz, workload bench & GA | Planned | Differential/codec fuzzers, workload benchmarks, hillclimbing, CI fixtures, `v1.0.0` |
