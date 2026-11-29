# Benchmarks

ZenithDB's performance measurement lives here.

| Path | What it is |
|:---|:---|
| [`e2e/`](e2e/README.md) | End-to-end suite: whole queries, writes, joins, windows, FTS, JSONB, concurrency, and storage lifecycle through `database/sql` against ZenithDB and SQLite. A separate Go module. |
| [`data/`](data/README.md) | Checked-in results from `e2e/`, one file per machine. |
| [`MICRO.md`](MICRO.md) | Inventory and attribution guide for the `internal/*` micro-benchmarks. |
| `baseline.txt` | Committed `go test -bench` baseline for the micro-benchmarks. |

## Micro-benchmarks

`baseline.txt` is a committed `go test -bench` result set used by
`scripts/bench.sh` to detect performance regressions locally.

**It is machine-specific.** The numbers were produced on the machine recorded in
the file's header (`goos` / `goarch` / `cpu`), so a comparison is only
meaningful on that same machine. This is why the gate is local-only and never
runs in CI — CI runs a smoke check instead (`-benchtime=1x`, verifying every
benchmark compiles and runs).

Regenerate it, on the machine you benchmark on, with:

```bash
./scripts/bench.sh --update
```

For parallel contention scaling in `internal/buffer`:

```bash
./scripts/bench.sh --cpu 1,2,4,8 -p ./internal/buffer/
```

## End-to-end suite

`e2e/` measures the full query and transaction path — planning, scanning,
decoding, joins, mutations, recovery, and concurrency — and
differential-checks dual-engine cases against SQLite. It is the product-level
gate; the micro-benchmarks are the layer-level attribution tool. See
[`e2e/README.md`](e2e/README.md) for usage and [`compare.go`](e2e/compare.go)
for saved JSON baseline comparison (`-compare` / `-with`).
