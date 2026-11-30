# End-to-end benchmark suite

`benchmarks/e2e` measures whole queries, writes, analytics, and operational
lifecycle operations through `database/sql` against both ZenithDB and SQLite. It
is a separate Go module because it depends on `modernc.org/sqlite`, which must
not enter the engine's dependency graph.

## Running

```bash
cd benchmarks/e2e
go run . -n 10000                       # both engines, writes benchmarks/data/<machine>.json
go run . -engine zenith -n 70000        # ZenithDB only, larger catalog
go run . -verify                        # differential-check dual-engine cases against SQLite
go run . -explain                       # print each read case's plan before measuring
go run . -filter window                 # run only matching cases (name or kind substring)
go run . -compare old.json -with new.json  # compare two saved JSON reports offline
go run . -out -                         # print only, write no JSON file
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
| `-verify` | `false` | differential-check dual-engine cases against SQLite |
| `-explain` | `false` | print each read case's plan before measuring |
| `-filter` | `""` | run only cases whose name or kind contains this substring (case-insensitive) |
| `-compare` | `""` | compare current run against this saved baseline JSON report |
| `-with` | `""` | second JSON report to compare against `-compare` without running benchmarks |
| `-cpuprofile` | `""` | write a CPU profile of the measurement loop to this file |
| `-memprofile` | `""` | write a heap profile after the measurement loop to this file |
| `-out` | `../data/<machine>.json` | results file; `-` prints only |

`-durability` and `-sqlite-sync` compare both engines at equivalent persistence
guarantees; defaults select `process-crash` on ZenithDB and `NORMAL` (WAL mode)
on SQLite.

`-explain` runs `explain analyze` on ZenithDB and `EXPLAIN QUERY PLAN` on SQLite.
`-cpuprofile` and `-memprofile` profile the measurement loop (inspect with
`go tool pprof -top <file>`). `-compare <old.json>` (optionally paired with
`-with <new.json>`) reports latency and allocation deltas between saved JSON
reports.

## Workload categories

1. **Lookups & writes (`lookup`):** `pk_point`, `pk_point_miss`, `unique_point`, `prepared_repeat`, `index_range`, `insert_one`, `update_one`, `delete_one`, `update_multi_row`, `delete_multi_row`, `batch_insert`, `bulk_insert_stmt`, `commit_latency`, `update_commit`, `update_overflow_grow`, `delete_commit`, `upsert_conflict_update`, `upsert_no_conflict`, `fk_delete_cascade`, `savepoint_rollback`.
2. **Scans & projections (`scan`):** `scan_small`, `scan_wide`, `scan_projected`, `filter_selective`, `filter_in_list`, `prefix_starts_with`, `offset_paginate`, `sort_top_n`, `sort_full`, `filter_text_contains`, `case_derive`.
3. **Aggregates & joins (`aggregate`):** `facet_tags`, `distinct_country`, `group_high_card`, `count_star`, `count_distinct_pk`, `agg_multi`, `agg_composite_expr`, `window_rank_top_per_group`, `window_rolling`, `window_lag_diff`, `cte_join`, `set_append`, `set_remove`, `set_intersect`, `hash_join`, `join_left`, `join_right`, `join_full`, `join_compound`, `join_multi_column`, `join_range`, `join_range_indexed`, `join_filtered_outer`, `join_multiway`, `join_cross`, `join_driving_leaf_flip`.
4. **Features & lifecycle (`feature`):** `fts_text_search` *(ZenithDB only)*, `fts_indexed_search` *(ZenithDB only)*, `docs_text_small_and_large`, `jsonb_extract_and_filter`, `rich_types_scan` *(ZenithDB only)*, `overflow_pool_evict`, `mixed_rw_concurrent`, `cold_query_cache_miss` *(ZenithDB only)*, `checkpoint_dirty` *(ZenithDB only)*, `backup_snapshot` *(ZenithDB only)*, `recovery_reopen` *(ZenithDB only)*.

Dual-engine comparisons run against pure-Go `modernc.org/sqlite` rather than CGo `libsqlite3`.

## Verification and measurement

`-verify` differential-checks dual-engine cases against SQLite and exits
non-zero on any mismatch. Setup and reset phases (`reset`, `resetEach`,
`resetEvery`) run outside both the latency timer and `runtime.ReadMemStats`
allocation accounting.
