# Ghala Architecture

> As-built architecture and invariants — the source of truth for design questions
> and for the review/spec checks. Release priorities live in `ROADMAP.md`; on-disk
> layouts in the in-tree specs `internal/encoding/ROW_FORMAT.md` and
> `internal/wal/CRASH_RECOVERY_MATRIX.md`.

## Layering

Dependencies are unidirectional — a lower layer never imports a higher one:

```
driver / root → engine → prql · exec · stmt → table · catalog · index → buffer · wal · page · storage · encoding
```

| Package | Responsibility |
|:---|:---|
| `internal/page` | Slotted page, `RowID`, 8 KiB buffer pool (`GetBuffer`/`PutBuffer`) |
| `internal/storage` | `FileManager`, Page 0 `Header0`, OS file lock |
| `internal/buffer` | Buffer pool (`Pool`, `Frame`, clock replacer) |
| `internal/wal` | WAL writer, frames, analysis/redo |
| `internal/encoding` | Row codec, JSONB column, scalar type encodings |
| `internal/index` | B+Tree tree + page layout, memcomparable key encoding |
| `internal/catalog` | Schema catalog, `sys_*` tables, composite/enum types |
| `internal/table` | Physical table storage (heap, mutations), the `View` seam, `Workspace` |
| `internal/composite` | Composite value layer (`Record`, Flatten/Assemble) |
| `internal/typemap` | IR ↔ storage type bridge |
| `internal/prql` | PRQL front-end: `ast` · `ir` · `lexer` · `parser` · `sema` · `token` |
| `internal/exec` | Planner, Volcano operators, expression evaluator |
| `internal/stmt` | DDL/DML statement executors |
| `internal/engine` | Session, coordinator, transactions, recovery, checkpoints |
| `internal/driver` | `database/sql` driver |
| `internal/csvread` | CSV document parsing into a typed table (std-only leaf) |
| `internal/informationschema`, `internal/jsonb`, `internal/telemetry` | Virtual views, JSONB codec, metrics |

## Front-end seam

- **PRQL-first.** The parser accepts the full PRQL grammar; `internal/prql/sema`
  is the backend gate — it lowers the executable subset to `ir` and reports
  `ErrUnimplemented` for everything else. Capability is decided in `sema`, never
  in the parser.
- The backend consumes only the `prql` facade — never `prql/ast|lexer|parser|sema|ir`.
  `prql/token` is the one sanctioned shared leaf.
- The front-end is **storage-free and I/O-free** (no
  `catalog`/`encoding`/`page`/`storage`/`wal`/`index`/`exec`, and no filesystem
  access).
- **CSV ingestion is a statement, not a query source.** `create table [if not
  exists] <name> from_csv "<path>" [sep:] [header:]` and `… from_text
  format:csv "<data>" [sep:] [header:]` create a real table whose schema is
  inferred from the CSV data. The front-end validates the source arguments only
  (no I/O); the **engine** reads the file (via the std-only `internal/csvread`
  leaf), infers the schema, and loads the rows. The old ephemeral `from_text`/
  `read_csv` pipeline sources and `ir.Pipeline.ReadsFile` were removed.
- **Language reference:** the canonical PRQL book is vendored at `docs/prql-reference/` (source `github.com/PRQL/prql` → `web/book/src/reference/`; rendered at `prql-lang.org/book`). Read the relevant page there when a construct's semantics matter — e.g. `docs/prql-reference/stdlib/transforms/aggregate.md` for `aggregate`/`group`. It is gitignored/local-only. Re-vendor: `mkdir -p docs/prql-reference && curl -sSL https://codeload.github.com/PRQL/prql/tar.gz/refs/heads/main | tar -xz -C docs/prql-reference --strip-components=5 prql-main/web/book/src/reference`

## Concurrency & transactions

- **Single-writer, multi-reader.** `Database.writerMu` serializes writers
  (a transaction from `BeginTx` to `Commit`/`Rollback`; auto-commit per
  statement); the reader gate (`Database.gate`) excludes readers only while
  committed pages mutate — DDL, an auto-commit apply, and a commit's apply burst.
- **Staged writes.** DML stages into a `table.Workspace` (tentative `RowID`s
  flagged `page.FlagTentative`, patches, deletes) and is applied at commit under
  the exclusive reader gate; the commit frames the touched pages and writes the
  commit mark. Rollback discards the workspace — nothing was applied. Staged
  rows live in the Go heap with no spill, so a workspace caps live staged rows
  at `table.DefaultStagedRowLimit` (10M; `ErrWorkspaceFull` past it), tunable per
  database via `engine.Options.StagedRowLimit` (DSN `staged_row_limit`). The buffer pool starts at
  `defaultBufferPoolFrames` (1,024 frames = 8 MiB) and may grow dynamically up
  to `defaultMaxBufferPoolFrames` (16,384 frames = 128 MiB) when a single
  transaction's working set exceeds base capacity, shrinking back once dirty
  frames checkpoint clean (`buffer_pool_frames` and `max_buffer_pool_frames`
  DSN options). These caps bound transaction memory and the exclusive-gate apply
  burst without artificially limiting table size.
- **Commit durability is configurable.** `engine.Options.Durability` (DSN
  `durability=`) selects the barrier every commit applies to the WAL:
  `DurabilityProcessCrash` (the default) writes the frames and commit mark to the
  OS but does not flush them, deferring durability to the next checkpoint;
  `DurabilityOSCrash` fsyncs the WAL to the OS write cache; `DurabilityPowerLoss`
  flushes it to physical media (`F_FULLFSYNC` on macOS). The buffer pool's
  write-ahead tripwire admits only pages whose WAL frame is durable, so under
  deferred durability committed pages stay in the pool until a checkpoint's
  `Sync` flushes the log; the checkpoint, the `flush` admin statement, and a
  dirty startup recovery checkpoint all flush the WAL before any page reaches
  the base file (clean opens with zero WAL frames and no header reconciliation
  skip the startup checkpoint). `wal.Writer.WriteCommitMark`/`ApplyCommitBarrier`
  split the mark from the barrier so a group commit can make several marks
  durable with one barrier.
- **Group commit.** A commit writes its mark, releases the writer lock and the
  reader gate, then asks `commitGroup` to make its mark durable. The first
  waiter becomes the leader and flushes the WAL once on behalf of every mark
  written so far; the rest wait for that flush. Because a barrier flushes the
  whole file, one leader flush makes every earlier mark durable, so N concurrent
  commits pay one barrier instead of N. The barrier runs without the writer
  lock, so concurrent commits keep writing marks while it is in flight; those
  marks batch into the next barrier. Passive checkpoints normally run
  asynchronously in the background via `SnapshotAndFlush` under a shared
  reader-gate snapshot (running synchronously only when the pool grew past its
  base capacity to shrink excess frames back). A mark-write
  failure still reverts the applied pages under the writer lock; a *barrier*
  failure is reported after the lock is released, so the transaction stays
  applied in memory (its mark is written, so recovery would replay it) rather
  than being reverted unsafely.
- The single data path is the `table.View` seam: every logical read/write of row
  data crosses it. Physical-layer machinery (WAL replay, checkpoint images,
  orphan sweep) is the only exception.
- **Atomic bulk-load.** `create table … from_csv/from_text` is DDL-like: it
  auto-commits an open transaction, takes the writer mutex and the exclusive
  reader gate, then frames the bootstrap page, the data pages, and the table's
  catalog pages under one TxID with a single commit mark (see
  `internal/wal/CRASH_RECOVERY_MATRIX.md`, invariant 6).
- **Read-only mode & read-only transactions.** Opening with `mode=ro` acquires
  a shared OS file lock (`LOCK_SH`), disables background checkpoints, and replays
  any uncheckpointed WAL frames and post-recovery slot cleanup into an in-memory
  overlay (`readOnlyOverlayIO`) with zero disk writes (zero-filling sparse
  unwritten gap pages below `maxPage` and reconciling `FreeListHead` in memory).
  Read-only handles/sessions and read-only transactions (`TxOptions{ReadOnly: true}`
  / `BeginReadOnlyTx`, which hold the shared reader gate rather than `writerMu`)
  reject DML, DDL, and mutating admin statements with `ErrReadOnly`, and
  API-opened read-only transactions also reject admin `commit`/`rollback`.

## Storage & on-disk format

- Page size 8192; all I/O is whole pages at `offset = int64(pageID) * PageSize`.
- **Page 0** (`internal/storage/header0.go`, 64 B, little-endian): magic 0–15
  (`"GHALA_DB_FORMAT_"`), version 16–17 (`storage.FileVersion`, currently 14),
  pageSize 18–19, CRC32-IEEE 20–23 (zeroed in calc), `TotalPageCount` 24–27,
  `CheckpointLSN` 28–35 (`uint64`), `NextUserPageID` 36–39, `FreeListHead` 40–43,
  reserved 44–63.
- **Reserved pages 0–6** (`storage.ReservedPageCount = 7`): Page 0 header, page 1
  reserved/unused, then the five `sys_*` catalog pages at 2–6. User allocation
  starts at `storage.FirstUserPageID` (7); page allocation reuses reclaimed pages
  from a persistent freelist (`PageTypeFree`, chained from `Header0.FreeListHead`)
  before advancing the monotonic `NextUserPageID` watermark. Rolled-back DDL
  pages and superseded overflow pages go to the engine's orphan registry and
  are swept onto the freelist at checkpoint, and heap pages reuse freed slot
  space.
- **Alpha row format (`0x03` inline / `0x04` overflow; resets to v1 before `1.0`)** — see `internal/encoding/ROW_FORMAT.md`.
- **WAL frames** (`WALFrameHeaderSize = 32` B, little-endian): `uint64` LSN
  (0–7), `uint32` `TxID` (8–11), `uint32` `PageID` (12–15, `0xFFFFFFFF` for
  markers), `uint16` type (16–17: 1 PageWrite / 2 CommitMark / 3 AbortMark),
  `uint16` payload length (18–19), `uint32` CRC32-IEEE (20–23), `uint64`
  reserved (24–31). Every frame carries the real `TxID`; recovery stops at the
  first corrupt frame and truncates.
- Little-endian everywhere on disk; the only big-endian encodings are
  memcomparable B+Tree keys (`internal/index/keyencoding.go`) and the trailing
  `rowID` suffix of full-text trigram index keys (`internal/table/textindex.go`).
- **Index trees are durable and crash-consistent.** Index pages live only in
  memory (the `index.Tree`), not in the buffer pool. They reach the base file
  two ways: the checkpoint writes every tree page (`engineDirtySource` reports
  them and serves their images), and the commit path frames the pages a DML
  apply dirtied (`frameApplied` → `frameIndexPages`, stamping the frame LSN) so
  replay rebuilds the tree alongside the heap. `create index` frames the freshly
  built tree before its commit mark. Without both, a crash either lost the tree
  or left it stale relative to the replayed heap.
- **Full-text (trigram) index keys** are `[columnOrdinal:1][trigram:3][rowID:8]`
  (`internal/table/textindex.go`), with `rowID` encoded in big-endian byte order
  so each trigram's posting list streams in ascending `RowID` order for
  monotonic B+Tree leapfrog seeks. The ordinal scopes a trigram to its column, so
  a `col ~ "needle"` query on one column of a multi-column text index never
  matches a sibling column's trigrams; the RowID makes each entry unique and
  surgically deletable. `create text index <n> on <t> { c1, c2, … }` indexes every
  listed text column; the planner resolves `~` on any of them.
- **Cross-column search** — `text.search "needle"` (`internal/exec/text_search.go`)
  matches a row when any text column contains the needle. The planner uses a
  full-text index only when it covers *every* text column of the relation (a
  partial index would miss the uncovered columns); otherwise the operator scans.
  The operator unions the per-column candidate sets and re-verifies. Only
  `varchar` columns decode to a Go `string`, so the evaluator identifies text
  columns by value type — no schema plumbing. A hand-written `c1 ~ n or c2 ~ n`
  disjunction over the same needle collapses into the same operator (restricted
  to the disjunction's columns) when a text index covers them.
- Bump `storage.FileVersion` whenever the row/catalog layout changes or the base
  type set grows, so an incompatible file is refused at open.

## Query execution fast paths

- **`HashAntiJoinOperator` & empty-build `IndexGroupCount`.** A `LEFT JOIN`
  followed by a filter over a proven non-null inner `R.<col> == null` check
  rewrites in `internal/exec/planner.go` to `HashAntiJoinOperator`
  (`internal/exec/hash_anti_join.go`). When paired with `group {<indexed_col>} (aggregate {n = count})`
  over a qualifying outer `TableScanOperator` index, `IndexGroupCountOperator`
  (`internal/exec/index_group_count.go`) wraps `HashAntiJoinOperator` (`AntiJoin`)
  and runs `AntiJoin.initBuild` first: if the matchable build side `R` is empty
  and no workspace overlay is active, it scans `tree.CountByKey` over the B+Tree
  without reading the outer heap; otherwise it falls back to streaming
  `HashAggregateOperator` over `AntiJoin` (reusing the prepared build hash
  table).
- **Batch-aware single-key `HashAggregateOperator`.** Grouped aggregates over
  one bare pathless column key whose assignments are restricted to `count`,
  `sum`, `min`, `max`, and `average` over bare columns run on flat unboxed
  accumulators with typed `string`/`int64` group maps (`internal/exec/aggregate_fast.go`),
  consuming whole-page row batches via `BatchesPage`/`NextBatch` and
  transparently migrating accumulated state to the generic `appendGroupKey` map
  whenever heterogeneous or non-`string`/`int64` keys arrive.

## Boundaries (enforced by depguard in `.golangci.yml`)

- `frontend-storage-free` — nothing under `internal/prql/**` imports a storage package.
- `backend-seam` — no backend package imports `prql/ast|lexer|parser|sema|ir`
  (only the `prql` facade).

## Do not reintroduce (removed)

- A SQL parser / `sql` package — the language is PRQL.
- The `internal/txn` state machine or a per-connection `TransactionLog`.
- The deferred index queue — superseded by the workspace + index overlay.
- A catalog `unsafe` string arena.
