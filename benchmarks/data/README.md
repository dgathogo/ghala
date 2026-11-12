# Benchmark results

Checked-in results from `benchmarks/e2e`, one file per machine. They are the
comparison point for "are we faster or slower than last time" as performance work
lands.

## Machine-specificity

The numbers are only comparable **between runs on the same machine**. The filename
is the machine (`<goos>-<goarch>-<cpu>`), and the `meta` block records the Go
version and the run configuration. Re-running on a different machine writes a
different file; do not compare across files.

## Format

JSON. `meta` describes the run; `cases` is one entry per case per engine.

```json
{
  "meta": {
    "timestamp": "2026-11-11T00:00:00Z",
    "go_version": "go1.27.3",
    "goos": "darwin",
    "goarch": "arm64",
    "machine": "darwin-arm64-apple-m4",
    "stations": 10000,
    "iters": 100,
    "warmup": 10,
    "concurrency": 1,
    "durability": "process-crash",
    "sqlite_sync": "NORMAL"
  },
  "cases": [
    {
      "name": "pk_point",
      "kind": "lookup",
      "engine": "sqlite",
      "p50_ms": 0.006,
      "p95_ms": 0.02,
      "p99_ms": 0.05,
      "mean_ms": 0.008,
      "allocs_per_op": 5,
      "bytes_per_op": 200
    }
  ]
}
```

`kind` is one of `lookup`, `scan`, or `aggregate`. A case that errored carries an
`error` field instead of timings.

## Regenerating

```bash
cd benchmarks/e2e
go run . -n 10000 -iters 100 -warmup 10 -verify
```

That writes `benchmarks/data/<machine>.json`. Keep the configuration fixed between
runs, or the comparison is meaningless — the `meta` block records what was used.

## Comparing

Diff the file against the previous commit, or read the ratio columns the harness
prints. The harness reports the ZenithDB/SQLite ratio for p50 and p99 directly, so
a single run is self-contained.
