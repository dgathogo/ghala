# Ghala Operations, Configuration & CLI Reference

> See [`ARCHITECTURE.md`](ARCHITECTURE.md) for internal layering, [`FORMAT_V1.md`](FORMAT_V1.md) for binary invariants, and [`../README.md`](../README.md) for quick start.

## Table of Contents

- [Connection Strings & Open APIs](#connection-strings--open-apis)
- [Configuration (`ghala.Option` & DSN)](#configuration-ghalaoption--dsn)
- [Durability Modes](#durability-modes)
- [Concurrency & Advisory Locking](#concurrency--advisory-locking)
- [Storage Limits & Encryption Budget](#storage-limits--encryption-budget)
- [Observability & Diagnostics](#observability--diagnostics)
- [CLI & Interactive REPL (`cmd/ghala`)](#cli--interactive-repl-cmdghala)
- [Errors & Sentinel Types](#errors--sentinel-types)

---

## Connection Strings & Open APIs

Ghala provides two Go entry points:

- **Native API (`*ghala.DB`):** `ghala.Open(path, opts...)`, `ghala.OpenWithContext(ctx, path, opts...)`, `ghala.OpenReaderAt(ctx, r, size, opts...)`
- **`database/sql` API (`*sql.DB`):** `ghala.OpenSQL(dsn, opts...)`, `sql.Open("ghala", dsn)`, or `db.SQLDB()` on an already-open `*ghala.DB`

The path/DSN is a filesystem path, or `:memory:` for an isolated transient in-memory database:

| DSN | Meaning |
|:---|:---|
| `./data.ghala` | Open or create a database file (created if absent). |
| `:memory:` | Transient in-memory database; nothing is persisted. |

Because Ghala enforces single-writer / multi-reader advisory OS locks (`ghala.ErrLocked` on conflicting `rw` opens), use `(*ghala.DB).SQLDB()` when sharing one open database instance with `database/sql`.

Additional query parameters are appended with standard URL syntax:

```text
./data.ghala?busy_timeout=2s&durability=power-loss
```

---

## Configuration (`ghala.Option` & DSN)

Open-time options are passed as `ghala.Option` values or DSN query parameters. Unknown or malformed options are rejected at open rather than silently ignored.

| DSN Option | Values | Default | Equivalent `ghala.Option` |
|:---|:---|:---|:---|
| `read_only` | `true`, `false` | `false` | `ghala.WithReadOnly(bool)` |
| `no_create` | `true`, `false` | `false` | `ghala.WithNoCreate(bool)` |
| `durability` | `process-crash`, `os-crash`, `power-loss` | `process-crash` | `ghala.WithDurability(mode)` |
| `busy_timeout` | Go duration (`5000ms`, `2s`, or `0s` to disable) | `5s` | `ghala.WithBusyTimeout(d)` |
| `cache_size` | Non-negative byte size (`0` = default `32 MiB`) | `32 MiB` | `ghala.WithCacheSize(bytes)` |
| `work_mem` | Non-negative byte size (`0` = default `64 MiB`), or `unlimited` | `64 MiB` | `ghala.WithWorkMem(bytes)` / `ghala.WithUnlimitedWorkMem()` |
| `max_wal_size` | Non-negative byte size (`0` = unbounded) | `0` | `ghala.WithMaxWALSize(bytes)` |
| `max_value_bytes` | Non-negative integer up to `2 GiB - 1` (`0` = default `256 MiB`) | `256 MiB` | `ghala.WithMaxValueBytes(bytes)` |
| `auto_checkpoint` | Page threshold (`0` disables background checkpointing) | `1000` pages | `ghala.WithAutoCheckpoint(pages)` |
| `plan_cache_size` | Non-negative integer (`0` disables) | `256` | `ghala.WithPlanCacheSize(n)` |
| `reserved_bytes` | `uint16` per-page reserve | `0` (`40` encrypted default, `28..256`) | `ghala.WithReservedBytes(n)` |
| `track_reader_stacks` | `true`, `false` | `false` | `ghala.WithTrackReaderStacks(bool)` |
| `slow_query_threshold` | Non-negative Go duration (`0s` captures all when capacity > 0) | `0s` | `ghala.WithSlowQueryLog(threshold, cap)` |
| `slow_query_capacity` | Integer in `0..4096` (`0` disables) | `0` | `ghala.WithSlowQueryLog(threshold, cap)` |
| `encryption_key` | 64-char hex 32-byte key | plaintext | `ghala.WithEncryption(key)` |

Native Go options without DSN equivalents include `ghala.WithFS`, `ghala.WithLogger`, `ghala.WithTraceHooks`, and `ghala.WithNow`. Note that combining `ghala.WithUnlimitedWorkMem()` (or `?work_mem=unlimited`) with `ghala.WithWorkMem(n > 0)` returns `ghala.ErrInvalidArgument` at open, and Go callers disabling background checkpointing should pass `ghala.WithAutoCheckpoint(0)`.

```go
// Native *ghala.DB (default: process-crash durability).
db, _ := ghala.Open("./data.ghala")

// Survive power loss via database/sql.
sqlDB, _ := ghala.OpenSQL("./data.ghala?durability=power-loss&busy_timeout=2s")

// Read-only handle (shared OS lock, zero disk writes).
ro, _ := ghala.Open("./data.ghala", ghala.WithReadOnly(true))

// Non-blocking MVCC read-only transaction (both native and database/sql).
rtx, _ := db.BeginRead(ctx)
sqlTx, _ := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
```

---

## Durability Modes

`durability` trades commit latency for crash survivability: the default (`process-crash`) performs no per-commit sync barrier, while `power-loss` flushes the WAL to physical media on every commit.

| Mode | Commit barrier | A committed transaction survives |
|:---|:---|:---|
| `process-crash` (default) | none (durability deferred to the next checkpoint) | a crash of this process |
| `os-crash` | `fsync` to the OS write cache | an OS crash |
| `power-loss` | flush to physical media (`F_FULLFSYNC` on macOS) | power loss |

Under `process-crash`, a committed transaction becomes durable once a checkpoint runs; a power loss before then can lose recent commits while leaving the database consistent (matching SQLite `synchronous=NORMAL` in WAL mode). Choose `power-loss` when no committed transaction may be lost (matching SQLite `synchronous=FULL` with `fullfsync=ON`). The `ghala` CLI defaults `--durability` to `os-crash` for safer standalone invocations, while the Go API and DSN default to `process-crash`. In-memory databases (`:memory:`) are transient by definition.

---

## Concurrency & Advisory Locking

* **Single writer.** Within an open process, DDL and DML mutations serialize behind the pager write lock with configurable `busy_timeout`.
* **Concurrent MVCC readers.** Reads and read-only transactions (`db.BeginRead(ctx)` or `sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})`) capture non-blocking MVCC snapshots without waiting on writers.
* **Cross-process advisory locking.** Opening a database read-write acquires an exclusive OS advisory file lock, while `WithReadOnly(true)` / `?read_only=true` acquires a shared OS advisory lock (`1 rw` process OR `N` concurrent `ro` processes; contended opens fail with `ghala.ErrLocked`).

---

## Storage Limits & Encryption Budget

* **Columns per table:** up to `2,048` columns (`MaxColumns`).
* **Composite struct size:** up to `65,535` bytes serialized (`MaxStructBytes`).
* **TOASTed value size:** up to `256 MiB` by default (configurable via `WithMaxValueBytes` / `max_value_bytes`).
* **Index key size:** up to `1,900` bytes (`MaxIndexKeyBytes`; larger keys fail with `ghala.ErrIndexKeyTooLarge`).
* **File size:** 32-bit page IDs at 8 KiB per page cap a database file at ~`32 TiB`.
* **Encryption nonce budget & online `VACUUM`:** Encrypted databases track encrypted page writes under the NIST SP 800-38D $2^{32}$-write budget per `(KDFSalt, DBSalt)` (~32 TiB cumulative writes) and return `ghala.ErrKeyRotationRequired` at exhaustion. Run `db.Vacuum(ctx)` or `ghala vacuum` to compact pages and rotate `(KDFSalt, DBSalt)` online under the same master key, resetting the nonce budget (leaving only the small count of page writes from compaction itself).

---

## Observability & Diagnostics

Ghala exposes zero-dependency local-only telemetry, tracing hooks, structured logging, and forensic diagnostics with zero outbound network calls:

### Live Telemetry & `information_schema`

* **Unified counters & gauges (`db.Stats()` & `information_schema.telemetry`):** Both Go `(*DB).Stats()` and SQL/PRQL `information_schema.telemetry` read live pager counters (`pool_hits_total`, `pool_misses_total`, `pages_evicted_total`, `pages_flushed_total`, `wal_frames_written_total`, `wal_frames_replayed_total`, `wal_size_bytes`, `active_readers`, `oldest_reader_lsn`, `oldest_reader_age_ms`, `checkpoints_completed_total`, `encrypted_page_writes_total`), plan-cache stats, query counters (`queries_total`, `query_errors_total`), transaction accounting (`tx_active`, `tx_committed_total`, `tx_aborted_total`, `tx_group_commit_batches_total`, `tx_update_calls_committed_total`, `tx_savepoint_rollbacks_total`), and background engine errors (`errors_total`).
* **Per-object storage utilization (`(*DB).StorageStats` & `information_schema.storage`):** Walks B+Tree, overflow/TOAST, and FTS page headers in an MVCC snapshot (`ghala.WithIncludeToast(true|false)`) to report per-table, index, TOAST, and FTS page counts, heights, and fill factors without decoding row payloads.
* **Active readers (`(*DB).ActiveReaders` & `information_schema.active_readers`):** Lists open `ReadTx` handles pinning snapshots or blocking WAL checkpoints/resets; opt into `ghala.WithTrackReaderStacks(true)` to capture caller stacks for leak triage (`0` allocation overhead when disabled).
* **Slow-query & recent-error ring buffer (`ghala.WithSlowQueryLog(threshold, capacity)` & `information_schema.slow_queries`):** Bounds up to 4,096 slow or errored statements by execution active time (excluding caller think-time), automatically replacing inline literals with `?`.
* **Structured `EXPLAIN` (`(*DB).Explain`):** Returns `ghala.ExplainReport` (`Plan`, `Text`, `Analyze`, `PlanCacheHit`, `CompileDuration`, `WorkMemLimitBytes`, `WorkMemPeakBytes`) via `WithExplainAnalyze`, `WithExplainArgs`, and `WithExplainAllowAnalyze`.

```prql
from information_schema.telemetry
filter metric == "pool_hits_total" || metric == "tx_committed_total"
select { metric, value }
```

### Tracing Hooks, `runtime/trace`, & Structured Logging

* **Zero-overhead trace callbacks (`ghala.WithTraceHooks(TraceHooks)`):** Emits `context.Context`-propagating hooks across `OnQueryStart`/`OnQueryDone` (two-phase streaming `*Rows` timing separating active work from caller think-time), `OnWriteTxStart`/`OnWriteTxDone`, `OnCommit` (invoked under the write lock; do not block or re-enter writes), `OnReadTxStart`/`OnReadTxDone`, and `OnLifecycleStart`/`OnLifecycleDone` (`Open`, `Checkpoint`, `Vacuum`, `Backup`), plus guarded `runtime/trace` regions (`trace.IsEnabled()`).
* **Structured logging (`ghala.WithLogger(*slog.Logger)`):** Emits redacted `Info` (recovery, vacuum), `Warn` (WAL backpressure, stalled readers, latched 80%/95% encryption nonce warnings, background checkpoint errors), and `Debug` (slow queries with inline literals redacted to `?`, redacted statement error categories). Never logs bound parameters, encryption keys, `KDFSalt`, or row payloads.

### Integrity Verification, Offline Inspection, Live Socket Server & `doctor`

* **Structural verification (`VerifyFile`, `DB.Verify`, `ReadTx.Verify`, `WriteTx.Verify`):** Validates Page 0, freelist chains, `sys_schema`, B+Tree structure, TOAST chains, FTS manifests/segments, and 100% page accounting, preserving any partial `VerifyReport` counts collected before an error.
* **Offline read-only forensic inspector (`ghala.dev/inspect`: `inspect.Header`, `inspect.WAL`, `inspect.Page`, `inspect.Freelist`):** Acquires shared locks read-only without WAL replay or file mutation, supporting `.vacuum-tmp` precedence (`inspect.WithRawBase`), WAL-aware vs base-only reads (`inspect.WithBaseOnly`), and keyless vs keyed (`inspect.WithKey`) inspection.
* **Live Unix-socket diagnostics (`ghala.dev/diag`):** Embed `diag.NewHandler(db, opts...)`, `diag.StartUnix(ctx, db, sockPath, opts...)`, or `diag.ListenUnix(...)` to serve strictly read-only endpoints (`GET /stats`, `/telemetry`, `/readers`, `/slow-queries`, `/storage`, and `POST /explain`) over a `0600` Unix domain socket when an owning process holds `LockExclusive`. Restrict analyze execution with `diag.WithAllowExplainAnalyze(false)`.
* **Support bundle (`ghala doctor`):** Generates a JSON/JSONL triage report combining offline Page 0/WAL/freelist/verify/storage probes with optional live `--socket` capture. Forces read-only mode, records locked/corrupt/keyless errors without aborting, redacts file/socket paths, reader stack directory prefixes, and `DBSalt` by default (`--no-redact` opts out), and never exposes keys, `KDFSalt`, or row data.

---

## CLI & Interactive REPL (`cmd/ghala`)

Build or install the CLI with `CGO_ENABLED=0 go install ghala.dev/cmd/ghala@latest`:

```bash
# Execute DDL/DML and query with streaming formats (table, csv, json, jsonl)
ghala exec --db ./data.ghala 'create table notes { id = int primary_key, body = text }; insert notes [{ id = 1, body = "hello" }];'
ghala query --db ./data.ghala --read-only --format jsonl 'from notes | sort id'
ghala explain --db ./data.ghala --analyze --format json 'from notes | filter id == 1'
ghala schema --db ./data.ghala

# Live & offline diagnostics
ghala stats --db ./data.ghala --tables --format json
ghala stats --socket /var/run/ghala-diag.sock --tables
ghala explain --socket /var/run/ghala-diag.sock --analyze 'from notes'
ghala inspect header --db ./data.ghala --format json
ghala inspect wal --db ./data.ghala
ghala inspect page --db ./data.ghala --id 1 --base-only
ghala inspect freelist --db ./data.ghala
ghala doctor --db ./data.ghala --socket /var/run/ghala-diag.sock --out bundle.json

# Database operations & maintenance
ghala verify --db ./data.ghala
ghala backup --db ./data.ghala ./data.backup.ghala
ghala vacuum --db ./data.ghala
ghala dump --db ./data.ghala > dump.prql
ghala restore --db ./restored.ghala dump.prql
ghala import-csv --db ./data.ghala --table people --delimiter "," --commit-every 0 people.csv

# Interactive REPL (Ctrl+C cancels the running query without exiting the session)
ghala repl --db ./data.ghala
# Dot-commands: .help, .tables, .schema, .mode <table|csv|json|jsonl>, .timer [on|off], .explain [analyze] <q>, .examples, .stats, .verify, .quit
```

Operational notes for `cmd/ghala` and `Restore`:

* **CLI `--durability` default:** CLI subcommands default `--durability` to `os-crash` (override with `--durability process-crash` or `--durability power-loss`).
* **Read-only inspection defaults:** `explain`, `schema`, `stats`, and `dump` default to `--read-only=true` so they inspect live databases via shared locks without waiting for an exclusive lock (pass `--read-only=false` if WAL recovery or write access is needed). Explicitly combining `--read-only` and `--no-create` fails with `ghala.ErrInvalidArgument`; `--no-create` is ignored only when `--read-only` is left at its implicit default on a file-backed path for those four commands (on `:memory:`, `--read-only` defaults to `false` so `--no-create` is forwarded).
* **Encryption keys:** Supply keys via `--key-file <path>` (accepts raw 32-byte binary or 64-hex-character files) or `--key-stdin` (expects a 64-hex-character line; when stdin is not used by the command).
* **`import-csv` options:** `--commit-every 0` (the default) wraps the entire import in one atomic transaction; pass `--commit-every <N>` to opt into chunked commits on huge datasets, alongside `--delimiter`, `--null-string`, `--no-header`, and `--create=false`.
* **Large atomic `Restore`:** `DB.Restore` executes the entire dump atomically inside one `WriteTx` so cyclic foreign keys and deferred indexes never expose partial state; keep `WithMaxWALSize(0)` (default unbounded) or size `MaxWALSize` above the restore volume so large restores do not hit `ErrWALSizeLimitExceeded`.

---

## Errors & Sentinel Types

Ghala exports canonical sentinel errors and diagnostic types for `errors.Is()` / `errors.As()` comparisons across both `*ghala.DB` and `database/sql`:

* `ghala.ErrLocked`: Database file or write gate is locked / busy timeout exceeded.
* `ghala.ErrReadOnly`: Write, DDL, or mutating statement attempted on a read-only database or read-only transaction.
* `ghala.ErrClosed`: Operation attempted on a closed database, statement, or session.
* `ghala.ErrCorrupt`: Database file, WAL, or page structure corruption detected.
* `ghala.ErrUnsupportedFormat`: Unsupported database format version, WAL version, cipher suite, or compatibility flag.
* `ghala.ErrInvalidKey`: Invalid or missing 32-byte encryption key.
* `ghala.ErrKeyRotationRequired`: Encrypted $2^{32}$ page-write nonce budget exhausted; online `Vacuum` required.
* `ghala.ErrUniqueViolation`: Primary key or unique index constraint collision.
* `ghala.ErrForeignKeyViolation`: Foreign key constraint violation.
* `ghala.ErrCheckViolation`: `CHECK` constraint violation.
* `ghala.ErrNotNullViolation`: `NOT NULL` constraint violation.
* `ghala.ErrMemoryLimitExceeded`: Query operator `WorkMem` limit exceeded.
* `ghala.ErrBufferPoolExhausted`: All buffer pool frames are pinned simultaneously.
* `ghala.ErrWALSizeLimitExceeded`: Configured `MaxWALSize` backpressure limit exceeded.
* `ghala.ErrIndexKeyTooLarge`: Encoded index key exceeds the 1,900-byte limit.
* `ghala.ErrValueTooLarge`: Value exceeds `MaxValueBytes` or `MaxStructBytes`.
* `ghala.ErrNotFound`: Referenced table, column, index, view, type, key, or file not found.
* `ghala.ErrAlreadyExists`: Object or file already exists.
* `ghala.ErrInvalidArgument`: Invalid option, DSN, parameter, type, or argument.
* `ghala.ErrTxState`: Invalid transaction or savepoint state.
* `ghala.ErrUnimplemented`: Parsed PRQL feature not implemented by the execution engine.
* `ghala.ErrNoRows`: `QueryRow` returned no rows (alias of `sql.ErrNoRows`).
* `*ghala.SyntaxError`, `*ghala.SemanticError`: PRQL lexical/parser (`Line`, `Column`) and semantic diagnostic errors.
