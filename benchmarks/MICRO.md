# Micro-benchmarks

The `Benchmark*` functions under `internal/*` provide layer-level attribution (`encoding`, `page`, `buffer`, `index`, `wal`, `table`, `exec`, `prql/*`) and local regression/contention checks via [`scripts/bench.sh`](../scripts/bench.sh).

For end-to-end query, write, and concurrency measurements through `database/sql`, start with [`benchmarks/e2e`](e2e/README.md). Use micro-benchmarks to isolate which internal layer owns a cost inside an operator or commit path.

## Inventory

162 `Benchmark*` functions across 17 files in 16 packages:

| Package | Benches | Focus |
|:---|--:|:---|
| `internal/exec` | 37 | Operator scans, projections, batches (`bench_scan_test.go`), join strategies (`bench_join_test.go`) |
| `internal/encoding` | 19 | Row v2 offset-table encode/decode and primitive codecs |
| `internal/prql/parser` | 18 | PRQL statement and pipeline parsing |
| `internal/table` | 12 | Heap CRUD, projected/batch scans, transaction workspace and savepoint overlay |
| `internal/catalog` | 10 | Metadata lookups, enum mapping, column/leaf flattening, page serialization |
| `internal/index` | 10 | B+Tree page operations, descent, inserts, splits, range scans |
| `internal/wal` | 10 | CRC32 frame codec, WAL writer append/commit, streaming recovery analysis, checkpointer |
| `internal/engine` | 7 | Query cache hit/miss, session lifecycle, WAL recovery, checkpoint, bulk upsert |
| `internal/page` | 7 | Slotted-page layout operations |
| `internal/buffer` | 6 | Pool hit/miss/alloc/evict plus parallel contention (`BenchmarkPool_FetchHitParallel`, `BenchmarkPool_FetchMissParallel`) |
| `internal/prql/sema` | 6 | Semantic resolution |
| `internal/prql/lexer` | 5 | PRQL tokenization |
| `internal/jsonb` | 4 | JSONB encode, lookup, canonical rendering |
| `internal/stmt` | 4 | Statement-level DML inserts, updates, multi-statement upserts |
| `internal/typemap` | 4 | Parameter and value type conversion bridge |
| `internal/composite` | 3 | Composite flatten, assemble, map conversion |
