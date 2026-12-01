# ZenithDB Roadmap to v1.0

> **Updated:** 2026-11-30 · **Current Release:** `v0.2.0`  
> **Scope:** High-level guiding roadmap to `v1.0.0`. All prior planning, audit, and optimization docs have been superseded and archived under `docs/archive/`.

ZenithDB is a pure-Go (`CGO_ENABLED=0`), zero-dependency, local-first embedded relational database powered by **PRQL** and Go's `database/sql`. Every milestone prioritizes general-purpose reliability, query power, and operational maturity without overfitting to any single application. Version boundaries across `v0.3`–`v0.7` remain flexible and may be rebalanced as priorities evolve.

---

## What `v1.0` Means (The Four Commitments)

1. **On-disk format stability & upgradeability:** A frozen v1 file format with forward/backward version checks and logical dump/restore tooling.
2. **Data safety & crash resilience:** Proven crash and power-loss durability, bounded disk and memory usage under sustained churn, and atomic transactional DDL.
3. **Stable Go API & PRQL core:** Frozen public Go API, full `database/sql` compliance, and well-defined PRQL grammar and error semantics.
4. **Operational completeness:** First-class CLI tooling for inspection and maintenance, built-in observability, and predictable performance without pathological cliffs.

---

## Release Arc (`v0.2` → `v1.0`)

### `v0.2.0` *(Shipped — Foundation Baseline)*
- Core slotted-page engine, WAL crash recovery, staged write transactions, dynamic buffer pool, and single-writer multi-reader concurrency.
- Pipelined PRQL queries and extended DML (`returning`, guarded `on conflict`, `alter table`, bulk CSV import), secondary B+Tree and trigram text indexes, rich types (`blob`, `uuid`, `json`, enums, composites), and structural integrity verification.

### `v0.3.0` — Storage Health, Write Throughput & Core Query Speed
- **Storage & memory resilience:** Reclaim empty heap pages under churn, introduce `vacuum`/`compact`, allow large transactions to exceed fixed buffer-pool RAM bounds safely, and tune overflow page eviction.
- **Write & substring-search speed:** Close bulk-sync and write-commit gaps via batch-sorted index maintenance and skipping unchanged text-index updates; accelerate substring search with sorted posting keys and leapfrog intersection.
- **Query speed & operational polish:** First-class anti-join execution and faster grouped aggregation, read-only database/transaction support (`?mode=ro` and read-only `Tx`), and full public documentation parity.

### `v0.4.0` — Native Full-Text Search (FTS5-Equivalent)
- **Word-token inverted index:** Engine-maintained, transactional `words` tokenizer alongside the existing `trigram` tokenizer — no triggers or virtual-table boilerplate.
- **Search expressiveness & latency:** Multi-word boolean matching, word-prefix queries, short-token (`1–2` char) lookup, and scoped column/index targeting at sub-millisecond interactive latency.
- **Ranking & benchmarking:** `BM25` relevance scoring, per-column weights, top-K early stopping, and continuous dual-engine benchmarks against SQLite FTS5.

### `v0.5.0` — Relational Expressiveness & Safe Migrations
- **Richer indexing:** Expression indexes (covering case-insensitive sorting/filtering and JSON paths) and partial indexes.
- **Planner reach:** Covering (index-only) scans, general `OR` index union, and filter subqueries (`exists`, `in`).
- **Schema safety & ergonomics:** Composite `on conflict` targets, persisted views, and **transactional DDL** for atomic multi-step migrations.

### `v0.6.0` — Tooling, Portability & Local-First Features
- **CLI & portability:** Terminal CLI/REPL for querying, schema inspection, `explain analyze`, integrity checks, backup, and `vacuum`; logical dump/restore and CSV/JSON export; read-only opening from `io.ReaderAt` / `embed.FS`.
- **Concurrency & reactivity:** Snapshot read transactions (consistent multi-statement reads without blocking writers) and commit/change hooks for reactive local-first applications.
- **Extensible format foundation:** Prepare the on-disk format for long-term backwards compatibility via header feature-flag bitmasks, a dynamic catalog root directory, extensible catalog entries, reserved per-page trailing space for encryption/checksums, and per-index + independent transient WAL versioning.
- **Security & modern embedded workloads:** Optional pure-Go page encryption at rest and evaluation of native vector similarity search to pair with `v0.4` full-text search.

### `v0.7.0` — Hardening, Fuzzing, Metric Hillclimbing & Format Freeze
- **Format & API freeze:** Lock the v1 on-disk format, commit golden cross-version compatibility fixtures in CI, verify upgrade/migration paths, and audit and freeze the public Go API and PRQL surface.
- **Intensive fuzz & chaos validation:** Differential query oracle fuzzing against SQLite, extended `SIGKILL` crash matrices, I/O fault injection, and multi-hour soak tests.
- **Metric hillclimbing:** Systematic latency, tail-latency (`p99`/`p99.9`), allocation, and space-amplification tuning until every `v1.0` benchmark gate is green.

### `v1.0.0` — General Availability
- Production-ready stable release meeting all four `v1.0` commitments and passing every continuous quality gate.

---

## Preventing Format Breakage Before `v1.0`

To avoid backwards-incompatible format breaks after `v1.0` (while keeping freedom to evolve before the freeze), the pre-`1.0` format architecture puts six safeguards in place:

- **Feature-flag bitmasks in Page 0:** Replace exact file-version equality with a frozen Major Version plus read/write/incompatible feature flags (and finalize the file magic header before freeze), so optional post-`1.0` features only restrict databases that use them.
- **Catalog root directory:** Replace hardcoded reserved system page slots with a dynamic catalog root directory so adding new system tables never collides with user pages.
- **Extensible catalog entries:** Support optional tagged metadata (or canonical DDL text) in catalog records so new column, index, or view attributes never invalidate older catalog layouts.
- **Reserved per-page trailing bytes:** Reserve configurable trailing bytes per page in the file header so future page-level encryption or stronger checksums drop in cleanly without redefining slotted pages.
- **Per-index & independent WAL versioning:** Version indexes independently so new index formats only trigger index rebuilds rather than full-database migrations, keep the transient WAL versioned separately from base files, and preserve per-row format tag dispatch.
- **Cross-version CI fixtures:** Starting at the `v0.7` freeze, open, query, mutate, and verify golden `.zdb` fixtures from every prior frozen release on every CI run.

---

## Continuous `v1.0` Quality Gates

Before tagging `v1.0.0`, every release passes through these automated engineering gates:

- **Fuzzing & Correctness:** Continuous fuzzing of the PRQL parser/lowerer, row/page codecs, B+Tree operations, and WAL recovery; differential query oracle testing against SQLite; zero data races (`-race`); and full structural integrity checks on every test and soak DB.
- **Cross-Version Format Compatibility:** Automated CI checks opening, reading, writing, and integrity-verifying golden `.zdb` fixtures from every prior frozen release.
- **Metric Hillclimbing (Latency, Memory & Space):** Tracked `p50`/`p99`/`p99.9` query and commit latency, bulk throughput, heap allocations, and disk space amplification across `10k`/`70k`, churn, cold-cache, large-transaction, and FTS5 suites — eliminating performance regressions and tail-latency spikes.
- **Durability & Chaos:** Automated process-crash (`SIGKILL`), torn-write, and I/O fault-injection testing paired with long-running soak workloads showing zero corruption, data loss, or goroutine/fd leaks.
- **Operational & API Readiness:** Complete `database/sql` compliance, working CLI and dump/restore workflows, verified format versioning, and accurate user documentation.

---

## Out of Scope for `v1.0`

- Multi-process concurrent writers (single-process single-writer / multi-reader remains the design center)
- SQL triggers and implicit `rowid` pseudo-columns
- Distributed replication or clustering inside the core engine

---

## Release Tracker

| Version | Theme | Status | Primary Outcome |
|:---|:---|:---|:---|
| **`v0.2.0`** | Foundation baseline | Shipped | Core storage, WAL recovery, staged tx, PRQL DDL/DML, secondary & trigram indexes |
| **`v0.3.0`** | Storage health & throughput | Next | Churn reclamation, `vacuum`, unbounded tx, faster bulk sync, anti-join & read-only mode |
| **`v0.4.0`** | Native FTS5-equivalent | Planned | Tokenized word index, prefix/multi-word search, `BM25` ranking, sub-ms latency |
| **`v0.5.0`** | Relational & migration power | Planned | Expression/partial indexes, covering scans, `OR` union, subqueries, transactional DDL |
| **`v0.6.0`** | Tooling & local-first | Planned | CLI/REPL, dump/restore, `embed.FS` reads, snapshot reads, change hooks, encryption |
| **`v0.7.0`** | Hardening & format freeze | Planned | v1 format lock, differential/chaos fuzzing, end-to-end latency & space hillclimbing |
| **`v1.0.0`** | General availability | Planned | Stable API, stable format, all quality & performance gates green |
