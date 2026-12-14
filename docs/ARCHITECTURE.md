# Ghala Architecture

> As-built architecture and invariants. Release priorities live in [`docs/ROADMAP.md`](ROADMAP.md); on-disk Format v1 layouts in [`docs/FORMAT_V1.md`](FORMAT_V1.md); and the formal language grammar in [`docs/PRQL_GRAMMAR.md`](PRQL_GRAMMAR.md).

## Layering

Dependencies are unidirectional — a lower layer never imports a higher one (enforced by `depguard` in `.golangci.yml`):

```
cmd/ghala → ghala *(root)* → internal/driver → internal/db → internal/{stmt,informationschema} → internal/{exec,plan} → internal/{catalog,prql} → internal/{btree,valcmp,record} → internal/{pager,page,vfs}
```

| Package | Responsibility |
|:---|:---|
| `internal/vfs`, `internal/vfs/simvfs` | Pure OS / memory / `io.ReaderAt` / `fs.FS` VFS contract and deterministic crash/fault simulator |
| `internal/page` | Format v1 8 KiB Page 0 superblock, 32 B page envelope, CRC32C, and AES-256-GCM/HKDF codecs |
| `internal/pager` | Clock buffer pool, SWMR MVCC WAL, two-chain freelist, checkpoints, and streaming `Backup` |
| `internal/record` | Row Format v1 codec, `O(1)` column projection, per-column TOAST (`KindOverflow`), and memcomparable keys |
| `internal/valcmp` | Three-valued logic, exact mixed-numeric (`2^53`) comparators, and index bound normalization |
| `internal/btree` | Clustered `int64` Table B+Trees, secondary/unique/`INCLUDE` Index B+Trees, `BulkLoader`, and `Verify` |
| `internal/catalog` | `sys_schema` B+Tree, immutable MVCC `*Catalog` snapshots, and DDL catalog mutations |
| `internal/prql` | PRQL front-end: `token`, `lexer`, `ast`, `parser`, `ir`, `format`, `sema`, and the `prql` facade |
| `internal/plan` | Logical/physical query planner, constant folding, filter pushdown, index selection, and join ordering |
| `internal/exec` | Columnar `Chunk` runtime, `WorkMem` accounting, expression evaluator, and Volcano operators |
| `internal/informationschema` | Vectorized `information_schema.*` virtual tables over `*catalog.Catalog` and `*telemetry.Collector` |
| `internal/stmt` | Transactional DML, `CHECK`/`UNIQUE`/`FK` enforcement, `ON CONFLICT`, `RETURNING`, CSV import, and index builds |
| `internal/db` | Engine coordinator, `SchemaEpoch`-keyed LRU plan cache, `EXPLAIN [ANALYZE]`, sessions, canonical errors, and `VerifyDatabase` |
| `internal/driver` | Thin `database/sql/driver` connector and DSN parser (`ghala` driver); never imports root `ghala.dev` |
| `ghala` *(root)* | Public `*ghala.DB` API, `Open`, `OpenReaderAt`, `OpenSQL`, `(*DB).SQLDB`, `Option`s, `(*Rows).ScanStruct`, `VerifyFile`, and sentinel errors |
| `internal/csvread`, `internal/jsonb`, `internal/telemetry` | Stdlib-only leaf packages for CSV parsing, binary JSONB codecs, and atomic engine metrics |
| `internal/fts`, `internal/ftsindex` | Text tokenizers, BM25F scoring, and paged full-text index primitives |
| `cmd/ghala` | Zero-internal-import CLI and interactive REPL importing only `$gostd` and root `ghala.dev` |

## Front-end boundary

- **PRQL-first.** The parser accepts the PRQL grammar; `internal/prql/sema` lowers the supported dialect to `ir` and reports `ErrUnimplemented` for unsupported constructs (`docs/PRQL_GRAMMAR.md`).
- The backend consumes only the `internal/prql` facade (and shared leaf `internal/prql/token`) — never `prql/ast`, `prql/lexer`, `prql/parser`, `prql/sema`, `prql/ir`, or `prql/format`.
- The front-end is **storage-free and I/O-free** (no storage imports and no `os` filesystem access).
- **CSV ingestion is DDL.** `create table [if not exists] <name> from_csv "<path>"` and `… from_text format:csv "<data>"` validate arguments in the front-end and infer/load rows in the engine via `internal/csvread`.

## Concurrency, transactions & durability

- **SWMR MVCC WAL.** Unlimited non-blocking `ReadTx` snapshots (`BeginRead`/`View` and `sql.TxOptions{ReadOnly: true}`) read consistent `(snapshotLSN, SuperblockMeta, *Catalog)` snapshots concurrently with a single serialized `WriteTx`.
- **Group commit (`Update`).** Autocommit writes and `DB.Update` callbacks batch onto a leader-owned `(WriteTx, *catalog.WriteCatalog)` with per-writer `(Savepoint, wcat.Savepoint)` isolation, publishing committed catalog snapshots and `TraceHooks.OnCommit` callbacks immediately after `wal.Sync` succeeds.
- **Configurable durability.** `WithDurability` (DSN `durability=`) selects `DurabilityProcessCrash` (default), `DurabilityOSCrash` (`SyncOS`), or `DurabilityPowerLoss` (`SyncFull` / `F_FULLFSYNC`).
- **Checkpointing & freelist.** `CheckpointPassive` flushes frames with `LSN <= min(latestCommittedLSN, oldestActiveReaderLSN)` after a `SyncFull` barrier; `CheckpointRestart` drains active readers and rotates the ping-pong WAL generation. Freed pages are persisted to the on-disk freelist and promoted for allocation reuse once `oldestActiveReaderLSN >= freeCommitLSN`.
- **Read-only opens.** `WithReadOnly(true)` (DSN `read_only=true`), `OpenReaderAt`, and `WithFS` acquire a shared advisory lock (where applicable) and perform zero disk writes, reading committed WAL frames in memory.

## Storage & on-disk format

- **Format v1 (`docs/FORMAT_V1.md`).** Fixed `8192`-byte pages: Page 0 separates a 256 B immutable creation prefix (`CipherSuite`, `KDFParams`, `64 B` `KeyVerifier` headroom) from two 4 KiB-isolated 512 B ping-pong mutable slots carrying `DynamicReadCompatFlags` and `DynamicWriteCompatFlags`; `<db>-wal` uses a dual 4 KiB-isolated ping-pong WAL header and 48 B frame headers.
- Every non-superblock page (`1 <= PageID < TotalPages`) carries a 32 B envelope (`Kind`, `Flags`, `CRC32C` bound to `PageID` + `DBSalt`, `PageLSN`, 16 B `TypeHeader`) and optional AES-256-GCM reserve (`[Tag:16B][Nonce:12B]`, `40 B` default reserve) with a persistent $2^{32}$ write budget (`ErrKeyRotationRequired`, reset online by `Vacuum`).
- **Row Format v1 & B+Trees.** `internal/record` encodes `NullBitmap + optional ToastBitmap + uint16 EndOffsets` (`MaxColumns = 2048`), per-column 20 B `ToastPointer` chains (`KindOverflow`), nested `Struct` (`MaxStructBytes = 65535`), and memcomparable keys (`MaxIndexKeyBytes = 1900`). `internal/btree` implements clustered `int64` Table B+Trees and secondary/unique/`INCLUDE` Index B+Trees with stable `RootPageID`s.
- **Structural verification.** `DB.Verify` and `ghala.VerifyFile` run inside a `ReadTx`, verifying Page 0, freelist, `sys_schema`, all table/index B+Trees, FTS segments, and TOAST chains while asserting 100% page accounting across `[0, TotalPages)`.

## Operational limits & encryption key rotation

- **Cross-process vs. in-process concurrency:** Within a single Go process, unlimited non-blocking MVCC `ReadTx` snapshots run concurrently with one serialized `WriteTx`. Across OS processes, `<db>` uses whole-file advisory locks (`1 rw` process **or** `N ro` processes; contended opens return `ErrLocked`). Use `DB.Backup` or `ghala backup` from the owning process for live external inspection.
- **Memory & buffer pool bounds:** The Clock buffer pool (`WithCacheSize`, `32 MiB` / `4,096` frames default) returns `ErrBufferPoolExhausted` only if all eligible frames are pinned simultaneously; operator memory (`sort`, `hash join`, `group`) is bounded by `WithWorkMem` (`64 MiB` default, returning `ErrMemoryLimitExceeded`).
- **Structural bounds:** `MaxTotalPages = 2^32 - 1` (`4,294,967,295` pages, ~32 TiB base file), `MaxColumns = 2,048`, `MaxStructBytes = 65,535 B`, `MaxIndexKeyBytes = 1,900 B`, `MaxValueBytes = 256 MiB` default, and optional WAL growth backpressure via `WithMaxWALSize` (`ErrWALSizeLimitExceeded`).
- **AES-256-GCM nonce budget & rotation:** Each `(KDFSalt, DBSalt)` allows at most $2^{32}$ encrypted page writes (~32 TiB cumulative writes) before returning `ErrKeyRotationRequired`. Calling `DB.Vacuum(ctx)` or `ghala vacuum` rebuilds a compacted image online with rotated `(KDFSalt, DBSalt)` under the caller's existing encryption key to reset the write budget to zero without blocking concurrent readers.

## Package boundaries (enforced by `depguard` in `.golangci.yml`)

- Every internal package uses strict unidirectional `depguard` allow-lists (`vfs-stdlib-only`, `page-stdlib-only`, `pager-layering`, `record-layering`, `btree-layering`, `catalog-layering`, `valcmp-layering`, `plan-layering`, `exec-layering`, `stmt-layering`, `informationschema-layering`, `db-layering`, `driver-layering`, `ghala-layering`, `cmd-ghala-public-only`).
- `internal/driver` imports only `$gostd`, `ghala.dev/internal/vfs`, and `ghala.dev/internal/db` — never root `ghala.dev`.
- All JSON encoding/decoding uses `encoding/json/v2` / `encoding/json/jsontext` (`json-v2-only`).

## Removed legacy designs

- No SQL parser — the language is PRQL.
- No per-connection transaction log or `unsafe` catalog string arena.
