# Benchmarks

Ghala's product-level performance measurement and differential SQLite oracle live in [`e2e/`](e2e/README.md) as a separate Go module (keeping `modernc.org/sqlite` out of the engine's zero-dependency `go.mod`).

See [`e2e/README.md`](e2e/README.md) for usage and [`compare.go`](e2e/compare.go) for saved JSON report comparison (`-compare` / `-with`).
