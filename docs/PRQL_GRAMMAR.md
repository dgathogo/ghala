# Ghala-PRQL Formal Grammar & Dialect Specification

> **Status:** `v1.0` Grammar Contract & Frozen DDL Type Limits  
> **Scope:** Defines the formal `v1.0` Ghala-PRQL grammar for DDL, DML, relational/search queries, transaction control, canonical DDL normalization, and type-system limits.

---

## 1. Design Principles & Lexical Conventions

- **PRQL-native consistency (zero SQLisms):**
  - Filtering always uses `filter <expr>` (never SQL `where`).
  - Mutations project affected rows via standard PRQL pipes: `... | returning { ... }`.
  - `=` is strictly for field, column, binding, type, and view assignments (`{ a = 1 }`, `id = int`, `create type T = { ... }`, `create view v = (...)`).
  - `:` is strictly for named transform and statement options (`side:left`, `sep:";"`, `header:true`, `tokenizer:words`, `on:{title, body}`).
  - Multi-word constraint keywords use `snake_case` consistently (`primary_key`, `not_null`).
- **EBNF notation:** `[ ... ]` optional, `{ ... }` zero or more repetitions, `( ... )` grouping, `|` alternative, `'...'` literal token (quoting literal `'['`, `']'`, `'{'`, `'}'`, `'('`, `')'`).
- **Identifiers, literals & parameters:**
  - `ident` — unquoted identifier (or non-reserved keyword in identifier position), or backtick-quoted `` `...` `` identifier (`1..128` decoded UTF-8 bytes).
  - `dotted_ident` — `ident { '.' ident }`.
  - `blob_lit` — hex byte-string literal `x"..."` or `x'...'` containing zero or more pairs of hexadecimal digits `[0-9A-Fa-f]` (even digit count; canonical form `x"<lowercase-hex>"`, lowering to `blob`).
  - `param` — `$` followed by `1..128` UTF-8 bytes of identifier-part characters (`_`, Unicode letter, or Unicode digit):
    - **Positional parameters:** `$1`, `$2`, ... (all ASCII digits, integer value `>= 1`), bound 1-based by numeric index.
    - **Named parameters:** `$name` (at least one non-digit identifier-part character, e.g., `$id`, `$user_name`), assigned sequential 1-based slots by first distinct appearance in the statement (repeated occurrences of the same `$name` share one slot) and bound via `ghala.NamedParam` (with optional leading `$` stripped on the Go API side) or positionally in first-appearance order.
    - **Mixing rule:** Positional (`$1`) and named (`$name`) parameters cannot be mixed within a single statement (rejected at parse time), and callers cannot mix positional arguments with `ghala.NamedParam` arguments in one call.
- **Comments, separators & input limits:** `#` starts a line comment; `;` and newlines separate top-level statements; an optional leading `prql ...` header is skipped. Interactive query/script compilation enforces a default `1 MiB` input cap (`MaxQueryBytes`), while streaming dump/restore statement scanning scales its per-statement ceiling with `MaxValueBytes` to accommodate TOASTed literals.

---

## 2. Top-Level Statements

```ebnf
script         ::= [ prql_header ] { sep } [ statement { sep statement } ] { sep } ;
statement      ::= ddl_stmt
                 | dml_stmt
                 | explain_stmt
                 | let_stmt
                 | tx_admin_stmt
                 | pipeline_stmt ;

explain_stmt   ::= 'explain' [ 'analyze' ] ( pipeline_stmt | { let_stmt sep } pipeline_stmt ) ;
let_stmt       ::= 'let' ident [ '<' type_expr '>' ] '=' expr ;
```

*(Note: `func` and `case` at statement start dispatch through `pipeline_stmt` as pipeline expressions; named functions are declared via `let`.)*

---

## 3. DDL Grammar & Type-System Limits

```ebnf
ddl_stmt       ::= create_enum
                 | create_type
                 | create_table
                 | create_view
                 | create_index
                 | alter_table
                 | drop_stmt ;

create_enum    ::= 'create' 'enum' ident '{' enum_member { ',' enum_member } [ ',' ] '}' ;
enum_member    ::= ident '=' [ '-' ] int_lit ;

create_type    ::= 'create' 'type' ident '=' struct_type ;
struct_type    ::= '{' struct_field { ',' struct_field } [ ',' ] '}' ;
struct_field   ::= ident '=' type_expr ;
type_expr      ::= ident | struct_type ;

create_table   ::= 'create' 'table' [ 'if' 'not' 'exists' ] ident
                   ( '{' table_item { ',' table_item } [ ',' ] '}' | csv_import ) ;
table_item     ::= col_def | table_pk ;
table_pk       ::= 'primary_key' '{' dotted_ident { ',' dotted_ident } [ ',' ] '}' ;
col_def        ::= ident '=' type_expr { col_attr } ;
col_attr       ::= 'primary_key'
                 | 'autoincrement'
                 | 'not_null'
                 | 'unique'
                 | 'default' atom_or_paren_expr
                 | 'check' '(' expr ')'
                 | 'references' dotted_ident '(' dotted_ident ')' [ 'on' 'delete' fk_action ] ;
fk_action      ::= 'cascade' | 'restrict' | 'set' 'null' | 'no' 'action' ;
csv_import     ::= ( 'from_csv' | 'from_text' ) expr ;

create_view    ::= 'create' [ 'or' 'replace' ] 'view' [ 'if' 'not' 'exists' ]
                   ident '=' '(' pipeline ')' ;   (* 'or replace' and 'if not exists' mutually exclusive *)

create_index   ::= 'create' [ 'unique' ] 'index' [ 'if' 'not' 'exists' ]
                   [ ident ] 'on' dotted_ident '{' index_key { ',' index_key } [ ',' ] '}'
                   [ 'include' '{' ident { ',' ident } [ ',' ] '}' ]
                 | 'create' 'text' 'index' [ 'if' 'not' 'exists' ]
                   [ ident ] 'on' dotted_ident '{' ident { ',' ident } [ ',' ] '}'
                   [ 'tokenizer:' ( 'words' | 'trigram' ) ] ;
index_key      ::= dotted_ident | '(' expr ')' ;

alter_table    ::= 'alter' 'table' ident
                   ( 'add' col_def
                   | 'drop' [ 'column' ] ident
                   | 'rename' 'to' ident
                   | 'rename' [ 'column' ] ident 'to' ident
                   | 'restart' ident '=' int_lit ) ;  (* int_lit >= 1 sets next autoincrement value *)

drop_stmt      ::= 'drop' ( 'table' | 'view' | 'index' | 'type' | 'enum' )
                   [ 'if' 'exists' ] ident ;
```

### Frozen DDL & Type-System Limits
- **`enum` ordinal domain:** Explicit integer values in `create enum` are constrained at semantic/DDL validation time to signed **`int16` (`[-32,768 .. 32,767]`, max `65,536` members)**.
- **Table column count (`MaxColumns`):** A table (`create table` / `alter table ... add`) may declare at most **`2,048` columns**.
- **Composite `Struct` serialized size (`MaxStructBytes`):** A `create type` struct value is capped at **`65,535` bytes (`64 KiB - 1`)** serialized size (matching nested Row Format v1 `uint16` `EndOffsets`).

---

## 4. DML, Query Extensions & Transaction/Admin Grammar

```ebnf
dml_stmt       ::= insert_stmt [ '|' returning ]
                 | pipeline '|' 'insert' dotted_ident [ on_conflict ] [ '|' returning ]
                 | pipeline '|' 'update' assignments [ '|' returning ]
                 | pipeline '|' 'delete' [ '|' returning ] ;

insert_stmt    ::= 'insert' dotted_ident '[' [ row_tuple { ',' row_tuple } [ ',' ] ] ']'
                   [ on_conflict ] ;
row_tuple      ::= '{' [ field_assign { ',' field_assign } [ ',' ] ] '}' ;
field_assign   ::= dotted_ident '=' expr ;
assignments    ::= '{' field_assign { ',' field_assign } [ ',' ] '}' ;

on_conflict    ::= 'on' 'conflict' [ conflict_target ] 'do'
                   ( 'nothing' | 'update' assignments [ 'filter' expr ] ) ;
conflict_target::= dotted_ident | '{' dotted_ident { ',' dotted_ident } [ ',' ] '}' ;

returning      ::= 'returning' '{' tuple_item { ',' tuple_item } [ ',' ] '}' ;

join_transform ::= 'join' [ 'side:' ( 'inner' | 'left' | 'right' | 'full' | 'semi' | 'anti' ) ]
                   relation_ref expr ;

search_xform   ::= 'search' expr
                   [ 'on:' ( ident | '{' ident { ',' ident } '}' ) ]
                   [ 'weights:' '{' ident '=' num_lit { ',' ident '=' num_lit } '}' ]
                   [ 'score:' ident ]
                   [ 'index:' ident ]
                   [ 'mode:' ( 'forgiving' | 'strict' ) ] ;

tx_admin_stmt  ::= 'begin' [ 'read' 'only' ]
                 | 'commit'
                 | 'savepoint' ident
                 | 'release' [ 'savepoint' ] ident
                 | 'rollback' [ 'to' ident ]
                 | 'checkpoint'
                 | 'backup' 'to' ( string_lit | param )
                 | 'vacuum' ;
```

---

## 5. Canonical DDL Normalization Principles (`sys_schema`)

Every persistent schema object stored in `sys_schema` carries canonical DDL text satisfying idempotent equivalence `Canonical(Parse(Canonical(stmt))) == Canonical(stmt)`:

1. **Statement form:** Always emit `create enum`, `create type ... = { ... }`, `create table`, `create [unique|text] index`, or `create view ... = (...)`; strip transient modifiers (`if not exists`, `or replace`).
2. **Keywords & case:** Keywords are lowercase; identifiers preserve declared case and are backtick-quoted iff they match a reserved/statement keyword, contain uppercase letters or characters outside `[a-z0-9_]`, are empty, or start with a digit (so `Parse(FormatIdent(s))` preserves exact declared case across unquoted case-folding).
3. **Normalized table columns & constraints:** Columns emit in `ColumnID` order with normalized attribute order (`not_null`, `primary_key`, `autoincrement`, `unique`, `default (<expr>)`, `references <table>(<col>) [on delete <action>]`, `check (<expr>)`), followed by any table-level `primary_key { ... }`.
4. **CSV imports:** `create table ... from_csv` / `from_text` materializes into a standard `create table <name> { ... }` schema in `sys_schema`.

---

## 6. Grammar Migration Delta from `v0.3`

| Construct | Legacy `v0.3` Grammar | `v1.0` Grammar |
| :--- | :--- | :--- |
| Upsert guard | `on conflict [<col>] do update ... where <expr>` | `on conflict [<col> \| {<cols>}] do update { ... } filter <expr>` |
| `returning` | Unpiped `... returning { ... }` | Piped `... \| returning { ... }` |
| Field / update assign | Accepts `:` or `=` (`update a = 1` unbraced allowed) | Strictly `=`, braced `{ a = 1 }` in `update` and `row_tuple` |
| Type / Enum DDL | `create type T { ... }` + bare `type T = ...` / `enum E { ... }` | Single form `create type T = { ... }` and `create enum E { ... }` |
| Table-level PK & CHECK | `primary key { ... }`, `check <func_apply_expr>` | `primary_key { ... }`, `check (<expr>)` |
| Join sides | `inner`, `left`, `right`, `full` | Adds `semi` and `anti` |
| Legacy admin & dead AST | `flush [target]`, `module`, `import`, `internal`, `into`, `s"..."` | Removed |
| Added DDL / Admin / Literals | Not present in `v0.3` | `x"..."` hex `blob` literal, `drop ... if exists`, `begin read only`, `release`, `create view`, index `include`/expr keys, `tokenizer:`, `search`, `vacuum` |
