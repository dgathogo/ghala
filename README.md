# ZenithDB

ZenithDB is a lightweight, zero-dependency, local-first embedded relational database engine written in pure Go (`CGO_ENABLED=0`). It uses **PRQL (Pipelined Relational Query Language)** with an extended bracket DDL/DML grammar, offering ergonomic linear query pipelines, native nested struct access, and first-class declarative types and enums. It provides an embedded engine through Go’s standard `database/sql/driver` interface as well as a direct programmatic Go query builder, backed by an 8KB slotted-page architecture, Write-Ahead Logging (WAL) for ACID durability, and lock-free page directory reads with Epoch-based memory reclamation.

---

## Key Features

* **Pure Go Execution:** Operates strictly using the standard library with `CGO_ENABLED=0`.
* **Slotted-Page Architecture:** 8KB fixed-size disk pages with self-contained row offsets, single-hop row forwarding, and memory-arena-backed catalog metadata.
* **ACID & Crash-Resilient:** Append-only Write-Ahead Logging (WAL) with CRC32-IEEE checksums and two-pass crash recovery (Analysis + Redo).
* **Concurrent Readers:** Lock-free Page Directory reads (`atomic.Pointer`) paired with CoW updates and Epoch-based memory reclamation.
* **PRQL Pipelined Query Engine:** Queries flow linearly (`from` → `filter` → `derive` → `select` → `take`), mapping 1:1 to Volcano execution iterators with zero query-shape inversion.
* **Extended Declarative DDL & DML:** Native bracket syntax for custom enums (`create enum [...]`), composite types (`create type [...]`), tables (`create table [...]`), and pipelined mutations (`insert`, `update`, `delete`).
* **Programmatic Go API:** In addition to PRQL string queries, construct zero-allocation query plans directly in Go using a typed builder (`db.From("users").Filter(...)`).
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

	"zenithdb/driver"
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

	// 1. Create enum, composite type, and table using PRQL extended DDL
	_, err = db.Exec(`
		create enum UserRole [ 'admin', 'member', 'guest' ]

		create type Address [
			street: string,
			zip: int64
		]

		create table users [
			id: int64 primary_key,
			name: string not_null,
			role: UserRole,
			location: Address
		]
	`)
	if err != nil {
		log.Fatalf("DDL execution failed: %v", err)
	}

	// 2. Insert records using positional parameters
	_, err = db.Exec(`
		insert users [
			{ id: $1, name: "Jane Doe", role: "admin", location.street: "123 Main St", location.zip: 95110 }
		]
	`, 1)
	if err != nil {
		log.Fatalf("insert failed: %v", err)
	}

	// 3. Query fields using a PRQL pipeline with dot notation
	rows, err := db.Query(`
		from users
		filter location.zip == $1
		select { id, name, location.street, location.zip }
		sort { id }
		take 10
	`, 95110)
	if err != nil {
		log.Fatalf("query failed: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var u User
		// Automatically scan into flat or nested structs using zenithdb tags
		if err := driver.ScanStruct(rows, &u); err != nil {
			log.Fatalf("scan failed: %v", err)
		}
		fmt.Printf("User: %d | Name: %s | Street: %s | Zip: %d\n", u.ID, u.Name, u.Location.Street, u.Location.Zip)
	}
	if err := rows.Err(); err != nil {
		log.Fatalf("rows error: %v", err)
	}
}
```


## PRQL & Extended Language Surface

ZenithDB uses **PRQL** for queries, paired with a declarative bracket syntax for schema definitions (DDL) and mutations (DML).

### Language Design Principles
* **Linear Pipelines:** Queries flow top-to-bottom: `from` reads the data, `filter` filters rows, `derive` computes expressions, `select` projects columns, and `take` limits output.
* **First-Class Struct Access:** Nested types and composites access fields cleanly via dot notation (`location.street`, `location.zip`).
* **Declarative Schemas:** Enums and structured composite types are first-class declarative statements.

### PRQL Query Examples

```prql
# 1. Pipelined filtering, projection, and pagination
from users
filter status == "active" and age >= 18
select { id, name, email, location.city }
sort { id, -created_at }
take 20

# 2. Inline transforms with pipe operators
from orders | filter total > 100.0 | select { id, customer_id, total } | take 5

# 3. Joins
from users
join profiles [on: id == profiles.user_id, side: left]
select { id, name, profiles.bio }
```

### Programmatic Go Query Builder Examples

You can also construct and execute queries programmatically in pure Go without string parsing overhead:

```go
import "zenithdb/internal/api"

// 1. Pipelined filtering, projection, and pagination
query := api.From("users").
    Filter(api.Eq("status", "active")).
    Select("id", "name", "location.city").
    Sort("id").
    Take(20)

results, err := query.Execute(ctx, provider)

// 2. Computed fields with Derive
orderQuery := api.From("orders").
    Derive(api.Assign("discounted_price", api.Mul("price", 0.9))).
    Filter(api.Gt("discounted_price", 50.0))

// 3. Relational Joins
joinQuery := api.From("users").
    Join("profiles", api.Eq("id", "profiles.user_id"), api.LeftJoin).
    Select("id", "name", "profiles.bio")
```

### Schema Introspection (`information_schema`)

ZenithDB provides first-class schema introspection views queryable directly with PRQL:

```prql
# 1. Inspect table schemas (logical columns remain intact, not prematurely decomposed)
from information_schema.columns
filter table_name == "users"
select { column_name, ordinal_position, data_type, type_category, is_nullable }
sort { ordinal_position }

# 2. Inspect composite struct definitions and subfields
from information_schema.attributes
filter udt_name == "Address"
select { attribute_name, data_type, ordinal_position, is_nullable }
sort { ordinal_position }

# 3. Inspect custom enum variants and 0-based index values
from information_schema.enums
filter enum_name == "UserRole"
select { value_index, value_string }
sort { value_index }

# 4. List all base tables
from information_schema.tables
filter table_type == "BASE TABLE"
select { table_name }

# 5. Query live engine performance metrics and memory stats
from information_schema.telemetry
filter metric_type == "gauge"
select { metric_name, value }
```

### Extended DDL (Schema Definition)

```prql
# Enum definition
create enum UserRole [
  'admin',
  'member',
  'guest'
]

# Composite / Struct type definition
create type Address [
  street: string,
  city: string,
  zip: int64
]

# Table with primary key, not-null constraints, and custom types
create table users [
  id: int64 primary_key,
  name: string not_null,
  role: UserRole,
  location: Address,
  created_at: timestamp
]

# Secondary Index
create index idx_user_zip on users [ location.zip ]

# Drops
drop index idx_user_zip
drop table users
```

### Extended DML (Mutations)

```prql
# Insert rows
insert users [
  { id: $1, name: "Alice", role: "admin", location: $2 }
]

# Pipeline-driven Update
from users | filter id == $1 | update { status: "inactive" }

# Pipeline-driven Delete
from users | filter id == $1 | delete
```

### Administrative Statements

```prql
checkpoint
flush indexes
begin
commit
rollback
```

---

## Observability & Diagnostics

ZenithDB includes zero-dependency, local-only telemetry. No external requests or background reporting routines are ever executed.

### 1. Introspecting Metrics via PRQL

```prql
from information_schema.telemetry
filter metric_name == "pages_read_total" or metric_name == "goroutines_active"
select { metric_name, value, metric_type }
```

### 2. In-Process Go Snapshot API

```go
import "zenithdb/telemetry"

snapshot := telemetry.Default.Snapshot()
fmt.Printf("Pages Read: %d | Active Transactions: %d | Goroutines: %d\n",
    snapshot.PagesReadTotal,
    snapshot.TransactionsActive,
    snapshot.GoroutinesActive,
)

// Zero counters for benchmarking:
telemetry.Default.Reset()
```

### 3. Structured Logging Integration

Configure structured logging using Go’s standard `log/slog` package or any `io.Writer`:

```go
import (
    "log/slog"
    "zenithdb/telemetry"
)

logger := telemetry.NewLogger(slog.Default())
logger.Info("database started", "path", "./data.zdb")
```

*Note: For minimal production binary builds, compile with `-tags notelem` to replace all telemetry hooks with zero-cost, inlined no-op stubs.*

---

## Errors & Sentinel Types

ZenithDB exports standard sentinel errors for exact `errors.Is()` comparisons (available in `zenithdb/driver`):

* `driver.ErrConstraintViolation`: Primary key or unique index constraint collision.
* `driver.ErrRowTooLarge`: Binary payload size exceeds the 8100-byte page boundary limit.
* `driver.ErrTableNotFound`: Reference to an undefined table.
* `driver.ErrColumnNotFound`: Reference to an unknown column or invalid struct field.
* `driver.ErrTypeMismatch`: Incompatible data type passed during evaluation or assignment.
* `driver.ErrTxClosed`: Executing operations on a transaction that has already committed or rolled back.
* `driver.ErrDatabaseClosed`: Executing operations on a closed database instance.

---

## License

Licensed under Apache 2.0. See `LICENSE` for details.
