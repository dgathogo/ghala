# Developing, Benchmarking & Releasing Ghala

> See [`../README.md`](../README.md) for project status, [`ARCHITECTURE.md`](ARCHITECTURE.md) for package structure, and [`ROADMAP.md`](ROADMAP.md) for milestones.

## Local Test & Lint Gate

Requires **Go 1.27+** and **`golangci-lint` v2.15.0** (matching CI workflows in [`.github/workflows/`](../.github/workflows/)).

```bash
# Pure-Go build (no CGo)
CGO_ENABLED=0 go build ./...

# Unit + DST + integration tests with the race detector and coverage
go test -race -coverpkg=./... -coverprofile=coverage.out -covermode=atomic ./...

# Replay committed fuzz corpora (executed on every CI run)
go test -run='^Fuzz' ./...

# Smoke-test package benchmarks (compile + run once)
go test -run='^$' -bench=. -benchtime=1x ./...

# Explore fuzz targets continuously (30s per target by default)
./scripts/fuzz.sh 60s

# Lint
golangci-lint run --timeout=5m
```

CI enforces a minimum **75%** statement coverage threshold and replays all committed fuzz corpora on every push and pull request.

---

## End-to-End Benchmarks & Profiling

End-to-end workloads and the differential SQLite correctness oracle live in [`benchmarks/e2e`](../benchmarks/e2e/README.md) as a separate Go module (keeping `modernc.org/sqlite` completely out of the root `go.mod`).

```bash
# Primary native *ghala.DB workload suite
cd benchmarks/e2e && go run . -suite native -n 5000 -iters 200

# 12-case external SQLite/FTS5 comparison anchor
cd benchmarks/e2e && go run . -suite anchor -n 5000 -iters 200

# Full 64-case differential end-to-end smoke check against SQLite
cd benchmarks/e2e && go run . -n 1000 -iters 3 -warmup 1 -verify -explain -out -

# Package CPU/memory profiling and interactive comparison dashboard
./scripts/profile.sh vfs
./scripts/profile.sh --all --out perf --suffix latest --no-open
go run scripts/dashboard.go perf/run/base perf/run/new
```

When comparing runs:
- Hold `GOMAXPROCS` fixed on an idle machine.
- Use `for b.Loop()` with `b.ReportAllocs()` when writing Go benchmarks.
- `./scripts/profile.sh --count N` raises sample counts; `--trace` captures an execution trace.

---

## Releases

Releases follow semantic versioning (`v1.0.0-rc.2`, `v1.x.y`). Pushing a version tag triggers [`.github/workflows/release.yml`](../.github/workflows/release.yml), which runs lint, `-race` coverage, fuzz replay, `proxy.golang.org` verification, and [`.goreleaser.yaml`](../.goreleaser.yaml) to:

- Cross-compile pure-Go (`CGO_ENABLED=0`) `cmd/ghala` binaries for `darwin`, `linux`, and `windows` (`amd64`/`arm64`, excluding `windows/arm64`) with `-X main.version={{.Tag}}` and `checksums.txt`.
- Create the GitHub Release (tags containing `-`, such as release candidates, are marked as prereleases).
- Publish the Homebrew cask to `dgathogo/homebrew-tap` (`Casks/ghala.rb`) on stable releases (`skip_upload: auto` skips prereleases). Requires the `HOMEBREW_TAP_GITHUB_TOKEN` repository secret with write access to `dgathogo/homebrew-tap`.

Validate the GoReleaser configuration and snapshot artifacts locally before tagging:

```bash
goreleaser check
goreleaser release --snapshot --clean
```
