# Ghala PRQL Guide

> See [`PRQL_GRAMMAR.md`](PRQL_GRAMMAR.md) for the formal lexical and syntactic specification, and [`../README.md`](../README.md) for installation and quick start.

Ghala uses **PRQL (Pipelined Relational Query Language)** for queries, paired with declarative DDL and DML extensions for schemas, indexes, full-text search, views, and mutations.

## Table of Contents

- [Language Design Principles](#language-design-principles)
- [PRQL Query Examples](#prql-query-examples)
- [Schema Introspection (`information_schema`)](#schema-introspection-information_schema)
- [Extended DDL (Schema Definition)](#extended-ddl-schema-definition)
- [Extended DML (Mutations)](#extended-dml-mutations)
- [Administrative Statements](#administrative-statements)
- [EXPLAIN](#explain)
- [Query Language Support & Caveats](#query-language-support--caveats)
- [Comparison & Type Rules](#comparison--type-rules)
- [Identity & `LastInsertId`](#identity--lastinsertid)

---

## Language Design Principles

* Queries are linear top-to-bottom pipelines: `from` reads rows, `filter` filters them, `derive` computes expressions, `select` projects columns, and `take` limits output.
* Nested types and composite structs use dot notation (`location.street`, `location.zip`).
* Enums and structured composite types are declared with `create enum` and `create type`.
* Enum members (`UserRole.admin`) are validated on write and comparison (returning `*ghala.SemanticError` / `ghala.ErrInvalidArgument`). A literal `null` is a value (`null == null` is true), while column comparisons follow SQL three-valued logic (`== null` / `!= null` test parent and field nullness).

---

## PRQL Query Examples

```prql
# 1. Pipelined filtering, projection, and pagination
from users
filter status == "active" && age >= 18
select { id, name, email, location.city }
sort { id, -created_at }
take 20

# 1b. Pagination with bound parameters (1-based inclusive range: OFFSET $1 - 1, LIMIT $2 - $1 + 1)
from users | sort { id } | take $1..$2

# 2. Inline transforms with pipe operators
from orders | filter total > 100.0 | select { id, customer_id, total } | take 5

# 3. Joins: side:inner (default), left, right, full, semi, or anti; `join <table> true` is a cross join
from users
join side:left profiles (id == profiles.user_id)
select { id, name, profiles.bio }

# 4. Membership with inline scalar bound parameters (slice parameters like `in $1` are not supported)
from stations | filter (stationuuid | in [$1, $2, $3])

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

#    `search` runs BM25F full-text search over a `words` text index; `~` runs
#    substring search over a `trigram` text index (or cross-column `col ~ n || col ~ n`).
from stations | search "jazz" | take 10 | select { id, name }
from stations | filter (name ~ "jazz" || genre ~ "jazz") | select { id }

# 9. Date functions: the whole `date.*` module is available
from events | derive { month = date.trunc "month" at, label = date.to_text "%Y-%m" at }
from events | derive { age_days = date.diff "day" created_at date.now }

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

---

## Schema Introspection (`information_schema`)

Ghala provides read-only introspection views queryable directly with PRQL:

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

---

## Extended DDL (Schema Definition)

```prql
# Enum definition; members carry explicit integer values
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
# without `autoincrement` is a uniqueness constraint only, so the insert must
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
# 36-character string (not `[16]byte` via Exec/Query args); Rows.Scan accepts
# `*[16]byte`, `*[]byte`, `*string`, and `*any` (with `*any`/`*[]byte` yielding
# raw 16-byte `[]byte`).
create table sessions {
  id = uuid primary_key,
  user_id = int not_null
}

# JSON: a `json` column stores binary JSONB payloads queryable via `json.get`
create table bench_docs {
  id = int primary_key,
  meta = json
}

# Secondary, composite unique, covering (INCLUDE), expression, and FTS indexes
create index idx_user_zip on users { location.zip }
create unique index idx_playlist_pos on playlist_items { playlist_id, position }
create index idx_user_email_cov on users { email } include { name }
create index idx_user_lower_name on users { (text.lower name) }
create text index idx_stations_text on stations { name, genre } tokenizer:words
create text index idx_stations_tri on stations { name } tokenizer:trigram

# Persisted views
create or replace view active_users = (from users | filter name != null | select { id, name })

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

# Schema evolution: append, drop, rename columns or tables, and reset sequences.
alter table playlist_items add added_at = timestamp default date.now
alter table playlist_items rename to tracks
alter table tracks rename column added_at to created_at
alter table playlists restart id = 100

# CSV import: create a table whose schema is inferred from CSV data and load its
# rows in one atomic statement. `from_csv` reads a file; `from_text format:csv`
# reads an inline document. `sep:`/`header:` override the delimiter (default `,`)
# and the header row.
create table stations from_csv "stations.csv" sep:";"
create table seed from_text format:csv "id,name\n1,ada\n2,bob"

# Drops
drop view active_users
drop index idx_user_zip
drop table users
```

---

## Extended DML (Mutations)

```prql
# Insert rows; the bracketed list is a PRQL relation literal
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

# The conflict target may be a primary key, a single-column unique index, or a
# composite unique target (`on conflict { col1, col2 } ...`).
insert users [ { id = $1, email = "a@x" } ] on conflict email do nothing

# Pipeline-driven Update and Delete
from users | filter id == $1 | update { status = "inactive" }
from users | filter id == $1 | delete

# INSERT … SELECT: the pipeline's output columns map to the target's columns
# by name. A conflict clause is supported here too.
from stations | filter country == "US" | select { id, name } | insert favorites
from src | insert dst on conflict do nothing

# RETURNING: a DML statement may project affected rows into a result set (read with db.Query).
insert users [ { id = $1, name = "Alice" } ] | returning { id, name }
from users | filter id == $1 | update { status = "inactive" } | returning { id, status }
from users | filter id == $1 | delete | returning { id }
```

Bulk writes are the fast path: a single multi-row `insert` (or upsert) amortizes statement parsing, planning, and transaction overhead across all rows while checking constraints and conflict targets per row.

---

## Administrative Statements

```prql
checkpoint
backup to "snapshot.ghala"
begin
begin read only
commit
rollback
savepoint sp1
rollback to sp1
release savepoint sp1
```

`backup to <path>` writes a consistent online MVCC snapshot without blocking writers: it opens a read snapshot, streams each page from the WAL or base file into `<path>.bkp.tmp`, rewrites Page 0 with `CheckpointLSN`, syncs, and atomically renames the temp file into place. It works for both file-backed and `:memory:` databases and must run outside a transaction.

---

## EXPLAIN

Prefix a pipeline with `explain` to inspect its textual execution plan without running it, or use `explain analyze` to run the pipeline and report estimated and actual per-operator row counts, execution counters, and elapsed time:

```prql
explain from users | filter name == "Alice" | select { id }
explain analyze from users | filter name == "Alice" | select { id }
```

---

## Query Language Support & Caveats

The parser accepts the core PRQL grammar; the engine executes the documented core subset and returns explicit errors (`ghala.ErrUnimplemented` for parsed-but-unexecuted PRQL features, or `ghala.ErrInvalidArgument` / `*ghala.SyntaxError` for removed or unsupported constructs):

* **Aggregate functions and `group`:** `all`, `any`, and `concat_array` are not executed (`ErrUnimplemented`). A `group` body may be an `aggregate` or a `take` (dedup / first-N-per-group); other bodies return `ErrUnimplemented`.
* **Window functions:** Aggregate or window calls in `derive` compute over the whole relation in its current order (broadcasting aggregates; supporting `row_number`, `first`, `last`, `lag`, `lead`). `window` transforms with `rows:` / `range:` / `expanding:` / `rolling:` frames, partitioning (`window` inside `group`), and `rank` / `rank_dense` are also executed.
* **`loop`:** Parses and returns `ErrUnimplemented`.
* **JSON/Parquet readers:** `read_json`, `read_parquet`, and `create table ... from_text format:json` fail at semantic/DDL validation (`ErrInvalidArgument`); pipeline `from_text` parses and returns `ErrUnimplemented` (`create table ... from_csv` and `create table ... from_text format:csv` are supported).
* **Scalar functions:** `as` and `tuple_*` (`tuple_reduce`, `tuple_map`, `tuple_zip`, `tuple_uniq`, `tuple_reverse`) return `ErrUnimplemented`; `math.*`, `text.*`, `date.*`, and `json.get` are implemented.
* **Bindings:** `let` bindings (including `let name = func ...`, which inlines at call sites; parameterized defaults return `ErrUnimplemented`) are executed, while `module`, `import`, and `into` are removed in `v1.0` and rejected at parse time (`*ghala.SyntaxError`).
* **s-strings:** Removed in `v1.0` (`s"..."` is rejected at lex time; use `f"..."` for interpolated text).
* **`alter table`:** `add <col> = <type> [not_null default <expr> | unique | check (<expr>) | references ...]`, `drop column <col>`, `rename to <new>`, `rename column <c> to <new>`, and `restart <col> = <n>` (`n >= 1`, sets the next generated `autoincrement` value) are supported. Adding a `not_null` column requires a non-null `default` even on an empty table; `unique`, `check`, and `references` constraints are validated against existing rows when adding to a populated table. Dropped columns must not be PK-backing, composite/covering/expression/text-indexed, view-exposed, check-referenced, or foreign-key columns; single-column non-PK, non-`INCLUDE`, non-expression secondary and unique indexes on a dropped column are dropped automatically with the column. Column renames rewrite index definitions, foreign-key references, and `CHECK` predicates.
* **Foreign keys:** Single-column `references <table>(<col>) [on delete cascade | restrict | set null | no action]` is enforced; `on update` actions and composite foreign keys are not supported.

---

## Comparison & Type Rules

A comparison (`==`, `!=`, `<`, `<=`, `>`, `>=`) is defined only within a **type family**:

* **Numeric:** `int` and `float` form one family (`1 == 1.0` is true).
* **Everything else:** A value compares only with the same type (`text` with `text`, `timestamp` with `timestamp`, `bool` with `bool`, and so on).

Comparing across families (such as `int == text` or `timestamp == date` between columns) fails at plan time with `*ghala.SemanticError` wrapping `ghala.ErrInvalidArgument`. A **literal or bound parameter** is coerced to the other operand's type when well defined (e.g. an RFC 3339 string literal against a `timestamp` column, or an enum member label against an `enum` column; invalid enum labels fail with `*ghala.SemanticError` / `ghala.ErrInvalidArgument`).

`NULL` comparisons follow SQL three-valued logic (`UNKNOWN` rather than type error). Grouping and joins share these same equality semantics (`1` and `1.0` join and group together).

---

## Identity & `LastInsertId`

* **`autoincrement` is opt-in.** Plain `primary_key` is a uniqueness constraint only; `id = int primary_key autoincrement` generates sequential IDs for omitted columns.
* **`LastInsertId` reports the internal row key or clustered primary key.** `sql.Result.LastInsertId` returns the generated `autoincrement` ID, the explicit clustered `int primary_key`, the implicit sequence row key on tables without a clustered integer PK, or the updated row key on `on conflict ... do update`. Use `| returning { ... }` to project application keys back from inserts, updates, or deletes.
