# Benchmarks

ZenithDB's performance measurement lives here.

| Path | What it is |
|:---|:---|
| [`e2e/`](e2e/README.md) | End-to-end suite: whole queries through `database/sql` against ZenithDB and SQLite. A separate Go module. |
| [`data/`](data/README.md) | Checked-in results from `e2e/`, one file per machine. |
| [`MICRO.md`](MICRO.md) | Inventory and keep/cut analysis of the `internal/*` micro-benchmarks. |
| `baseline.txt` | Committed `go test -bench` baseline for the micro-benchmarks. |

## Micro-benchmarks

`baseline.txt` is a committed `go test -bench` result set used by
`scripts/bench.sh` to detect performance regressions locally.

**It is machine-specific.** The numbers were produced on the machine recorded in
the file's header (`goos` / `goarch` / `cpu`), so a comparison is only
meaningful on that same machine. This is why the gate is local-only and never
runs in CI — CI runs the correctness smoke test instead (does every benchmark
still compile and run).

Regenerate it, on the machine you benchmark on, with:

```bash
./scripts/bench.sh --update
```

The default parameters are `-count=10 -benchtime=100ms`. Keep them in sync
between the baseline and the comparison run, or the comparison is meaningless.

## End-to-end suite

`e2e/` measures the whole query path — planning, scanning, decoding, and
projection together — and differential-checks every query against SQLite. It is
the product-level gate; the micro-benchmarks are the layer-level tool. See
[`e2e/README.md`](e2e/README.md) to run it and [`data/README.md`](data/README.md)
for the results format.
