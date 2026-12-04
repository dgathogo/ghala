# Ghala Roadmap to v1.0

> **Updated:** 2026-12-03 · **Current Release:** `v0.3.0`  
> **Scope:** High-level guiding roadmap to `v1.0.0`. All prior planning, audit, and optimization docs have been superseded and archived under `docs/archive/`.

Ghala is a pure-Go (`CGO_ENABLED=0`), zero-dependency, local-first embedded relational database powered by **PRQL** and Go's `database/sql`. Every milestone prioritizes general-purpose reliability, query power, and operational maturity without overfitting to any single application. Minor release boundaries across `v0.3`–`v0.9` remain flexible and may be rebalanced as priorities evolve.

---

## What `v1.0` Means (The Four Commitments)

1. **On-disk format stability & upgradeability:** A frozen v1 file format with forward/backward version checks and logical dump/restore tooling.
2. **Data safety & crash resilience:** Proven crash and power-loss durability, bounded disk and memory usage under sustained churn, and atomic transactional DDL.
3. **Stable Go API & PRQL core:** Frozen public Go API, full `database/sql` compliance, and well-defined PRQL grammar and error semantics.
4. **Operational completeness:** First-class CLI tooling for inspection and maintenance, built-in observability, and predictable performance without pathological cliffs.

---

## Release Arc (`v0.2` → `v1.0`)

Each milestone focuses on one cohesive, balanced theme rather than bundling unrelated subsystems:

### `v0.2.0` *(Shipped — Foundation Baseline)*
- Core slotted-page engine, WAL crash recovery, staged write transactions, dynamic buffer pool, and single-writer multi-reader concurrency.
- Pipelined PRQL queries and extended DML (`returning`, guarded `on conflict`, `alter table`, bulk CSV import), secondary B+Tree and trigram text indexes, rich types (`blob`, `uuid`, `json`, enums, composites), and structural integrity verification.

### `v0.3.0` — Write Throughput, Query Speed & Read-Only Polish
- **Write & substring-search speed:** Close bulk-sync and write-commit gaps via batch-sorted index maintenance and skipping unchanged text-index updates; accelerate substring search with Big-Endian sorted trigram postings and leapfrog intersection.
- **Query speed:** First-class Hash Anti-Join execution (preserving index-only group counting when exclusion sets are empty) and faster grouped aggregation.
- **Operational polish:** Read-only database and transaction support (`?mode=ro` and read-only `Tx`) plus full public documentation parity.

### `v0.4.0` — Native Full-Text Search (FTS5-Equivalent)
- **Word-token inverted index:** Engine-maintained, transactional `words` tokenizer alongside the existing `trigram` tokenizer, compact inverted postings with column bitmasks, and batch-sorted segment writes — no triggers or virtual-table boilerplate.
- **Search expressiveness & latency:** Multi-word boolean matching, word-prefix queries, short-token (`1–2` char) lookup, and scoped column/index targeting at sub-millisecond interactive latency.
- **Ranking & benchmarking:** `BM25` relevance scoring, per-column weights, top-K early stopping, and continuous dual-engine benchmarks against SQLite FTS5.

### `v0.5.0` — Storage Reclamation, Compaction & Unbounded Transactions
- **Space reclamation & compaction:** Unlink and reclaim empty heap pages under sustained churn, and add `vacuum`/`compact` with base-file truncation.
- **Memory & eviction bounds:** Allow dirty pages whose WAL records are durable to evict cleanly during oversized commits (removing fixed pool-RAM ceilings) and tune overflow page eviction.

### `v0.6.0` — Relational Expressiveness & Transactional Migrations
- **Richer indexing & planner reach:** Expression indexes (case-insensitive sorting/search, JSON paths), partial indexes, covering (index-only) scans, general `OR` index union, and filter subqueries (`exists`, `in`).
- **Schema safety & introspection:** Composite `on conflict` targets, persisted views, complete `information_schema` (`indexes`, `constraints`), and **transactional DDL** for atomic multi-step migrations.

### `v0.7.0` — Tooling, Portability & Local-First Concurrency
- **CLI & portability:** Terminal CLI/REPL (`query`, `schema`, `explain analyze`, `verify`, `backup`, `vacuum`), logical dump/restore, CSV/JSON export, and read-only opening from `io.ReaderAt` / `embed.FS`.
- **Concurrency & reactivity:** Snapshot read transactions (consistent multi-statement reads without blocking writers) and commit/change hooks for reactive local-first applications.

### `v0.8.0` — Extensible Format v1, Encryption & Pre-1.0 API Audit
- **Extensible format foundation:** Reset alpha file version and row format tags (`0x03`/`0x04`) to clean **File Format v1** and **Row Format v1**; add Page 0 feature-flag bitmasks and finalized magic header, dynamic catalog root directory, extensible catalog entries, `ReservedBytesPerPage`, per-index and independent transient WAL versioning, and locked sidecar filenames.
- **Encryption at rest:** Optional pure-Go page-level encryption built cleanly on `ReservedBytesPerPage`.
- **Pre-1.0 API & contract audit:** Export custom-binding interfaces, finalize Go scan types, complete sentinel errors, and lock DSN options and default durability semantics.
- **Top-level DB config & option cleanup:** Audit all accumulated engine and DSN options after `v0.8` features land, evaluate exporting a typed top-level `ghala.Config` / `driver.Connector` (`sql.OpenDB`) for Go-typed settings (`io.ReaderAt`/`embed.FS`, hooks, encryption), and prune or consolidate obsolete knobs before the `v0.9.0` freeze.

### `v0.9.0` — Hardening, Fuzzing, Metric Hillclimbing & Format Freeze *(RC)*
- **Zero new features:** Lock the v1 on-disk format and commit golden cross-version compatibility fixtures in CI.
- **Intensive fuzz & chaos validation:** Differential SQLite oracle fuzzing, extended `SIGKILL` crash matrices, I/O fault injection, and multi-hour soak tests.
- **Metric hillclimbing:** Systematic latency (`p50`/`p99`/`p99.9`), allocation, and space-amplification tuning until every `v1.0` benchmark gate is green.

### `v1.0.0` — General Availability
- Stable release meeting all four `v1.0` commitments and passing every continuous quality gate.

---

## Preventing Format Breakage Before `v1.0`

To avoid backwards-incompatible format breaks after `v1.0` (while keeping freedom to evolve before the `v0.9` freeze), the `v0.8` format architecture establishes six safeguards:

- **Feature-flag bitmasks in Page 0:** Reset the alpha file and row format numbers to clean **v1** (`File Format v1` / `Row Format v1`) and replace exact file-version equality with a frozen Major Version plus read/write/incompatible feature flags (and finalize the file magic header before freeze), so optional post-`1.0` features only restrict databases that use them.
- **Catalog root directory:** Replace hardcoded reserved system page slots with a dynamic catalog root directory so adding new system tables never collides with user pages.
- **Extensible catalog entries:** Support optional tagged metadata (or canonical DDL text) in catalog records so new column, index, or view attributes never invalidate older catalog layouts.
- **Reserved per-page trailing bytes:** Reserve configurable trailing bytes per page (`ReservedBytesPerPage`) so page-level encryption or stronger checksums drop in cleanly without redefining slotted pages.
- **Per-index & independent WAL versioning:** Version indexes independently so new index formats only trigger index rebuilds rather than full-database migrations, keep the transient WAL versioned separately from base files, and preserve per-row format tag dispatch.
- **Cross-version CI fixtures:** Starting at the `v0.9` freeze, open, query, mutate, and verify golden `.ghala` fixtures from every prior frozen release on every CI run.

---

## Pre-1.0 Breaking-Change Checklist

Non-format contracts that must be settled before `v1.0` (targeted across `v0.3`–`v0.8`):

- **Public Go API & Driver:** Export custom-binding interfaces (`CompositeValuer`), freeze Go scan types (`uuid`, `json`, `date`, `time`, `enum`), finalize sentinel errors and `ScanStruct` tag rules, evaluate exporting a typed top-level `ghala.Config` / `driver.Connector`, and audit/prune DSN option names and values.
- **PRQL Dialect & Introspection:** Freeze extended DDL/DML syntax (`create text index`, `on conflict`, `create view`, `vacuum`), search operator contracts (`~`, `text.search`, `text.match`, `text.rank`), comparison/`NULL`/`NaN`/enum ordering rules, and `information_schema` views.
- **Behavioral Defaults:** Land transactional DDL before `1.0` (replacing implicit DDL auto-commit), confirm the default `durability` mode, and finalize `ReadOnly` and isolation-level transaction semantics.
- **Storage & Operational Conventions:** Lock sidecar filenames (WAL/lock), Big-Endian/memcomparable index key encodings, and keep all in-tree format specs verified against code.

---

## Continuous `v1.0` Quality Gates

- **Fuzzing & Correctness:** Continuous fuzzing of the PRQL parser/lowerer, row/page codecs, B+Tree operations, and WAL recovery; differential query oracle testing against SQLite; zero data races (`-race`); and full structural integrity checks on every test and soak DB.
- **Cross-Version Format Compatibility:** Automated CI checks opening, reading, writing, and integrity-verifying golden `.ghala` fixtures from every prior frozen release.
- **Metric Hillclimbing (Latency, Memory & Space):** Tracked `p50`/`p99`/`p99.9` query and commit latency, bulk throughput, heap allocations, and disk space amplification across `10k`/`70k`, churn, cold-cache, large-transaction, and FTS5 suites — eliminating performance regressions and tail-latency spikes.
- **Durability & Chaos:** Automated process-crash (`SIGKILL`), torn-write, and I/O fault-injection testing paired with long-running soak workloads showing zero corruption, data loss, or goroutine/fd leaks.
- **Operational & API Readiness:** Complete `database/sql` compliance, working CLI and dump/restore workflows, verified format versioning, and accurate user documentation.

---

## Post-`v1.0` (`v1.x`) & Out of Scope

- **Unlocked in `v1.x` via extensible format:** Native vector similarity search (pairing with `v0.4` FTS for hybrid local search) and additional index/function modules via feature flags without breaking `v1.0` files.
- **Out of Scope for `v1.0`:** Multi-process concurrent writers (single-process single-writer / multi-reader remains the design center), SQL triggers, implicit `rowid` pseudo-columns, and distributed replication/clustering.

---

## Release Tracker

| Version | Theme | Status | Primary Outcome |
|:---|:---|:---|:---|
| **`v0.2.0`** | Foundation baseline | Shipped | Core storage, WAL recovery, staged tx, PRQL DDL/DML, secondary & trigram indexes |
| **`v0.3.0`** | Write & query speed | Shipped | Batch-sorted writes, Big-Endian trigram leapfrog, anti-join, read-only mode |
| **`v0.4.0`** | Native FTS5-equivalent | Next | Tokenized word index, prefix/multi-word search, `BM25` ranking, sub-ms latency |
| **`v0.5.0`** | Storage reclamation | Planned | Churn page reclamation, `vacuum`/`compact`, unbounded tx eviction, overflow tuning |
| **`v0.6.0`** | Relational & migrations | Planned | Expression/partial indexes, covering scans, `OR` union, subqueries, transactional DDL |
| **`v0.7.0`** | Tooling & local-first | Planned | CLI/REPL, dump/restore, `embed.FS` reads, snapshot reads, commit/change hooks |
| **`v0.8.0`** | Format extensibility & API | Planned | Header flags, dynamic catalog, `ReservedBytesPerPage`, encryption, API/grammar audit |
| **`v0.9.0`** | Hardening & RC freeze | Planned | v1 format lock, CI compat fixtures, oracle/chaos fuzzing, metric hillclimbing |
| **`v1.0.0`** | General availability | Planned | Stable API, stable format, all quality & performance gates green |
