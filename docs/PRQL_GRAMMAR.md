# Ghala-PRQL Formal Grammar & Dialect Contract

> **Status:** Target `v1.0` Grammar Contract & Frozen DDL Type Limits  
> **Scope:** Defines the cohesive **Target `v1.0` Ghala-PRQL Grammar** (enforced starting in **Phase 5**, with FTS/Ops extensions wired in **Phases 12–15**) alongside an explicit **Phase 5 Parser Migration Delta** against the legacy `v0.3` parser in `internal/prql/parser`.

---

## 1. Design Principles & Lexical Conventions

- **PRQL-native consistency (zero SQLisms):**
  - Filtering always uses `filter <expr>` (never SQL `where`).
  - Mutations project affected rows via standard PRQL pipes: `... | returning { ... }`.
  - `=` is strictly for field, column, binding, type, and view assignments (`{ a = 1 }`, `id = int`, `create type T = { ... }`, `create view v = (...)`).
  - `:` is strictly for named transform and statement options (`side:left`, `sep:";"`, `header:true`, `tokenizer:words`, `on:{title, body}`).
  - Multi-word constraint keywords use `snake_case` consistently (`primary_key`, `not_null`).
- **EBNF notation:** `[ ... ]` optional, `{ ... }` zero or more repetitions, `( ... )` grouping, `|` alternative, `'...'` literal token (quoting literal `'['`, `']'`, `'{'`, `'}'`, `'('`, `')'`).
- **Identifiers & parameters:**
  - `ident` — unquoted identifier (or non-reserved keyword in identifier position), or backtick-quoted `` `...` `` identifier.
  - `dotted_ident` — `ident { '.' ident }`.
  - `param` — `$` followed by a positive integer (`$1`, `$2`, ...).
- **Comments & separators:** `#` starts a line comment; `;` and newlines separate top-level statements; an optional leading `prql ...` header is skipped.

---

## 2. Target `v1.0` Top-Level Statements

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

*(Note: `func` and `case` at statement start dispatch through `pipeline_stmt` as pipeline/function declarations.)*

---

## 3. Target `v1.0` DDL Grammar

```ebnf
ddl_stmt       ::= create_enum
                 | create_type
                 | create_table
                 | create_view
                 | create_index
                 | alter_table
                 | drop_stmt ;

create_enum    ::= 'create' 'enum' ident '{' enum_member { ',' enum_member } [ ',' ] '}' ;
enum_member    ::= ident '=' [ '-' ] int_lit ;   (* value constrained at sema/DDL to int16 [-32768, 32767] *)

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

(* Views — Phase 12 *)
create_view    ::= 'create' [ 'or' 'replace' ] 'view' [ 'if' 'not' 'exists' ]
                   ident '=' '(' pipeline ')' ;   (* 'or replace' and 'if not exists' mutually exclusive *)

(* Secondary & Text Indexes — Core Phase 5/6; expression keys & 'include' Phase 12; 'tokenizer:' Phase 14 *)
create_index   ::= 'create' [ 'unique' ] 'index' [ 'if' 'not' 'exists' ]
                   ident 'on' dotted_ident '{' index_key { ',' index_key } [ ',' ] '}'
                   [ 'include' '{' ident { ',' ident } [ ',' ] '}' ]
                 | 'create' 'text' 'index' [ 'if' 'not' 'exists' ]
                   ident 'on' dotted_ident '{' ident { ',' ident } [ ',' ] '}'
                   [ 'tokenizer:' ( 'words' | 'trigram' ) ] ;
index_key      ::= dotted_ident | '(' expr ')' ;

alter_table    ::= 'alter' 'table' ident
                   ( 'add' col_def
                   | 'drop' [ 'column' ] ident
                   | 'rename' 'to' ident
                   | 'rename' [ 'column' ] ident 'to' ident ) ;

drop_stmt      ::= 'drop' ( 'table' | 'view' | 'index' | 'type' | 'enum' )
                   [ 'if' 'exists' ] ident ;
```

### Frozen DDL & Type-System Limits
- **`enum` ordinal domain:** Explicit integer values in `create enum` are constrained at semantic/DDL validation time to signed **`int16` (`[-32,768 .. 32,767]`, max `65,536` members)**.
- **Table column count (`MaxColumns`):** A table (`create table` / `alter table ... add`) may declare at most **`2,048` columns**.
- **Composite `Struct` serialized size (`MaxStructBytes`):** A `create type` struct value is capped at **`65,535` bytes (`64 KiB - 1`)** serialized size (matching nested Row Format v1 `uint16` `EndOffsets`).

---

## 4. Target `v1.0` DML, Query Extensions & Transaction/Admin Grammar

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

(* Joins — 'semi' & 'anti' added in Phase 5/9 alongside 'inner' | 'left' | 'right' | 'full' *)
join_transform ::= 'join' [ 'side:' ( 'inner' | 'left' | 'right' | 'full' | 'semi' | 'anti' ) ]
                   relation_ref expr ;

(* Full-Text Search transform — Phase 14 *)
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
                 | 'vacuum' ;   (* 'vacuum' wired in Phase 15 *)
```

---

## 5. Canonical DDL Normalization Principles (`sys_schema`)

Every persistent schema object stored in `sys_schema` carries canonical DDL text satisfying idempotent equivalence `Canonical(Parse(Canonical(stmt))) == Canonical(stmt)`:

1. **Statement form:** Always emit `create enum`, `create type ... = { ... }`, `create table`, `create [unique|text] index`, or `create view ... = (...)`; strip transient modifiers (`if not exists`, `or replace`).
2. **Keywords & case:** Keywords are lowercase; identifiers preserve declared case and are backtick-quoted iff they match a reserved/statement keyword, contain characters outside `[A-Za-z0-9_]`, or start with a digit.
3. **Normalized table columns & constraints:** Columns emit in `ColumnID` order with normalized attribute order (`not_null`, `primary_key`, `autoincrement`, `unique`, `default (<expr>)`, `references <table>(<col>) [on delete <action>]`, `check (<expr>)`), followed by any table-level `primary_key { ... }`.
4. **CSV imports:** `create table ... from_csv` / `from_text` materializes into a standard `create table <name> { ... }` schema in `sys_schema`.

---

## 6. Phase 5 Parser Migration Delta (From Current `v0.3` `internal/prql/parser`)

Until Phase 5 updates `internal/prql`, the legacy `v0.3` parser in `internal/prql/parser/{parser_ddl,parser_dml,parser_declarations,parser_types}.go` still reflects the pre-audit forms below:

| Construct | Current `v0.3` Parser (`internal/prql/parser`) | Target `v1.0` Parser (Updated in Phase 5) |
| :--- | :--- | :--- |
| Upsert guard | `on conflict [<col>] do update ... where <expr>` | `on conflict [<col> \| {<cols>}] do update { ... } filter <expr>` |
| `returning` | Unpiped `... returning { ... }` | Piped `... \| returning { ... }` |
| Field / update assign | Accepts `:` or `=` (`update a = 1` unbraced allowed) | Strictly `=`, braced `{ a = 1 }` in `update` and `row_tuple` |
| Type / Enum DDL | `create type T { ... }` + bare `type T = ...` / `enum E { ... }` | Single form `create type T = { ... }` and `create enum E { ... }` |
| Table-level PK & CHECK | `primary key { ... }`, `check <func_apply_expr>` | `primary_key { ... }`, `check (<expr>)` |
| Join sides | `inner`, `left`, `right`, `full` | Adds `semi` and `anti` |
| Legacy admin & dead AST | `flush [target]`, `module`, `import`, `internal`, `into`, `s"..."` | Removed |
| New DDL / Admin | Not yet parsed | `drop ... if exists`, `begin read only`, `release`, `create view`, index `include`/expr keys, `tokenizer:`, `search`, `vacuum` |
