# Ghala Roadmap to v1.0

> **Updated:** 2026-12-05 · **Baseline:** `v0.3.0` (`main`) · **Active Branch:** `arch/v1-core`  
> **Scope:** Clean-sheet `v1-core` architecture and phased campaign to `v1.0.0`. No backwards compatibility with `v0.2`/`v0.3` alpha internals or on-disk formats is preserved during this reset.

Ghala is a pure-Go (`CGO_ENABLED=0`), zero-dependency, local-first embedded relational database engine powered by **PRQL**. Every milestone prioritizes data safety, predictable performance, clean composability, and operational maturity without overfitting to any single application.

During the `arch/v1-core` campaign, the storage-free PRQL front-end (`internal/prql`), leaf utilities (`internal/jsonb`, `internal/csvread`, `internal/telemetry`), and end-to-end oracle/benchmark harnesses (`golden_test.go`, `ghala_test.go`, `benchmarks/e2e`) are preserved as our behavioral and performance baseline while the storage, transaction, catalog, optimizer, execution, and Go API layers are rebuilt cleanly from the ground up.

---

## What `v1.0` Means (The Four Commitments)

1. **On-disk format stability & upgradeability:** A frozen Format v1 file format with feature-flag compatibility bits, `ReservedBytesPerPage`, and logical dump/restore tooling.
2. **Data safety & crash resilience:** Proven crash and power-loss durability verified by deterministic simulation testing (DST) and chaos suites, bounded memory under unbounded transactions, automatic space reclamation, and transactional DDL.
3. **Stable Go API & PRQL core:** Frozen native `*ghala.DB` API, `database/sql` compatibility adapter, and a formal, well-defined PRQL DDL/DML/query grammar and error semantics.
4. **Operational completeness:** First-class CLI tooling for inspection and maintenance, built-in observability, and predictable end-to-end performance without pathological cliffs.

---

## Locked Architectural Decisions (`v1-core`)

The clean-sheet `v1-core` design rests on seven locked architectural decisions:

1. **Unified `VFS`, Format v1 `Page` Envelope & Single `Pager` / MVCC WAL:**
   - **Composable `VFS` (`internal/vfs`):** Splits `ReadOnlyFile` (`ReadAt`, `Size`, `Close`) from `ReadWriteFile` (`WriteAt`, `Sync`, `FullSync`, `Truncate`, file locks). Disk, `:memory:`, `fs.FS`/`io.ReaderAt` (`embed.FS`), page-level AEAD encryption, and deterministic fault/crash simulation (`simvfs`) are decorators over one interface.
   - **Format v1 Page Envelope (`internal/page`):** Built in from day 1 with Page 0 feature-flag bitmasks (`ReadCompatFlags`, `WriteCompatFlags`), `ReservedBytesPerPage`, `SchemaRootPageID`, `FreeListHead`, hardware-accelerated `CRC32C` (Castagnoli), and a universal 32-byte envelope across every page type (tables, indexes, catalog, FTS segments, overflow, freelist).
   - **Single `Pager` + Page-Level MVCC WAL (`internal/pager`):** One unified Clock buffer pool owns all page residency, pins, dirty state, allocation, and freelist reclamation. Writers append dirty pages to an append-only WAL indexed by an in-memory WAL-Index (`PageID → [(LSN, TxID, walOffset)]`) and spill dirty pages cleanly under fixed RAM (unbounded transactions). Readers capture `snapshotLSN` at `Begin` and resolve committed page versions without blocking writers or being blocked by writers. Savepoints, rollback, group commit, and background checkpointing operate directly on the WAL-Index.
2. **Clustered B+Tree Tables & Per-Column TOAST (`internal/btree`, `internal/record`):**
   - Single-column `int primary_key` tables cluster directly on that column (SQLite `INTEGER PRIMARY KEY` style, eliminating the separate PK tree). All other tables (composite PK, `text`/`uuid` PK, or keyless) cluster on an internal monotonic `int64` `RowKey` with a secondary unique B+Tree for the declared PK.
   - Secondary B+Trees live directly in the unified `Pager` (no in-memory-only `index.Tree`, no startup leaf-chain loading), supporting `INCLUDE` covering payloads and rebalancing/merging with transactional freelist reclamation.
   - Row Format v1 (`internal/record`) provides compact integer widths, `O(1)` column-offset random access, per-column TOAST overflow (spilling oversized `text`/`blob`/`json` cells individually rather than whole rows), and `O(1)` `ALTER TABLE ADD COLUMN ... NOT NULL DEFAULT` via `colCount` + `initialDefault`.
3. **Composite Types Without Storage Flattening:**
   - Declared composite types (`create type Address { ... }`) are stored as a **single schema-validated binary struct column** (1:1 logical-to-physical column mapping).
   - Preserves PRQL dot notation (`location.zip`), `ScanStruct`, and expression indexes (`create index on users { location.zip }`) without `LeafColumnSchema`, `ParentNullBytes`, or disabling projection pushdown and vectorized batch scans.
4. **Canonical-DDL `sys_schema` B+Tree Catalog (`internal/catalog`):**
   - Replaces the five hardcoded `sys_*` page codecs, fixed reserved page slots, and byte arena with a single `sys_schema` B+Tree storing `(obj_id, kind, name, table_name, root_page_id, canonical_ddl, meta_jsonb)`.
   - Parsed on open and DDL commit into an immutable `*Catalog` snapshot published via `atomic.Pointer[Catalog]`. Because `sys_schema` lives in the MVCC `Pager`, **transactional DDL** (`begin; create table ...; alter table ...; rollback;`) and snapshot-consistent schema reads work automatically.
5. **Logical Optimizer & Typed Vectorized Execution (`internal/plan`, `internal/exec`):**
   - `prql.Pipeline` lowers into a relational logical algebra (`internal/plan`) optimized via composable passes (view expansion, subquery decorrelation, predicate pushdown, `OR`-union planning, schema-narrowing column pruning, covering/expression/partial index selection, join ordering).
   - Physical execution (`internal/exec`) uses typed columnar `Chunk` vectors (`[]int64`, `[]float64`, `[]bool`, flat `[]byte` + offsets, validity bitmaps, selection vectors)—eliminating `[]any` boxing, GC pointer-scanning overhead, and ad-hoc `*_fast.go` operator forks. Operators expose uniform traits (`Children()`, `Explain()`, `Stats()`, `Rebind()`).
6. **Native `*ghala.DB` Go API + Thin `database/sql` Adapter (`ghala`, `internal/driver`):**
   - Make `*ghala.DB` (`ghala.Open(path, opts...)`) the primary public Go API with typed functional `Option`s (`WithDurability`, `WithCacheSize`, `WithReadOnly`, `WithFS`, `WithEncryption`, `WithCommitHook`), zero-allocation `rows.ScanStruct(&u)` directly from column vectors, and explicit instance ownership (no hidden global path-singleton registry).
   - Provide `database/sql` interoperability via `ghala.OpenSQL` / `db.SQLDB()` / `driver.Connector` (retaining `sql.Open("ghala", dsn)` as a thin adapter).
7. **Bottom-Up Cutover Workflow (`arch/v1-core`):**
   - Build bottom-up on `arch/v1-core` while keeping `internal/prql`, `internal/jsonb`, `internal/csvread`, `internal/telemetry`, and `benchmarks/e2e` intact. Cut over `ghala` and `internal/driver` in Phase 3 and delete the replaced legacy packages (`storage`, `buffer`, `wal`, `encoding`, `index`, `table`, `composite`, old `catalog`, `exec`, `engine`).

---

## Phased Campaign & Release Arc (`v0.3` → `v1.0`)

### Legacy Alpha Baseline *(Superseded by `arch/v1-core`)*
- **`v0.2.0` & `v0.3.0`** *(Shipped on `main`)* — Initial slotted-page, heap-staged `Workspace`, in-memory B+Tree, and `[]any` Volcano prototype; established the PRQL front-end, test/golden suites, and SQLite E2E benchmark baseline.

### Phase 0 — High-Level Architecture Contracts, VFS & DST Harness
- Establish high-level architectural contracts in `docs/FORMAT_V1.md` (superblock flags, 8 KiB page envelope, `CRC32C`, `ReservedBytesPerPage` + encryption model, MVCC WAL & recovery principles, Row/TOAST & clustered B+Tree principles) and `docs/PRQL_GRAMMAR.md` (currently implemented PRQL/DDL/DML grammar + canonical DDL and `v1.0` extension conventions). Exact byte layouts and new grammar clauses are pinned just-in-time by the phases that implement and verify them.
- Build `internal/vfs` (OS, `:memory:`, `embed.FS`/`io.ReaderAt`) and the deterministic simulation harness (`internal/vfs/simvfs`: deterministic PRNG, 3-tier durability, sector-granular torn writes, `SIGKILL`/OS/power-loss crash cuts, fault injection, virtual clock).

### Phase 1 — Core Storage (`page`, `pager`, `record`, `btree`) & Format v1 Binary Pin
- Pin exact Format v1 binary layouts in `docs/PHASE_1_PLAN.md` and `docs/FORMAT_V1.md` alongside implementation and `simvfs` DST verification.
- Implement `internal/page`, `internal/pager` (single Clock buffer pool, page-level MVCC WAL, WAL-Index, savepoint truncation, group commit, background checkpointer, transactional freelist, AES-256-GCM encryption), `internal/record` (`O(1)` column offsets, compact integer encodings, per-column TOAST overflow, `initialDefault` support), and `internal/btree` (clustered table B+Tree, secondary/unique/covering B+Trees, page merge/rebalance, structural `Verify`).
- **Exit gate:** Randomized DST crash/power-loss and concurrent snapshot-reader/writer runs pass with zero corruption; unbounded 10M-row transactions execute within bounded pool RAM.

### Phase 2 — Transactional Catalog & Native Go API (`catalog`, `db`, `driver`)
- Implement `internal/catalog` (`sys_schema` B+Tree, canonical DDL persistence, immutable `atomic.Pointer[Catalog]` snapshots).
- Implement `internal/db` and root `package ghala`: native `*ghala.DB`, `WriteTx`, non-blocking `ReadTx` snapshots, savepoints, transactional DDL, online `Backup`, `VerifyFile`, `?mode=ro` & `embed.FS` zero-write opens, and page-level encryption at rest.
- Build the thin `database/sql` adapter (`internal/driver` / `driver.Connector`).
- **Exit gate:** Transactional DDL commit/rollback/crash matrix green; long-running snapshot readers never block writer commits; encrypted & `embed.FS` round-trips verified.

### Phase 3 — Logical Optimizer, Vectorized Execution & Cutover (`plan`, `exec`, `stmt`)
- Implement `internal/plan` (logical algebra + optimization passes: view expansion, subquery decorrelation, predicate pushdown, `OR` union, column pruning, covering/expression/partial index matching, join ordering) and `internal/exec` (typed vectorized `Chunk` operators + uniform traits).
- Implement `internal/stmt` (DML, `on conflict` including composite targets, `returning`, foreign keys, CHECK constraints, CSV bulk-load) and `internal/informationschema` (`tables`, `columns`, `indexes`, `constraints`, `views`, `enums`, `attributes`, `telemetry`).
- **Cutover:** Switch `ghala` and `internal/driver` onto the new core, delete all replaced legacy packages (`storage`, `buffer`, `wal`, `encoding`, `index`, `table`, `composite`, legacy `catalog`/`engine`/`exec`), and audit/remove obsolete microbenchmarks.
- **Exit gate:** 100% of existing `golden_test.go`, `ghala_test.go`, and `driver` compliance tests pass on the new engine; `benchmarks/e2e` validates major latency and allocation reductions vs. the `v0.3.0` baseline.

### Phase 4 (`v0.4.0`) — Native Full-Text Search (FTS5-Equivalent)
- Implement `internal/fts` (pure-stdlib normalized `words` + `trigram` tokenizers, query parser with `mode:forgiving`/`strict`, BM25F scoring) and `internal/ftsindex` (immutable 8 KiB paged segments and manifest stored **directly through `internal/pager`**—no separate LRU cache, dirty tracker, or overlay).
- Wire the `search` PRQL transform, unified `~` trigram substring matching, Block-Max WAND Top-K pruning, and planner Top-K pushdown.
- **Exit gate:** `Indexed BMW ≡ Indexed DAAT ≡ Scan Fallback` differential checks green; crash-mid-compaction DST green; SQLite FTS5 E2E benchmark suite competitive/beating FTS5.

### Phase 5 (`v0.5.0`) — Operational Tooling, `VACUUM` & Local-First Polish
- Online `VACUUM` / base-file compaction and truncation, plus commit/change hooks for reactive local-first applications.
- Terminal CLI/REPL (`query`, `schema`, `explain analyze`, `verify`, `backup`, `vacuum`, logical `dump`/`restore`, CSV/JSON export).
- Complete `information_schema` introspection and finalize `ghala.Config` / DSN / error-sentinel audit.
- **Exit gate:** CLI E2E workflows, semantic `dump → restore` round-trip checks, and sustained-churn space stability tests green.

### Phase 6 (`v0.9.0` → `v1.0.0`) — Fuzzing Campaign, Proper Benchmark Suite, Hardening & Format Freeze
- **Dedicated Fuzzing Campaign:** Broad continuous fuzzing across the PRQL parser/lowerer, `record`/B+Tree/FTS binary codecs, MVCC WAL recovery, and differential SQLite query oracle testing.
- **Proper End-to-End Benchmark Suite:** Replace ad-hoc microbenchmarks with a curated, realistic workload benchmark suite measuring `p50`/`p99`/`p99.9` latency, bulk/concurrent throughput, heap allocations, RSS, and disk space amplification against SQLite & FTS5, followed by targeted metric hillclimbing.
- **Format & API Freeze:** Lock Format v1 and public Go API, commit golden cross-version `.ghala` compatibility fixtures in CI, run multi-hour chaos (`SIGKILL`, torn writes, I/O faults) and `-race` soak validation, sync all documentation, and tag **`v1.0.0`**.

---

## Phase Delivery Workflow (Mandatory for Every Phase)

Every phase (`Phase 0` through `Phase 6`) follows the same disciplined loop—no exceptions:

1. **Phase Design Doc (`docs/PHASE_<N>_PLAN.md`):** Write a detailed specification covering only what that phase implements and verifies (package layout, interfaces, invariants, edge cases, and small self-contained slices). Cross-phase specs (`docs/FORMAT_V1.md`, `docs/PRQL_GRAMMAR.md`) begin as high-level architectural contracts in Phase 0 and have their concrete byte-level and grammar sections pinned as each implementing phase ships and passes tests/DST.
2. **Design Adversarial Review Loop (max 3 rounds):** Audit the design doc with a fresh, independent read-only reviewer each round (given only the design doc and specs). Fix every **Blocking** and **Major** issue and re-review up to **3 rounds**. If Blocking/Major issues remain after round 3, **stop and reevaluate everything** before writing any code.
3. **Red-Green Implementation:** Build the phase in small, self-contained TDD slices (failing table-driven/DST/property tests first → minimal, allocation-conscious implementation).
4. **Implementation Adversarial Review Loop (max 3 rounds):** Audit the implementation with a fresh, independent read-only reviewer each round (given only the `git diff`, touched files, and specs). Fix every **Blocking** and **Major** finding (with regression tests) and re-review up to **3 rounds**. If issues remain after round 3, **stop and reevaluate everything**.
5. **Local CI Gate & Small Commits:** Run the full `ghala-ci` gate (`golangci-lint`, `-race` + coverage, applicable fuzz/bench/E2E checks) and commit in small, self-contained logical units where possible.

---

## Testing & Benchmarking Strategy

- **Audit and prune microbenchmarks as we go:** Isolated microbenchmarks (`*_bench_test.go` over internal helpers) often optimize for unrepresentative call patterns and create maintenance drag. As legacy packages are retired in Phases 1–3, remove low-value microbenchmarks instead of porting them blindly.
- **Correctness during buildout (Phases 0–5):** Rely on unit tests, property/state-machine tests, `simvfs` deterministic simulation testing (DST) for crash/concurrency matrices, `-race`, `VerifyFile`, and the existing `golden_test.go` / `ghala_test.go` / `driver` E2E suites.
- **Dedicated Fuzzing & Proper Benchmark Campaign at the end (Phase 6):** Once the full architecture is integrated, run a focused campaign to build comprehensive fuzz targets (differential SQLite oracle, codec/recovery fuzzers) and a clean, realistic end-to-end benchmark suite (`benchmarks/e2e` + workload benchmarks) that drives final `v1.0.0` performance hillclimbing.

---

## Format Stability Guarantees (Built In From Phase 0)

Rather than deferring extensibility to `v0.8.0`, Format v1 establishes every long-term safeguard from Phase 0:

- **Feature-flag bitmasks in Page 0:** Major Version `1` paired with `ReadCompatFlags` and `WriteCompatFlags` so post-`1.0` optional features (e.g., vector indexes) only restrict databases that enable them.
- **Dynamic `sys_schema` B+Tree:** Eliminates hardcoded system table page slots; adding views, expression/partial indexes, or new metadata never breaks the catalog binary layout.
- **`ReservedBytesPerPage` in Page 0:** Reserves configurable trailing bytes per page (`0` default, `28` for AEAD nonce + auth tag) cleanly inside `vfs`/`pager`.
- **Independent index & transient WAL versioning:** Version indexes and the transient WAL independently from base-file format major version.
- **Cross-version CI fixtures:** Starting at the `v0.9` freeze, open, query, mutate, and verify golden `.ghala` fixtures from every prior frozen release on every CI run.

---

## Pre-1.0 Checklist

- **Public Go API & Driver:** Freeze `*ghala.DB`, functional `Option`s, `ScanStruct` tag rules, sentinel errors, Go scan types (`uuid`, `json`, `date`, `time`, `enum`), and the thin `database/sql` `driver.Connector` / DSN contract.
- **PRQL Dialect & Introspection:** Freeze formal Ghala-PRQL DDL/DML grammar (`create view`, `create text index`, `on conflict`, `vacuum`), search operator contracts (`search`, `~`), comparison/`NULL`/`NaN`/enum ordering rules, and `information_schema` views.
- **Behavioral Defaults:** Confirm default `durability` mode (`process-crash` vs. `os-crash`), snapshot isolation semantics, and transactional DDL behavior.
- **Storage & Operational Conventions:** Lock sidecar filenames (WAL/lock), memcomparable key encodings, Format v1 spec, and verify all in-tree specs match code.

---

## Post-`v1.0` (`v1.x`) & Out of Scope

- **Unlocked in `v1.x` via Format v1 feature flags:** Native vector similarity search (pairing with FTS for hybrid local search) and additional index/function modules without breaking `v1.0` files.
- **Out of Scope for `v1.0`:** Multi-process concurrent writers (single-process single-writer / multi-reader remains the design center), SQL triggers, implicit `rowid` pseudo-columns, and distributed replication/clustering.

---

## Campaign & Release Tracker

| Phase / Version | Theme | Status | Primary Outcome |
| :--- | :--- | :--- | :--- |
| **`v0.2`–`v0.3`** | Legacy alpha baseline | Shipped (`main`) | Initial prototype, PRQL front-end, golden/E2E & SQLite benchmark baselines |
| **Phase 0** | High-level contracts, VFS & DST | Next (`arch/v1-core`) | High-level Format v1 & PRQL grammar contracts, `internal/vfs` + `simvfs` crash harness |
| **Phase 1** | Core storage & Format v1 pin | Planned | Pin Format v1 binary layouts, unified `Pager` + MVCC WAL, clustered `btree`, `record` + TOAST |
| **Phase 2** | Catalog & Go API | Planned | `sys_schema` B+Tree, transactional DDL, `*ghala.DB`, snapshot reads, encryption, `embed.FS` |
| **Phase 3** | Optimizer, exec & cutover | Planned | Logical optimizer (`plan`), vectorized `Chunk` (`exec`), E2E parity, legacy delete & bench audit |
| **Phase 4 (`v0.4`)** | Native FTS | Planned | `internal/fts` + `internal/ftsindex` on `Pager`, BM25F, Block-Max WAND, `search` & `~` |
| **Phase 5 (`v0.5`)** | Ops & tooling | Planned | Online `VACUUM`, CLI/REPL, `dump`/`restore`, commit hooks, complete `information_schema` |
| **Phase 6 (`v0.9`–`v1.0`)** | Fuzz, bench & GA | Planned | End-of-campaign fuzzers, proper E2E benchmarks, hillclimbing, CI fixtures, `v1.0.0` |
