# ZenithDB

ZenithDB is a lightweight, zero-dependency, local-first SQL database engine written in pure Go (`CGO_ENABLED=0`). It provides an embedded relational storage engine through Go’s standard `database/sql/driver` interface, featuring a 8KB slotted-page architecture, Write-Ahead Logging (WAL) for ACID guarantees, and lock-free page directory reads with Epoch-based memory reclamation.

---

## Key Features

* **Pure Go Execution:** Operates strictly using the standard library with `CGO_ENABLED=0`.
* **Slotted-Page Architecture:** 8KB fixed-size disk pages with self-contained row offsets, single-hop row forwarding, and memory-arena-backed catalog metadata.
* **ACID & Crash-Resilient:** Append-only Write-Ahead Logging (WAL) with CRC32-IEEE checksums and two-pass crash recovery (Analysis + Redo).
* **Concurrent Readers:** Lock-free Page Directory reads (`atomic.Pointer`) paired with CoW updates and Epoch-based memory reclamation.
* **Rich Data Types:** Full support for standard primitives (`INT`, `TEXT`, `TIMESTAMP`, `DECIMAL`), binary `JSONB`, non-indexing `NULL`s, and flattened user-defined composite types (`CREATE TYPE`).
* **Deferred Secondary Indexes:** Asynchronous B+Tree index operations backed by local session queues and WAL-logged change frames.
* **Local Telemetry & Observability:** Zero outbound network calls; exposes structured engine metrics via `log/slog` or an in-memory `TelemetrySnapshot`.

---

## Quick Start

### Installation

```bash
go get github.com/dgathogo/zenithdb

```

### Usage Example

ZenithDB plugs directly into Go’s standard `database/sql` package:

```go
package main

import (
	"database/sql"
	"fmt"
	"log"

	_ "github.com/zenithdb/zenithdb"
)

type Address struct {
	Street string `zenithdb:"street"`
	Zip    int64  `zenithdb:"zip"`
}

type User struct {
	ID       int64   `zenithdb:"id"`
	Name     string  `zenithdb:"name"`
	Location Address `zenithdb:"location"`
}

func main() {
	// Open or create a ZenithDB database file
	db, err := sql.Open("zenithdb", "./data.zdb")
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	// 1. Create a composite type and a table
	_, err = db.Exec(`
		CREATE TYPE address (street TEXT, zip INT);
		CREATE TABLE users (id INT, name VARCHAR, location address);
	`)
	if err != nil {
		log.Fatalf("DDL execution failed: %v", err)
	}

	// 2. Insert records using positional parameters
	_, err = db.Exec(
		`INSERT INTO users (id, name, location) VALUES ($1, $2, $3)`,
		1, "Jane Doe", Address{Street: "123 Main St", Zip: 95110},
	)
	if err != nil {
		log.Fatalf("insert failed: %v", err)
	}

	// 3. Query flattened fields using dot notation
	rows, err := db.Query(`SELECT id, name, location.street, location.zip FROM users WHERE location.zip = $1`, 95110)
	if err != nil {
		log.Fatalf("query failed: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Name, &u.Location.Street, &u.Location.Zip); err != nil {
			log.Fatalf("scan failed: %v", err)
		}
		fmt.Printf("User: %d | Name: %s | Street: %s | Zip: %d\n", u.ID, u.Name, u.Location.Street, u.Location.Zip)
	}
}

```


## Type System & SQL Surface

### Supported Data Types

| Type | On-Disk Format | Details |
| --- | --- | --- |
| `INT` / `BIGINT` | Int64 (8 bytes) | Signed 64-bit integer (Little-Endian). |
| `DOUBLE` | Float64 (8 bytes) | IEEE 754 in heap; Memcomparable Big-Endian in B+Tree keys. |
| `VARCHAR` / `TEXT` | `uint16` len + UTF-8 | Variable length payload. Length 0 is distinct from `NULL`. |
| `TIMESTAMP WITH TZ` | Int64 nanos + Int16 offset | UTC nanoseconds + minute zone offset (-1439 to 1439). |
| `DECIMAL` | Int64 value + Int8 scale | Scaled precise decimal representation (*Value* x 10^-*Scale*). |
| `JSON` / `JSONB` | Binary JSONB | Structured, deduplicated binary tree format (PostgreSQL-compatible). |
| `Composite Types` | Flattened Fields | Defined via `CREATE TYPE`; flattened into contiguous heap offsets. |
| `ENUM` | Enum ID (INT) | Predefined type constants stored in the system catalog, accessible via `CREATE TYPE` or direct enum references. |

### Supported Syntax

```sql
-- DDL
CREATE TYPE address (street TEXT, zip INT);
CREATE TABLE users (id INT, name VARCHAR, location address);
CREATE INDEX idx_user_zip ON users(location.zip);
ALTER TABLE users ADD COLUMN age INT;

-- DML & Queries
INSERT INTO users (id, name, location) VALUES ($1, $2, $3);
UPDATE users SET name = $1 WHERE id = $2;
SELECT id, location.street FROM users WHERE location.zip = $1 ORDER BY id LIMIT 10;

-- Maintenance
PRAGMA checkpoint;
FLUSH INDEXES;

```

---

## Observability & Diagnostics

ZenithDB includes zero-dependency local telemetry. No external requests or background reporting routines are ever executed.

### Collecting Engine Snapshots

```go
snapshot := db.Driver().(*zenithdb.Driver).Snapshot()
fmt.Printf("Pages Read: %d | Active Transactions: %d\n", 
    snapshot.PagesReadTotal, 
    snapshot.TransactionsActive,
)

```

### Logging Integration

Configure structured logging using Go’s standard `log/slog` package:

```go
import "log/slog"

cfg := zenithdb.Config{
    Logger: slog.Default(),
}

```

*Note: For minimal production binary builds, compile with `-tags notelem` to completely strip telemetry instrumentation.*

---

## Errors & Sentinel Types

ZenithDB exports standard sentinel errors for exact `errors.Is()` comparisons:

* `zenithdb.ErrConstraintViolation`: Primary key or unique index constraint collision.
* `zenithdb.ErrRowTooLarge`: Binary payload size exceeds the 8100-byte page boundary limit.
* `zenithdb.ErrTableNotFound`: Attempted to query or modify an undefined table.
* `zenithdb.ErrColumnNotFound`: Reference to an unknown column or invalid struct field.
* `zenithdb.ErrTypeMismatch`: Incompatible data type passed during evaluation or assignment.
* `zenithdb.ErrTxClosed`: Executing operations on a transaction that has already committed or rolled back.

---

## License

Licensed under Apache 2.0. See `LICENSE` for details.
