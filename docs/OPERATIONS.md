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

- **Native API (`*ghala.DB`):** `ghala.Open(path, opts...)`, `ghala.OpenWithContext(ctx, path, opts...)`, `ghala.OpenReaderAt(r, size, opts...)`
- **`database/sql` API (`*sql.DB`):** `ghala.OpenSQL(dsn, opts...)`, `sql.Open("ghala", dsn)`, or `db.SQLDB()` on an already-open `*ghala.DB`

The path/DSN is a filesystem path, or `:memory:` for an isolated transient in-memory database:

| DSN | Meaning |
|:---|:---|
| `./data.ghala` | Open or create a database file (created if absent). |
| `:memory:` | Transient in-memory database; nothing is persisted. |

Because Ghala enforces single-writer / multi-reader advisory OS locks (`ghala.ErrLocked` on conflicting `rw` opens), use `(*ghala.DB).SQLDB()` when sharing one open database instance with `database/sql`.

Additional query parameters are appended cleanly with standard URL syntax:

```text
./data.ghala?busy_timeout=2s&durability=power-loss
```

---

## Configuration (`ghala.Option` & DSN)

Open-time options are passed as `ghala.Option` values or DSN query parameters. Unknown or malformed options are rejected at open rather than silently ignored.

| DSN Option | Values | Default | Equivalent `ghala.Option` |
|:---|:---|:---|:---|
| `mode` | `rw`, `ro` | `rw` | `ghala.WithReadOnly(bool)` |
| `read_only` | `true`, `false` | `false` | `ghala.WithReadOnly(bool)` |
| `no_create` | `true`, `false` | `false` | `ghala.WithNoCreate(bool)` |
| `durability` | `process-crash`, `os-crash`, `power-loss` | `process-crash` | `ghala.WithDurability(mode)` |
| `busy_timeout` | Go duration (`5000ms`, `2s`), bare ms, or `0` | `5s` | `ghala.WithBusyTimeout(d)` |
| `cache_size` | Non-negative byte size (`0` = default `32 MiB`) | `32 MiB` | `ghala.WithCacheSize(bytes)` |
| `work_mem` | Non-negative byte size (`0` = default `64 MiB`), or `unlimited` | `64 MiB` | `ghala.WithWorkMem(bytes)` / `ghala.WithUnlimitedWorkMem()` |
| `max_wal_size` | Non-negative byte size (`0` = unbounded) | `0` | `ghala.WithMaxWALSize(bytes)` |
| `max_value_bytes` | Non-negative integer up to `2 GiB - 1` (`0` = default `256 MiB`) | `256 MiB` | `ghala.WithMaxValueBytes(bytes)` |
| `auto_checkpoint` | Page threshold (DSN/CLI `0` disables; in Go `WithAutoCheckpoint(0)` uses the `1000`-page default) | `1000` pages | `ghala.WithAutoCheckpoint(pages)` |
| `disable_auto_checkpoint` | `true`, `false` | `false` | `ghala.WithDisableAutoCheckpoint(bool)` |
| `plan_cache_size` | Non-negative integer (`0` disables) | `256` | `ghala.WithPlanCacheSize(n)` |
| `reserved_bytes` | `uint16` per-page reserve | `0` (`40` encrypted default, `28..256`) | `ghala.WithReservedBytes(n)` |
| `encryption_key` / `key_hex` | 64-char hex 32-byte key | plaintext | `ghala.WithEncryption(key)` |

Native Go options without DSN equivalents include `ghala.WithFS`, `ghala.WithEmbedFS`, `ghala.WithReaderAt`, `ghala.WithCommitHook`, `ghala.WithLogger`, and `ghala.WithNow`. Note that combining `ghala.WithUnlimitedWorkMem()` (or `?work_mem=unlimited`) with `ghala.WithWorkMem(n > 0)` returns `ghala.ErrInvalidArgument` at open, and Go callers disabling background checkpointing should pass `ghala.WithDisableAutoCheckpoint(true)`.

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
| `process-crash` (default) | none — durability deferred to the next checkpoint | a crash of this process |
| `os-crash` | `fsync` to the OS write cache | an OS crash |
| `power-loss` | flush to physical media (`F_FULLFSYNC` on macOS) | power loss |

Under `process-crash`, a committed transaction becomes durable once a checkpoint runs; a power loss before then can lose recent commits while leaving the database consistent (matching SQLite `synchronous=NORMAL` in WAL mode). Choose `power-loss` when no committed transaction may be lost (matching SQLite `synchronous=FULL` with `fullfsync=ON`). The `ghala` CLI defaults `--durability` to `os-crash` for safer standalone invocations, while the Go API and DSN default to `process-crash`. In-memory databases (`:memory:`) are transient by definition.

---

## Concurrency & Advisory Locking

* **Single writer.** Within an open process, DDL and DML mutations serialize behind the pager write lock with configurable `busy_timeout`.
* **Concurrent MVCC readers.** Reads and read-only transactions (`db.BeginRead(ctx)` or `sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})`) capture non-blocking MVCC snapshots without waiting on writers.
* **Cross-process advisory locking.** Opening a database read-write acquires an exclusive OS advisory file lock, while `WithReadOnly(true)` / `?mode=ro` acquires a shared OS advisory lock (`1 rw` process OR `N` concurrent `ro` processes; contended opens fail cleanly with `ghala.ErrLocked`).

---

## Storage Limits & Encryption Budget

* **Columns per table:** up to `2,048` columns (`MaxColumns`).
* **Composite struct size:** up to `65,535` bytes serialized (`MaxStructBytes`).
* **TOASTed value size:** up to `256 MiB` by default (configurable via `WithMaxValueBytes` / `max_value_bytes`).
* **Index key size:** up to `1,900` bytes (`MaxIndexKeyBytes`; larger keys fail with `ghala.ErrIndexKeyTooLarge`).
* **File size:** 32-bit page IDs at 8 KiB per page cap a database file at ~`32 TiB`.
* **Encryption nonce budget & online `VACUUM`:** Encrypted databases track encrypted page writes under the NIST SP 800-38D $2^{32}$-write budget per `(KDFSalt, DBSalt)` (~32 TiB cumulative writes) and return `ghala.ErrKeyRotationRequired` at exhaustion. Run `db.Vacuum(ctx)` or `ghala vacuum` to compact pages and rotate `(KDFSalt, DBSalt)` online under the same master key, resetting the nonce budget to zero.

---

## Observability & Diagnostics

Ghala exposes zero-dependency local-only telemetry (`db.Stats()` or `information_schema.telemetry`) with zero outbound network calls:

```prql
from information_schema.telemetry
filter metric == "tx_committed_total" || metric == "gate_busy_total"
select { metric, value }
```

For offline or embedded integrity checks, `ghala.VerifyFile(ctx, path, opts...)` validates Page 0, freelist chains, `sys_schema`, B+Tree structure, TOAST overflow chains, FTS segments/manifests, and 100% page ownership accounting.

---

## CLI & Interactive REPL (`cmd/ghala`)

Build or install the CLI with `CGO_ENABLED=0 go install ghala.dev/cmd/ghala@latest`:

```bash
# Execute DDL/DML and query with streaming formats (table, csv, json, jsonl)
ghala exec --db ./data.ghala 'create table notes { id = int primary_key, body = text }; insert notes [{ id = 1, body = "hello" }];'
ghala query --db ./data.ghala --read-only --format jsonl 'from notes | sort id'
ghala explain --db ./data.ghala --analyze 'from notes | filter id == 1'
ghala schema --db ./data.ghala

# Database operations & maintenance
ghala stats --db ./data.ghala --format json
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
* **Read-only inspection defaults:** `explain`, `schema`, `stats`, and `dump` default to `--read-only=true` so they inspect live databases via shared locks without waiting for an exclusive lock (pass `--read-only=false` if WAL recovery or write access is needed; `--no-create` is ignored when read-only).
* **Encryption keys:** Prefer `--key-file <path>` (accepts raw 32-byte binary or 64-hex-character files) or `--key-stdin` (when stdin is not used by the command). `GHALA_KEY_HEX` is supported for convenience (note that environment variables can remain visible in `/proc/<pid>/environ` on Linux); `--key-hex` is legacy and visible in local process listings.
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
