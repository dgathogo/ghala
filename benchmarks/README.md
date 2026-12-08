# Benchmarks

Ghala's product-level performance measurement lives here.

| Path | What it is |
|:---|:---|
| [`e2e/`](e2e/README.md) | End-to-end suite: whole queries, writes, joins, windows, FTS, JSONB, concurrency, and storage lifecycle through `database/sql` against Ghala and SQLite. A separate Go module. |
| [`data/`](data/README.md) | Checked-in results from `e2e/`, one file per machine. |

## End-to-end suite

`e2e/` measures the full query and transaction path — planning, scanning,
decoding, joins, mutations, recovery, and concurrency — and
differential-checks dual-engine cases against SQLite. See
[`e2e/README.md`](e2e/README.md) for usage and [`compare.go`](e2e/compare.go)
for saved JSON baseline comparison (`-compare` / `-with`).
