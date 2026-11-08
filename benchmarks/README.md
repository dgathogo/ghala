# Benchmark baseline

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
