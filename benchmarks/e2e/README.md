# End-to-end benchmark suite

`benchmarks/e2e` measures whole queries through `database/sql` against both
ZenithDB and SQLite, so it captures planning, scanning, decoding, and projection
together — the full path a caller pays for. The micro-benchmarks under
`internal/*` measure individual layers; this suite is the end-to-end gate.

It is a **separate Go module** because it depends on `modernc.org/sqlite`, which
must not enter the engine's dependency graph. The root `go test ./...` does not
see it.

## Running

```bash
cd benchmarks/e2e
go run . -n 10000                 # both engines, writes benchmarks/data/<machine>.json
go run . -engine zenith -n 70000  # one engine, the full catalog
go run . -verify                  # differential-check every query against SQLite
go run . -explain                 # print each read case's plan
go run . -out -                   # print only, write no file
```

### Flags

| Flag | Default | Meaning |
|:---|:---|:---|
| `-n` | `10000` | stations to load |
| `-engine` | `both` | `both`, `sqlite`, or `zenith` |
| `-iters` | `200` | measured iterations per case |
| `-warmup` | `20` | warmup iterations per case |
| `-concurrency` | `1` | concurrent workers per case |
| `-durability` | `process-crash` | ZenithDB commit durability: `process-crash`, `os-crash`, `power-loss` |
| `-sqlite-sync` | `NORMAL` | SQLite `synchronous` pragma: `NORMAL` or `FULL` |
| `-verify` | `false` | differential-check each case's result against SQLite |
| `-explain` | `false` | print each read case's plan before measuring |
| `-cpuprofile` | `""` | write a CPU profile of the measurement loop to this file |
| `-memprofile` | `""` | write a heap profile after the measurement loop to this file |
| `-out` | `../data/<machine>.json` | results file; `-` prints only |

`-durability` and `-sqlite-sync` exist so the two engines can be compared at the
same guarantee. The defaults are the fastest mode of each: ZenithDB
`process-crash` (WAL written, not fsynced) and SQLite `NORMAL` in WAL mode.

### Plans and profiling

`-explain` prints each read case's plan: on ZenithDB it runs `explain analyze`,
which executes the pipeline and reports per-operator actual rows and wall time
(`rows=`, `time=` inclusive, `self=` exclusive); on SQLite it runs
`EXPLAIN QUERY PLAN`. It is the fastest way to see *where* a case spends its
time, and it runs before the measurement loop so one invocation gives both.

`-cpuprofile` and `-memprofile` profile the measurement loop itself, so the
hotspots are the ones the suite actually exercises. Read them with
`go tool pprof -top <file>`; the read path is allocation-bound, so
`-memprofile` (and `-alloc_space`) is usually the more informative of the two.

## The workload

Cases are grouped by the shape of the work they exercise.

**Lookups & writes — the primary gate.** Point lookups, small range scans,
single-row writes, and commit. `prepared_repeat` executes one prepared statement
across iterations, the shape a real caller uses (prepare once, bind many).

**Scans & projections — the allocation target.** Full and projected scans, and a
selective filter. These are where per-row allocation dominates.

**Aggregates & joins.** Group-by, count-distinct, and the join shapes, measured
so the work on the other two groups does not regress them. `hash_join` is the
probe-heavy equi-join; `join_left` and `join_compound` add the NULL-extension and
residual paths (both route through the index nested-loop join on the
`station_tags` primary key); and `join_multi_column`, `join_range`, and
`join_cross` cover the multi-column-key, range, and `true`-condition shapes,
which fall back to the hash or nested-loop join.

## Differential correctness

`-verify` runs each case's `verify` query on both engines and compares a
canonical (sorted) rendering of the rows. It exits non-zero on any mismatch. The
`verify` queries add an explicit order where the `run` query uses a bare
`LIMIT`/`take`: an unordered limit is non-deterministic, so the two engines would
return different subsets of the same size. The `run` queries stay unordered
because that is the realistic shape.

## Results

Results are written to `benchmarks/data/` as JSON (see
[`../data/README.md`](../data/README.md)). They are **machine-specific**: a
comparison is only meaningful between runs on the same machine.

## Caveats

- **`update_one` / `delete_one`** run inside a transaction that is rolled back, so
  the measured cost is begin + statement + rollback, not commit. This isolates the
  mutation path; `commit_latency` measures the commit.
- **`batch_insert`** inserts 1,000 rows in one transaction and clears
  `bench_scratch` before every iteration (untimed), so the table does not grow
  across iterations. `insert_one` and `commit_latency` clear once, before the loop.
- **`hash_join`** joins 50 stations against `station_tags`; the `run` query takes
  an unordered 50, the `verify` query orders them.
- **Join cases** (`hash_join`, `join_left`, `join_compound`, `join_multi_column`,
  `join_range`, `join_cross`) bound the outer side with an unordered
  `LIMIT`/`take` in the `run` query and an ordered one in the `verify` query, so
  the differential check compares the same rows. `join_left`'s residual matches
  only some outer rows, so its count is the outer size — it exercises the
  NULL-extension path.
- The suite loads `stations`, `station_tags`, `station_languages`, and a bounded
  `history` (5,000 rows) so the unique-index point lookup has content.
