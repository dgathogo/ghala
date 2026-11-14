# Micro-benchmark inventory and keep/cut analysis

## What the micro-benchmarks are for

The `Benchmark*` functions under `internal/*` do two jobs:

- **Layer attribution** — which layer owns a cost. The hillclimb work used them to
  find that `encoding` owned ~45% of `exec`'s allocations, that the parser's token
  slice was 68% of its allocated bytes, and so on.
- **Regression guard** — a per-package baseline, compared with `scripts/bench.sh`.

## Where they sit now

The **end-to-end suite (`benchmarks/e2e`) is the primary tool.** It measures the
whole query path a caller pays for, differential-checks every query against
SQLite, and now carries the two things that make it self-sufficient for finding
hotspots:

- **`-explain`** runs `explain analyze` on each read case, which executes the
  pipeline and reports per-operator actual rows and wall time — so a slow case is
  attributed to an operator without leaving the suite.
- **`-cpuprofile` / `-memprofile`** profile the measurement loop itself, so the
  hotspots are the ones the suite actually exercises.

Start there. Reach for a micro-benchmark only when the question is *which layer*
inside an operator owns a cost — the e2e suite cannot answer that, and the
micro-benchmarks cannot tell you whether a user-visible query got faster. The
micro-benchmarks are the layer-level fallback, not the first stop.

## Inventory

172 `Benchmark*` functions across 25 files in 20 packages.

| Package | Benches | On the critical path? | Verdict |
|:---|--:|:---|:---|
| `internal/encoding` | 19 | yes — the row codec, the read-path floor | keep |
| `internal/prql/parser` | 18 | yes — every statement parses | keep |
| `internal/exec` | 27 | yes — the operators | keep |
| `internal/catalog` | 17 | lookups yes; load/save/DDL are one-shot | keep lookups; trim the rest |
| `internal/engine` | 13 | per-statement/commit yes; recovery/checkpoint one-shot | keep |
| `internal/index` | 10 | yes — B-tree lookups | keep |
| `internal/wal` | 10 | yes — the commit path | keep |
| `internal/table` | 9 | yes — heap and index | keep |
| `internal/page` | 7 | yes — the page format | keep |
| `internal/stmt` | 6 | yes — DML | keep |
| `internal/prql/sema` | 6 | yes — resolve | keep |
| `internal/storage` | 5 | yes — the header codec | keep |
| `internal/prql/lexer` | 5 | yes — tokenize | keep |
| `internal/typemap` | 4 | yes — the per-statement bridge | keep |
| `internal/jsonb` | 4 | yes — JSON columns | keep |
| `internal/buffer` | 4 | yes — the pool | keep |
| `internal/driver` | 3 | yes — the `database/sql` layer | keep |
| `internal/composite` | 3 | yes — composite types | keep |
| `internal/telemetry` | 1 | no — trivial | trim candidate |
| `internal/csvread` | 1 | no — one-shot bulk load | trim candidate |

## Verdict

**Keep them.** Almost every benchmark sits on the critical path (parse → plan →
index lookup → decode → project → return) or on the write path, and the suite is
cheap: CI runs it as a smoke (`-benchtime=1x`, compile-and-run only), and the
baseline comparison is local-only.

**Trim candidates** — the handful that measure a one-shot path rather than per-op
work, and so add baseline churn without guarding a regression we would act on:

- `internal/csvread` — `Read` is a one-shot bulk load; the boxing is acceptable.
- `internal/telemetry` — `Snapshot` is 1 alloc / 480 B.
- `internal/catalog` — the load/save/DDL benches; the hot lookups are already 0
  allocs and are the ones worth guarding.
- `internal/engine` — `Recovery` and `Checkpoint` are one-shot. Recovery is a
  startup-time path, so keep it if startup latency matters; `Checkpoint` is the
  weaker of the two.

Trimming is optional. The cost of keeping a one-shot bench is a line in the
baseline; the cost of cutting it is losing the guard. Nothing here is worth
removing urgently.

## What is *not* covered

Six internal packages define no benchmarks, deliberately: `prql/ast`, `prql/ir`,
`prql/token` (pure data), `prql` (facade — covered by `sema`), `informationschema`
(covered by `exec`), and the root package. The one real gap is the facade's
`CompileExpr`, which the DML path calls per statement for stored CHECK predicates —
logged as a caching change in the `stmt` pass, not a new micro-benchmark.
