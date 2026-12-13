<p align="left">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-light.svg">
    <img alt="Ghala" src="docs/assets/logo-light.svg" height="56">
  </picture>
</p>

[![Go Reference](https://pkg.go.dev/badge/ghala.dev.svg)](https://pkg.go.dev/ghala.dev)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

Ghala is a zero-dependency, embedded relational and full-text database engine written in pure Go (`CGO_ENABLED=0`). It uses **PRQL (Pipelined Relational Query Language)** with declarative DDL/DML extensions, provides both a native Go API (`*ghala.DB` with zero-alloc `ScanStruct`) and a standard `database/sql` driver, and stores data on an 8 KiB B+Tree + MVCC WAL engine (Format v1) with optional AES-256-GCM encryption at rest.

> **Status: `v1.0.0-rc.2` (Release Candidate).** Format v1 and the public Go API are in pre-freeze validation ahead of the `v1.0.0` freeze.

> **AI Development Notice:** Ghala has been developed using generative AI tooling alongside deterministic simulation tests (`simvfs`), continuous fuzzing, differential SQLite oracle checks, and `-race` verification.

---

## Key Features

* **Pure Go Execution:** Built strictly on the Go 1.27+ standard library (`CGO_ENABLED=0`) with zero external dependencies.
* **Hardened Format v1 Storage:** 8 KiB B+Tree pages, 256 B ping-pong Page 0 superblock prefix with compatibility flags, Castagnoli CRC32C checksums, optional AES-256-GCM page encryption with online key-salt rotation (`VACUUM`), Row Format v1 with `O(1)` column projection, and per-column TOAST overflow chains.
* **MVCC WAL & ACID Durability:** Snapshot readers run concurrently alongside a serialized writer with configurable commit durability (`process-crash`, `os-crash`, `power-loss`), savepoints, incremental checkpointing, online `Backup`, and `Dump`/`Restore`.
* **PRQL Query & Schema Surface:** Linear pipelines (`from` → `filter` → `derive` → `select` → `take`), nested struct types, typed enums, foreign keys, `CHECK` constraints, secondary/covering (`INCLUDE`)/expression indexes, persisted views, JSONB (`json.get`), and CSV bulk ingestion.
* **Native Full-Text & Trigram Search:** Pure-Go BM25F `words` (`search`) and `trigram` (`~`) indexes with Block-Max WAND Top-K pushdown.
* **Native Struct Scanning, CLI & Local Telemetry:** Zero-alloc `ScanStruct`, `cmd/ghala` batch CLI + interactive REPL, offline `VerifyFile`, and `information_schema.telemetry` with zero outbound network calls.

---

## Quick Start

### Requirements & Install

* **Go 1.27+** with **`CGO_ENABLED=0`**

```bash
go get ghala.dev
```

For the terminal CLI/REPL, use **Homebrew** (macOS/Linux, starting at `v1.0.0`):

```bash
brew install dgathogo/tap/ghala
```

Or download a prebuilt binary from [GitHub Releases](https://github.com/dgathogo/ghala/releases), or install from source:

```bash
CGO_ENABLED=0 go install ghala.dev/cmd/ghala@latest
```

### Go Example (`*ghala.DB` + `ScanStruct`)

```go
package main

import (
	"context"
	"fmt"
	"log"

	"ghala.dev"
)

type Address struct {
	Street string `ghala:"street"`
	Zip    int64  `ghala:"zip"`
}

type User struct {
	ID       int64   `ghala:"id"`
	Name     string  `ghala:"name"`
	Location Address `ghala:"location"`
}

func main() {
	ctx := context.Background()

	// Use ghala.OpenSQL("./data.ghala") for *sql.DB, or ":memory:" for in-memory.
	db, err := ghala.Open("./data.ghala")
	if err != nil {
		log.Fatalf("open: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(ctx, `
		create enum UserRole { admin = 0, member = 1, guest = 2 }
		create type Address = { street = text, zip = int }
		create table users {
			id = int primary_key,
			name = text not_null,
			role = UserRole,
			location = Address
		}
		insert users [
			{ id = $1, name = "Jane Doe", role = UserRole.admin, location = { street = "123 Main St", zip = 95110 } }
		]
	`, 1)
	if err != nil {
		log.Fatalf("exec: %v", err)
	}

	rows, err := db.Query(ctx, `
		from users
		filter location.zip == $1
		select { id, name, location.street, location.zip }
		take 10
	`, 95110)
	if err != nil {
		log.Fatalf("query: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var u User
		if err := rows.ScanStruct(&u); err != nil {
			log.Fatalf("scan: %v", err)
		}
		fmt.Printf("User %d: %s (%s, %d)\n", u.ID, u.Name, u.Location.Street, u.Location.Zip)
	}
	if err := rows.Err(); err != nil {
		log.Fatalf("rows: %v", err)
	}
}
```

### CLI & REPL

```bash
ghala exec --db ./data.ghala 'create table notes { id = int primary_key, body = text }; insert notes [{ id = 1, body = "hello" }];'
ghala query --db ./data.ghala --read-only --format jsonl 'from notes | sort id'
ghala verify --db ./data.ghala
ghala repl --db ./data.ghala
```

---

## Documentation

| Document | Covers |
|:---|:---|
| [`docs/PRQL_GUIDE.md`](docs/PRQL_GUIDE.md) | PRQL pipelines, extended DDL/DML, `information_schema`, `EXPLAIN`, type & comparison rules |
| [`docs/OPERATIONS.md`](docs/OPERATIONS.md) | DSN & `ghala.Option` configuration, durability modes, locks, limits, CLI/REPL, sentinel errors |
| [`docs/DEVELOPMENT.md`](docs/DEVELOPMENT.md) | Building, tests/coverage, fuzzing, `benchmarks/e2e` suites, profiling, releases |
| [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) | Engine layering, MVCC concurrency model, storage invariants |
| [`docs/FORMAT_V1.md`](docs/FORMAT_V1.md) | Hardened Format v1 Page 0, WAL, Row v1, TOAST, B+Tree, and FTS binary layouts |
| [`docs/PRQL_GRAMMAR.md`](docs/PRQL_GRAMMAR.md) | Formal lexical/syntactic grammar and DDL limits |
| [`docs/ROADMAP.md`](docs/ROADMAP.md) | Milestone tracker (`v0.5.0`–`v1.0.0`) and stabilization scope |

---

## Contributing

Ghala is **not accepting external contributions as of now**. The project is developed using generative AI tooling and maintained in-house through the `v1.0` freeze.

Bug reports, reproducible test cases, and feedback are welcome via GitHub issues — please open an issue rather than sending a pull request.

---

## Security

Please report security vulnerabilities privately via [GitHub Private Vulnerability Reporting](https://github.com/dgathogo/ghala/security/advisories/new) instead of opening a public issue. See [`SECURITY.md`](SECURITY.md) for scope and supported versions.

---

## License

Licensed under the Apache License 2.0. See [`LICENSE`](LICENSE) for details.
