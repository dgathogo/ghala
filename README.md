# Ghala

[![Go Reference](https://pkg.go.dev/badge/ghala.dev.svg)](https://pkg.go.dev/ghala.dev)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

Ghala is a lightweight, zero-dependency, local-first embedded relational database engine written in pure Go (`CGO_ENABLED=0`). It uses **PRQL (Pipelined Relational Query Language)** with an extended DDL/DML grammar, offering ergonomic linear query pipelines, native nested struct access, and first-class declarative types and enums. It provides both a native Go API (`*ghala.DB`) and a standard `database/sql/driver` interface (`ghala.OpenSQL` / `sql.Open("ghala", dsn)`), backed by an 8 KiB B+Tree page architecture (Format v1), MVCC Write-Ahead Logging (WAL) for ACID durability, and a Clock-eviction Buffer Pool Manager with Single-Writer Multi-Reader (SWMR) concurrency.

> **Status: alpha.** Not yet recommended for production use — APIs and the on-disk format may change.

---

## Project Status

**Ghala is alpha software.** It is under active development and is not yet
recommended for production use. The API, the query-language surface, and the
on-disk format may change between releases without a migration path.

That said, the storage engine, PRQL surface, native Go API, and `database/sql` driver are
implemented and exercised by unit, fuzz, differential oracle, and race-enabled tests; CI enforces a
minimum coverage threshold and replays committed fuzz corpora on every change.
The on-disk Format v1 layout and crash-recovery guarantees are specified in
[`docs/FORMAT_V1.md`](docs/FORMAT_V1.md) and pinned by deterministic simulation tests.

---

## Table of Contents

- [Project Status](#project-status)
- [Key Features](#key-features)
- [Quick Start](#quick-start)
  - [Requirements](#requirements)
  - [Installation](#installation)
  - [Connection String](#connection-string)
  - [Configuration](#configuration)
  - [Usage Example](#usage-example)
- [PRQL & Extended Language Surface](#prql--extended-language-surface)
- [Observability & Diagnostics](#observability--diagnostics)
- [Limitations & Caveats](#limitations--caveats)
- [Errors & Sentinel Types](#errors--sentinel-types)
- [Design Documentation](#design-documentation)
- [Development](#development)
- [Contributing](#contributing)
- [License](#license)

---

## Key Features

* **Pure Go Execution:** Operates strictly using the standard library with `CGO_ENABLED=0`.
* **Format v1 B+Tree Storage:** 8 KiB fixed-size disk pages with dual ping-pong superblocks, CRC32C page checksums, optional AES-256-GCM page encryption, Row Format v1 with `O(1)` column projection and per-column TOAST overflow chains, and clustered Table + secondary/covering (`INCLUDE`) Index B+Trees.
* **ACID & Crash-Resilient:** MVCC Write-Ahead Logging (`<db>-wal`) with dual ping-pong WAL headers, non-blocking snapshot readers alongside a serialized writer with group commit, and savepoint support.
* **Buffer Pool Manager:** Fixed-budget Clock eviction page frame pool with transaction pin awareness and durable-LSN flush gating.
* **PRQL Pipelined Query Engine:** Queries flow linearly (`from` → `filter` → `derive` → `select` → `take`), mapping 1:1 to vectorized Volcano execution operators.
* **Extended Declarative DDL & DML:** Native declarative syntax for custom enums (`create enum E { … }`), composite types (`create type T = { … }`), tables (`create table T { … }`), and views (`create view V = (…)`), plus pipelined mutations (`insert`, `update`, `delete`, `on conflict`, `| returning`) and CSV bulk-load (`create table … from_csv` / `from_text format:csv`).
* **Native Struct Scanning:** Seamlessly scan flat or deeply nested composite query results directly into tagged Go structs using `rows.ScanStruct(&dst)` / `ghala.ScanStruct(rows, &dst)`.
* **Native Secondary & Covering Indexes:** Synchronous B+Tree index maintenance with unique-constraint enforcement, `INCLUDE` covering columns, and expression indexes. Equality and range predicates on indexed columns — and `text.starts_with` on indexed text columns — resolve through the index.
* **Local Telemetry & Observability:** Zero outbound network calls; introspect live engine performance metrics directly using PRQL queries over `information_schema.telemetry` or `db.Stats()`.

---

## Quick Start

### Requirements

* **Go 1.27 or newer** (see [`go.mod`](go.mod)).
* **`CGO_ENABLED=0`** — Ghala is pure Go and builds without cgo.
* Any platform supported by the Go standard library; the engine performs its own
  page I/O and does not rely on OS-specific memory mapping.

### Installation

```bash
go get ghala.dev
```

### Connection String & Open APIs

Ghala provides two Go entry points:

- **Native API (`*ghala.DB`):** `ghala.Open(path, opts...)`, `ghala.OpenReaderAt(r, size, opts...)`
- **`database/sql` API (`*sql.DB`):** `ghala.OpenSQL(dsn, opts...)`, `sql.Open("ghala", dsn)`, or `db.SQLDB()` on an already-open `*ghala.DB`

The path/DSN is a filesystem path, or `:memory:` for an isolated transient in-memory database:

| DSN | Meaning |
|:---|:---|
| `./data.ghala` | Open or create a database file (created if absent). |
| `:memory:` | Transient in-memory database; nothing is persisted. |

Because Ghala enforces single-writer / multi-reader advisory OS locks (`ErrLocked` on conflicting `rw` opens), use `(*ghala.DB).SQLDB()` when sharing one open database instance with `database/sql`.

Options can be passed via `ghala.With*` functional options or appended to a `database/sql` DSN as a query string (see [Configuration](#configuration)):

```
./data.ghala?busy_timeout=2s&durability=power-loss
```

### Configuration

Open-time options are passed as `ghala.Option` values or DSN query parameters. An unknown or malformed
option is rejected at open rather than silently ignored.

| DSN Option | Values | Default | Equivalent `ghala.Option` |
|:---|:---|:---|:---|
| `mode` | `rw`, `ro` | `rw` | `ghala.WithReadOnly(bool)` |
| `read_only` | `true`, `false` | `false` | `ghala.WithReadOnly(bool)` |
| `no_create` | `true`, `false` | `false` | `ghala.WithNoCreate(bool)` |
| `durability` | `process-crash`, `os-crash`, `power-loss` | `process-crash` | `ghala.WithDurability(mode)` |
| `busy_timeout` | Go duration (`5000ms`, `2s`), bare ms, or `0` | `5s` | `ghala.WithBusyTimeout(d)` |
| `cache_size` | Non-negative byte size (`33554432`) | `32 MiB` | `ghala.WithCacheSize(bytes)` |
| `work_mem` | Non-negative byte size | `64 MiB` | `ghala.WithWorkMem(bytes)` |
| `max_wal_size` | Non-negative byte size (`0` = unbounded) | `0` | `ghala.WithMaxWALSize(bytes)` |
| `max_value_bytes` | Positive `uint32` byte limit | `256 MiB` | `ghala.WithMaxValueBytes(bytes)` |
| `auto_checkpoint` | Page threshold (`0` disables) | default threshold | `ghala.WithAutoCheckpoint(pages)` |
| `disable_auto_checkpoint` | `true`, `false` | `false` | `ghala.WithDisableAutoCheckpoint(bool)` |
| `plan_cache_size` | Integer (`0`/`-1` disables) | `256` | `ghala.WithPlanCacheSize(n)` |
| `reserved_bytes` | `uint16` per-page reserve | `0` (`28` encrypted default, `28..256`) | `ghala.WithReservedBytes(n)` |
| `encryption_key` / `key_hex` | 64-char hex 32-byte key | plaintext | `ghala.WithEncryption(key)` |

```go
// Native *ghala.DB (default: process-crash durability).
db, _ := ghala.Open("./data.ghala")

// Survive power loss via database/sql.
sqlDB, _ := ghala.OpenSQL("./data.ghala?durability=power-loss&busy_timeout=2s")

// Read-only handle (shared OS lock, zero disk writes).
ro, _ := ghala.Open("./data.ghala", ghala.WithReadOnly(true))

// Non-blocking MVCC read-only transaction (both native and database/sql).
rtx, _ := db.BeginRead(ctx)
sqlTx, _ := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
```

#### Durability modes

`durability` trades write latency for how much a committed transaction can
survive, and is the single biggest lever on small-write throughput: the default
applies no barrier per commit, while `power-loss` flushes the WAL to physical
media on every commit.

| Mode | Commit barrier | A committed transaction survives |
|:---|:---|:---|
| `process-crash` (default) | none — durability deferred to the next checkpoint | a crash of this process |
| `os-crash` | `fsync` to the OS write cache | an OS crash |
| `power-loss` | flush to physical media (`F_FULLFSYNC` on macOS) | power loss |

Under `process-crash`, a committed transaction is durable once a checkpoint has
run; a power loss before then can lose recent commits, though the database stays
consistent. This matches SQLite's `synchronous=NORMAL` in WAL mode. Choose
`power-loss` when a lost commit is unacceptable; it matches SQLite's
`synchronous=FULL` with `fullfsync=ON`.

### Usage Example

Use `*ghala.DB` directly for native `ScanStruct`, `ReadTx`/`WriteTx`, and engine operations, or `ghala.OpenSQL` / `db.SQLDB()` for standard `database/sql`:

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

	// Open or create a Ghala database file (use ghala.OpenSQL for *sql.DB).
	db, err := ghala.Open("./data.ghala")
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	// 1. Create enum, composite type, and table using PRQL extended DDL
	_, err = db.Exec(ctx, `
		create enum UserRole { admin = 0, member = 1, guest = 2 }

		create type Address = {
			street = text,
			zip = int
		}

		create table users {
			id = int primary_key,
			name = text not_null,
			role = UserRole,
			location = Address
		}
	`)
	if err != nil {
		log.Fatalf("DDL execution failed: %v", err)
	}

	// 2. Insert records using positional parameters
	_, err = db.Exec(ctx, `
		insert users [
			{ id = $1, name = "Jane Doe", role = UserRole.admin, location = { street = "123 Main St", zip = 95110 } }
		]
	`, 1)
	if err != nil {
		log.Fatalf("insert failed: %v", err)
	}

	// 3. Query fields using a PRQL pipeline with dot notation
	rows, err := db.Query(ctx, `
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
		// Automatically scan into flat or nested structs using ghala tags
		if err := rows.ScanStruct(&u); err != nil {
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

Ghala uses **PRQL** for queries, paired with a declarative syntax for schema definitions (DDL) and mutations (DML).

### Language Design Principles
* **Linear Pipelines:** Queries flow top-to-bottom: `from` reads the data, `filter` filters rows, `derive` computes expressions, `select` projects columns, and `take` limits output.
* **First-Class Struct Access:** Nested types and composites access fields cleanly via dot notation (`location.street`, `location.zip`).
* **Declarative Schemas:** Enums and structured composite types are first-class declarative statements.
* **Strict Enums & Null Semantics:** Enum members are referenced as `UserRole.admin` and validated on write and comparison (`ErrInvalidEnumLabel`). A literal `null` is a value (`null == null` is true), while column comparisons follow SQL semantics (a NULL operand is unknown); `== null` / `!= null` test parent and field nullness.

### PRQL Query Examples

```prql
# 1. Pipelined filtering, projection, and pagination
from users
filter status == "active" && age >= 18
select { id, name, email, location.city }
sort { id, -created_at }
take 20

# 1b. Pagination with bound parameters (LIMIT ? OFFSET ?)
from users | sort { id } | take $1..$2

# 2. Inline transforms with pipe operators
from orders | filter total > 100.0 | select { id, customer_id, total } | take 5

# 3. Joins — side:inner (default), left, right, or full; `join <table> true` is
#    a cross join
from users
join side:left profiles (id == profiles.user_id)
select { id, name, profiles.bio }

# 4. Membership with a bound array parameter ([]string, []any, []int, …)
from stations | filter (stationuuid | in $1)

# 5. Case-insensitive ordering: sort on the lowered key
from stations | sort { text.lower name } | select { name }

# 6. Deduplication and first-N-per-group: `group <keys> (take N)` keeps the
#    first N rows of each partition. `take 1` over every column is DISTINCT.
from events | group {tag} (take 1)
from events | select {tag} | group {tag} (take 1)

# 7. Math functions: the whole `math.*` module is available
from readings | derive { magnitude = math.sqrt (x * x + y * y) }

# 8. Text functions: the whole `text.*` module is available. Arguments are
#    pattern-first, column-last, so the piped form reads naturally.
from stations | filter (name | text.starts_with "jazz") | select { name }
from stations | derive { slug = name | text.lower | text.replace " " "-" }

#    `text.search` matches a row when ANY text column contains the needle
#    (case-insensitive substring), resolved through a full-text index covering
#    every text column. Parenthesize the call before combining it with a
#    predicate: function application binds loosest in PRQL.
from stations | filter (text.search "jazz") | select { id, name }
from stations | filter ((text.search "jazz") && country == "US") | select { id }

#    A hand-written `col ~ n or col ~ n` disjunction over the same needle
#    collapses into one cross-column search when a text index covers the columns.
from stations | filter (name ~ "jazz" || genre ~ "jazz") | select { id }

# 9. Date functions: the whole `date.*` module is available
from events | derive { month = date.trunc "month" at, label = date.to_text "%Y-%m" at }
from events | derive { age_days = date.diff day created_at date.now }

# 10. Case expressions: the first branch whose condition is true wins
from users | derive { band = case [age < 18 => "minor", age < 65 => "adult", true => "senior"] }

# 11. Set operations: `append` (union all), `remove` (except all), `intersect`
from a | append b
from a | remove b
from a | intersect b

# 12. `let` binds a scalar or a relation into the script; later statements use it
let min_age = 18
from users | filter age >= min_age

# 13. Window functions: an aggregate or window call in `derive` computes over the
#     whole relation in its current order (a preceding `sort` sets the order)
from users | sort { id } | derive { rn = row_number, total = sum age }

# 14. JSON path extraction: `json.get path doc` queries `json` or `text` documents
from bench_docs
filter (json.get "$.kind" meta) == "large"
derive { kind = json.get "$.kind" meta, score = json.get "$.nested.score" meta }
select { id, kind, score }

# 15. Bulk-load CSV: `from_csv` reads a file, `from_text format:csv` reads inline
#     data. The schema is inferred and `sep:`/`header:` override the delimiter
#     (default `,`) and the header row. The table is then queried like any other.
create table stations from_csv "stations.csv" sep:";"
from stations | filter id > 1
```

### Schema Introspection (`information_schema`)

Ghala provides first-class schema introspection views queryable directly with PRQL:

```prql
# 1. Inspect table schemas
from information_schema.columns
filter table_name == "users"
select { column_name, ordinal_position, data_type, is_nullable }
sort { ordinal_position }

# 2. Inspect custom enum variants and ordinal values
from information_schema.enum_values
filter enum_name == "UserRole"
select { ordinal, member_name }
sort { ordinal }

# 3. List all base tables
from information_schema.tables
filter table_type == "BASE TABLE"
select { table_name }

# 4. Query live engine performance metrics
from information_schema.telemetry
select { metric, value }
```

### Extended DDL (Schema Definition)

```prql
# Enum definition — members carry explicit integer values
create enum UserRole {
  admin = 0,
  member = 1,
  guest = 2
}

# Composite / Struct type definition
create type Address = {
  street = text,
  city = text,
  zip = int
}

# Table with primary key, not-null constraints, and custom types
create table users {
  id = int primary_key,
  name = text not_null,
  role = UserRole,
  location = Address,
  created_at = timestamp
}

# Identity column: an insert that omits `id` gets the next value generated,
# available to Go callers as sql.Result.LastInsertId(). A plain `primary_key`
# without `autoincrement` is a uniqueness constraint only — the insert must
# supply the value (or the column's default applies).
create table playlists {
  id = int primary_key autoincrement,
  name = text not_null
}

# Composite primary key
create table station_tags {
  stationuuid = text not_null,
  tag = text not_null,
  primary_key {stationuuid, tag}
}

# Binary data: a `blob` column stores arbitrary bytes (not UTF-8-validated),
# bound from a Go []byte parameter and scanned back into a []byte destination.
create table files {
  id = int primary_key,
  data = blob
}

# UUID: a `uuid` column stores a 16-byte RFC 4122 value. Bind it as a canonical
# 36-character string or a raw [16]byte; it scans back as its raw 16 bytes.
create table sessions {
  id = uuid primary_key,
  user_id = int not_null
}

# JSON: a `json` column stores binary JSONB payloads queryable via `json.get`
create table bench_docs {
  id = int primary_key,
  meta = json
}

# Secondary Index
create index idx_user_zip on users { location.zip }

# Multi-column index (composite key); `unique` enforces the tuple
create unique index idx_playlist_pos on playlist_items { playlist_id, position }

# Full-text (trigram) index: `col ~ "needle"` resolves through it
# case-insensitively (substring, not token). A text index may span several text
# columns; `~` on any of them uses the same index.
create text index idx_stations_text on stations { name, genre }

# Idempotent DDL: `if not exists` makes a re-run a no-op
create table if not exists stations { id = int primary_key, name = text }
create index if not exists idx_stations_name on stations { name }

# Column defaults: an omitted column takes its default on insert. `date.now`
# is evaluated per insert; a literal is stored as-is.
create table favorites {
  stationuuid = text primary_key,
  added_at = timestamp default date.now,
  reason = text default ''
}

# Foreign keys: a column may reference another table's column. `on delete`
# actions are enforced on delete; dropping a referenced table is rejected.
create table playlist_items {
  id = int primary_key,
  playlist_id = int not_null references playlists(id) on delete cascade,
  position = int not_null
}

# Schema evolution: append a column. Existing rows read NULL for it, so a
# not_null column requires an empty table; a default applies to new inserts.
alter table playlist_items add added_at = timestamp default date.now

# Rename a table or a column. A column rename also updates index column lists,
# foreign-key references, and CHECK predicate text.
alter table playlist_items rename to tracks
alter table tracks rename column added_at to created_at

# CSV import: create a table whose schema is inferred from CSV data and load its
# rows in one atomic statement. `from_csv` reads a file; `from_text format:csv`
# reads an inline document. `sep:`/`header:` override the delimiter (default `,`)
# and the header row. The loaded table is then queried like any other table.
create table stations from_csv "stations.csv" sep:";"
create table seed from_text format:csv "id,name\n1,ada\n2,bob"

# Drops
drop index idx_user_zip
drop table users
```

### Extended DML (Mutations)

```prql
# Insert rows — the bracketed list is a PRQL relation literal
insert users [
  { id = $1, name = "Alice", role = UserRole.admin, location = $2 }
]

# Insert, skipping rows that collide on the primary key
insert users [ { id = $1, name = "Alice" } ] on conflict do nothing

# Upsert: on a primary-key collision, update the existing row. The assignment
# is evaluated over the existing row; `excluded.<col>` is the proposed row.
insert users [ { id = $1, name = "Alice" } ] on conflict id do update { name = excluded.name }

# Upsert with a guard: the update applies only when the predicate holds over the
# existing row (with `excluded.<col>` available). A false or NULL guard skips the
# row without error.
insert users [ { id = $1, name = "Alice" } ] on conflict id do update { name = excluded.name } filter name != excluded.name

# The conflict target may be a primary key or a single-column unique index.
insert users [ { id = $1, email = "a@x" } ] on conflict email do nothing

# Pipeline-driven Update
from users | filter id == $1 | update { status = "inactive" }

# Pipeline-driven Delete
from users | filter id == $1 | delete

# INSERT … SELECT: the pipeline's output columns map to the target's columns
# by name. A conflict clause is supported here too.
from stations | filter country == "US" | select { id, name } | insert favorites
from src | insert dst on conflict do nothing

# RETURNING: a DML statement may project the affected rows into a result set.
# Read it with db.Query (Exec executes and discards the rows). The projection
# may be bare columns or expressions over the affected row.
insert users [ { id = $1, name = "Alice" } ] | returning { id, name }
from users | filter id == $1 | update { status = "inactive" } | returning { id, status }
from users | filter id == $1 | delete | returning { id }
```

Bulk writes are the fast path: a single multi-row `insert` (or upsert) indexes
primary-key collisions once per statement, so a 10k-row batch runs at hundreds
of thousands of rows per second.

### Administrative Statements

```prql
checkpoint
backup to "snapshot.ghala"
begin
begin read only
commit
rollback
savepoint sp1
rollback to sp1
release sp1
```

`backup to <path>` writes a consistent snapshot: it freezes writers, checkpoints
so every committed page is durable in the base file, then copies the base file.
The destination opens as a normal database. It requires a file-backed database
and must run outside a transaction.

### EXPLAIN

Prefix a pipeline with `explain` to get its textual execution plan (the chosen
scan, filters, joins, aggregates, and estimated cost) as a one-column result
without running it, or use `explain analyze` to execute the pipeline and report
estimated and actual per-operator row counts, execution counters, and
inclusive/self elapsed time:

```prql
explain from users | filter name == "Alice" | select { id }
explain analyze from users | filter name == "Alice" | select { id }
```

---

## Observability & Diagnostics

Ghala includes zero-dependency, local-only telemetry. No external requests or background reporting routines are ever executed. Live performance metrics, memory stats, and counters are introspected directly using PRQL:

```prql
from information_schema.telemetry
filter metric == "pool_hits_total" || metric == "tx_committed_total"
select { metric, value }
```

---

## Limitations & Caveats

Ghala is a focused engine, not a full SQL database. Knowing what it does *not*
do is as important as knowing what it does.

### Query Language

The parser accepts the full PRQL grammar; the engine executes a subset. The
following notes cover the remaining gaps and the caveats on partially-supported
features:

* **Some aggregate functions** — `all`, `any`, and `concat_array` are not
  executed. A `group` body may be an `aggregate` or a `take` (the dedup /
  first-N-per-group idiom); any other body is reported as unimplemented.
* **Window functions** — an aggregate or window call in `derive` (PRQL's
  *windowing by default*) computes over the whole relation in its current order:
  the aggregates broadcast to every row, and `row_number`, `first`, `last`,
  `lag`, and `lead` are supported. The `window` transform with frames
  (`rows:` / `range:` / `expanding:` / `rolling:`), partitioning (a `window`
  inside `group`), and `rank` / `rank_dense` are also executed.
* **`loop`** — the recursive transform parses but is not executed.
* **JSON readers** — `from_text format:json`, `read_json`, and `read_parquet`
  are not executed. CSV ingestion is supported via `create table … from_csv` /
  `from_text format:csv` (see the DDL section).
* **A few scalar functions** — `as` and the `tuple.*` functions
  (`tuple_reduce`, `tuple_map`, `tuple_zip`, `tuple_uniq`, `tuple_reverse`)
  are reported as unimplemented. The `math`, `text`, and `date` modules are
  fully implemented.
* **Declarations and bindings** — `let` binds a scalar or a relation into the
  script's compilation environment, usable by the statements that follow it, and
  `func` binds a user function whose calls are inlined at the call site.
  `module`, `import`, and `into` parse but are not executed.
* **s-strings** — Ghala has no SQL surface, so `s"…"` cannot carry raw SQL;
  it lowers to the same interpolated-text value as an f-string.
* **`alter table`** — `add <col> = <type>`, `drop column <col>`, `rename to
  <new>` (table), and `rename column <c> to <new>` are supported. An added column
  must be plain (non-key, non-unique, non-identity); existing rows read NULL for
  it, so a `not_null` column requires an empty table. A dropped column must not be
  a key, unique, identity, composite, indexed, or foreign-key column. A column
  rename updates index column lists, foreign-key references, and CHECK predicate
  text; a table rename updates foreign-key references to it.
* **Foreign keys** — a column may declare `references <table>(<col>) [on delete
  cascade | restrict | set null | no action]`. The engine enforces the action on
  delete and rejects dropping a referenced table. `on update` actions and
  table-level (multi-column) foreign keys are not supported.

### Comparison & Type Rules

A comparison (`==`, `!=`, `<`, `<=`, `>`, `>=`) is defined only within a **type
family**:

* **Numeric** — `int` and `float` are one family, so `1 == 1.0` is true.
* **Everything else** — a value compares only with the same type (`text` with
  `text`, `timestamp` with `timestamp`, `bool` with `bool`, and so on).

A comparison across families — `int == text`, or `timestamp == date` between two
columns — is a **plan-time error** (`ErrTypeMismatch`), not a silent coercion and
not a no-match. A **literal or parameter** is coerced to the other operand's type
when the coercion is well defined, so `filter at == "2026-09-15T12:00:00Z"` (a
text literal against a `timestamp` column) and `filter level == "gold"` (a text
label against an `enum` column) both work; a label that is not a declared enum
member is an error (`ErrInvalidEnumLabel`).

`NULL` comparisons follow SQL three-valued logic: the result is unknown, never a
type error.

The same equality governs grouping and joins: an `int` `1` and a `float` `1.0`
share a group key and a join key, matching `==`.

### Identity & `LastInsertId`

* **`autoincrement` is opt-in.** A plain `primary_key` is a uniqueness constraint,
  not an identity: an insert must supply the value (or the column's `default`
  applies). Only `id = int primary_key autoincrement` generates a value for an
  omitted column.
* **`LastInsertId` returns the generated identity, or `0`.** `sql.Result.LastInsertId`
  reports the value generated for an `autoincrement` column by the most recent
  insert, and `0` when the statement inserted no identity row. It never returns
  the physical rowid, so a table with a caller-supplied (or non-integer) primary
  key reports `0` — matching MySQL and SQL Server. To read back a primary key,
  use a `returning` clause (`insert … returning { id }`).

### Concurrency

* **Single writer.** All DDL and DML mutations are serialized behind the pager write lock with configurable `busy_timeout`.
* **Concurrent MVCC readers.** Reads and read-only transactions (`db.BeginRead(ctx)` or `sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})`) take non-blocking MVCC snapshots without waiting on writers.
* **File locking & read-only opens.** Opening a database read-write takes an exclusive OS-level file lock, while `WithReadOnly(true)` / `?mode=ro` takes a shared OS lock so multiple read-only processes can open an uncontended file concurrently with zero disk writes. Conflicting opens fail with `ghala.ErrLocked`.

### Storage Limits

* **Columns per table:** up to `2,048` columns (`MaxColumns`).
* **Composite struct size:** up to `65,535` bytes serialized (`MaxStructBytes`).
* **TOASTed value size:** up to `256 MiB` by default (configurable via `WithMaxValueBytes` / `max_value_bytes`).
* **Index key size:** up to `1,900` bytes (`MaxIndexKeyBytes`; larger keys fail with `ghala.ErrIndexKeyTooLarge`).
* **File size:** 32-bit page count at 8 KiB per page, capping a database file at roughly `32 TiB`.

* **Cross-process vs. in-process concurrency:** Within one process, unlimited non-blocking MVCC `ReadTx` snapshots run alongside a single writer. Across OS processes, `<db>` uses whole-file advisory locks (`1 rw` process or `N` concurrent `ro` processes; contended opens fail with `ghala.ErrLocked`).
* **Durability:** Durability is provided by `<db>-wal`. The per-commit barrier is configurable via `WithDurability` / `durability`: the default (`process-crash`) defers the barrier to the next checkpoint, while `power-loss` flushes every commit to physical media.
* **Encryption nonce budget & `VACUUM`:** Encrypted databases track encrypted page writes under the NIST SP 800-38D $2^{32}$-write cap per `(KDFSalt, DBSalt)` (~32 TiB cumulative writes) and return `ghala.ErrKeyRotationRequired` at the limit. Run `db.Vacuum(ctx)` or `ghala vacuum` to compact pages and rotate `(KDFSalt, DBSalt)` online under the same encryption key, resetting the budget to zero.
* In-memory databases (`:memory:`) are transient by definition and are not recovered on restart.

---

## CLI & Interactive REPL (`cmd/ghala`)

Build or install the CLI with `CGO_ENABLED=0 go install ghala.dev/cmd/ghala@latest`:

```bash
# Execute DDL/DML and query with streaming formats (table, csv, json, jsonl)
ghala exec --db ./data.ghala 'create table notes { id = int primary_key, body = text }; insert notes [{ id = 1, body = "hello" }];'
ghala query --db ./data.ghala --read-only --format jsonl 'from notes | sort id'
ghala explain --db ./data.ghala --analyze 'from notes | filter id == 1'
ghala schema --db ./data.ghala --read-only

# Database operations & maintenance
ghala stats --db ./data.ghala --format json
ghala verify --db ./data.ghala
ghala backup --db ./data.ghala ./data.backup.ghala
ghala vacuum --db ./data.ghala
ghala dump --db ./data.ghala > dump.prql
ghala restore --db ./restored.ghala dump.prql
ghala import-csv --db ./data.ghala --table people people.csv

# Interactive REPL (Ctrl+C cancels the running query without exiting the session)
ghala repl --db ./data.ghala
# Dot-commands: .help, .tables, .schema, .mode <table|csv|json|jsonl>, .stats, .verify, .quit
```

---

## Errors & Sentinel Types

Ghala exports canonical sentinel errors and diagnostic types for `errors.Is()` / `errors.As()` comparisons across both `*ghala.DB` and `database/sql`:

* `ghala.ErrLocked`: Database file or write gate is locked / busy timeout exceeded.
* `ghala.ErrReadOnly`: Write, DDL, or mutating statement attempted on a read-only database or read-only transaction.
* `ghala.ErrClosed`: Operation attempted on a closed database, statement, or session.
* `ghala.ErrCorrupt`: Database file, WAL, or page structure corruption detected.
* `ghala.ErrUnsupportedFormat`: Unsupported database format version, WAL version, cipher suite, or compatibility flag.
* `ghala.ErrInvalidKey`: Invalid or missing 32-byte encryption key.
* `ghala.ErrKeyRotationRequired`: Encrypted $2^{32}$ page-write nonce budget exhausted; online `Vacuum` required.
* `ghala.ErrUniqueViolation`: Primary key or unique index constraint collision.
* `ghala.ErrForeignKeyViolation`: Foreign key constraint violation.
* `ghala.ErrCheckViolation`: `CHECK` constraint violation.
* `ghala.ErrNotNullViolation`: `NOT NULL` constraint violation.
* `ghala.ErrMemoryLimitExceeded`: Query operator `WorkMem` limit exceeded.
* `ghala.ErrBufferPoolExhausted`: All buffer pool frames are pinned simultaneously.
* `ghala.ErrWALSizeLimitExceeded`: Configured `MaxWALSize` backpressure limit exceeded.
* `ghala.ErrIndexKeyTooLarge`: Encoded index key exceeds the 1,900-byte limit.
* `ghala.ErrValueTooLarge`: Value exceeds `MaxValueBytes` or `MaxStructBytes`.
* `ghala.ErrNotFound`: Referenced table, column, index, view, type, key, or file not found.
* `ghala.ErrAlreadyExists`: Object or file already exists.
* `ghala.ErrInvalidArgument`: Invalid option, DSN, parameter, type, or argument.
* `ghala.ErrTxState`: Invalid transaction or savepoint state.
* `ghala.ErrUnimplemented`: Parsed PRQL feature not implemented by the execution engine.
* `ghala.ErrNoRows`: `QueryRow` returned no rows (alias of `sql.ErrNoRows`).
* `*ghala.SyntaxError`, `*ghala.SemanticError`: PRQL lexical/parser (`Line`, `Column`) and semantic diagnostic errors.

For offline or embedded verification, `ghala.VerifyFile(ctx, path, opts...)` returns a `ghala.VerifyReport` validating Page 0, freelist, `sys_schema`, B+Tree structure, TOAST chains, and 100% page ownership accounting.

---

## Design Documentation

The project roadmap, architecture, and specifications live alongside the code:

* [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — as-built engine layering, concurrency model, and storage invariants.
* [`docs/FORMAT_V1.md`](docs/FORMAT_V1.md) — on-disk Format v1 page, WAL, row, TOAST, and B+Tree byte layouts.
* [`docs/PRQL_GRAMMAR.md`](docs/PRQL_GRAMMAR.md) — formal Ghala-PRQL grammar and DDL type limits.
* [`docs/ROADMAP.md`](docs/ROADMAP.md) — release milestones and quality gates on the road to `v1.0.0`.

---

## Development

Requires Go 1.27+ and `golangci-lint` v2.15.0 (matching CI).

```bash
# Unit tests with the race detector and coverage
go test -race -coverpkg=./... -coverprofile=coverage.out ./...

# Replay committed fuzz corpora (what CI runs)
go test -run='^Fuzz' ./...

# Explore fuzz targets locally (30s per target by default)
./scripts/fuzz.sh 60s

# Profile benchmarks for one package (or --all) and open the dashboard
./scripts/profile.sh catalog
./scripts/profile.sh --all --out perf --suffix latest --no-open

# Lint
golangci-lint run --timeout=5m
```

CI enforces a minimum total coverage of **75%** and replays all committed fuzz
corpora on every push and pull request.

### Benchmarking & Profiling

End-to-end benchmarks live in [`benchmarks/e2e`](benchmarks/e2e/README.md) as a
separate Go module (keeping SQLite comparison harnesses out of the engine's
zero-dependency `go.mod`).

```bash
# Run the differential end-to-end smoke suite against SQLite
cd benchmarks/e2e && go run . -n 1000 -iters 3 -warmup 1 -verify -explain -out -

# Profile a package and open the CPU/memory dashboard
./scripts/profile.sh vfs

# A/B-compare two profiled runs in the dashboard (base vs new)
go run scripts/dashboard.go perf/run/base perf/run/new
```

- Hold `GOMAXPROCS` fixed between runs you compare, and run on an idle machine.
- When writing Go benchmarks, use `for b.Loop()` with `b.ReportAllocs()`.
- `./scripts/profile.sh --count N` raises the sample count; `--trace` adds an
  execution trace (off by default).

### Releases

A release is a semver tag: the Go module proxy serves it, and the `release`
workflow re-runs the full gate on the tagged commit (lint, race + coverage, fuzz
replay) before publishing a GitHub release with generated notes.

```bash
# cut a release
git tag v0.1.0
git push origin v0.1.0
```

Ghala is alpha: releases are `v0.x.y`, and the API and on-disk format may
change between them.

---

## Contributing

Ghala is **not accepting external contributions right now**. The project is in
early alpha and the API, query language, and on-disk format are still in flux, so
the maintainer is keeping changes in-house while the design settles.

Bug reports and design feedback are still very welcome — please open an issue.
If you'd like to propose a change, please start with an issue to discuss it
rather than sending a pull request.

---

## License

Licensed under the Apache License 2.0. See [`LICENSE`](LICENSE) for details.
