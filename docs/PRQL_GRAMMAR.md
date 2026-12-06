# Ghala-PRQL Formal Grammar & Dialect Contract

> **Status:** High-Level Grammar Contract (Phase 0)  
> **Scope:** Documents the **currently implemented** grammar parsed by `internal/prql/parser` (`[Implemented]`) alongside syntax conventions and normalization principles for **`v1.0` extensions** (`[Planned v1.0]`, pinned in Phases 2–5).

---

## 1. Lexical Conventions & EBNF Notation

- **EBNF metacharacters:** `[ ... ]` denotes optional items, `{ ... }` denotes zero or more repetitions, `( ... )` groups alternatives, `|` separates alternatives, and `'...'` quotes literal tokens (including literal `'['`, `']'`, `'{'`, `'}'`, `'('`, `')'`).
- **Identifiers & parameters:**
  - `ident` — unquoted identifier or keyword accepted in identifier position (`isIdentLike`), or backtick-quoted `` `...` `` identifier.
  - `dotted_ident` — `ident { '.' ident }`.
  - `param` — `$` followed by a positive integer (`$1`, `$2`, ...).
- **Comments & separators:** `#` begins a line comment; `;` and newlines separate top-level statements; an optional leading `prql ...` configuration header is skipped.

---

## 2. Top-Level Statements `[Implemented]`

```ebnf
script         ::= [ prql_header ] { sep } [ statement { sep statement } ] { sep } ;
statement      ::= ddl_stmt
                 | dml_stmt
                 | explain_stmt
                 | decl_stmt
                 | tx_admin_stmt
                 | pipeline_stmt ;

explain_stmt   ::= 'explain' [ 'analyze' ] ( pipeline_stmt | decl_stmt pipeline_stmt ) ;
decl_stmt      ::= 'let' ident [ '<' type_expr '>' ] '=' expr
                 | 'module' ident [ '{' { statement } '}' ]
                 | 'import' dotted_ident [ 'as' ident ]
                 | 'internal' ident '=' expr
                 | 'type' ident '=' type_expr
                 | 'enum' ident enum_body ;
```

*(Note: `func` and `case` at statement start dispatch through `pipeline_stmt` as pipeline expressions; `explain [analyze]` may precede `let`, `module`, `import`, `type`, or `enum` declarations leading up to a pipeline.)*

---

## 3. DDL Grammar

### 3.1 Implemented DDL `[Implemented]`

```ebnf
ddl_stmt       ::= create_enum
                 | create_type
                 | create_table
                 | create_index
                 | alter_table
                 | drop_stmt ;

create_enum    ::= 'create' 'enum' ident enum_body ;
enum_body      ::= '{' [ enum_member { ',' enum_member } [ ',' ] ] '}' ;
enum_member    ::= ident '=' [ '-' ] int_lit ;   (* value constrained at sema/DDL to int16 [-32768, 32767] *)

create_type    ::= 'create' 'type' ident type_expr ;
type_expr      ::= ident
                 | '[' type_expr ']'
                 | '{' [ type_field { ',' type_field } [ ',' ] ] '}'
                 | 'func' type_expr '->' type_expr ;
type_field     ::= [ ident '=' ] type_expr ;

create_table   ::= 'create' 'table' [ 'if' 'not' 'exists' ] ident
                   ( '{' [ table_item { ',' table_item } [ ',' ] ] '}' | csv_import ) ;
table_item     ::= col_def | table_pk ;
table_pk       ::= 'primary' 'key' '{' [ dotted_ident { ',' dotted_ident } [ ',' ] ] '}' ;
col_def        ::= ident '=' type_expr { col_attr } ;
col_attr       ::= 'primary_key'
                 | 'autoincrement'
                 | 'not_null'
                 | 'unique'
                 | 'default' func_apply_expr
                 | 'check' func_apply_expr
                 | 'references' dotted_ident '(' dotted_ident ')' [ 'on' 'delete' fk_action ] ;
fk_action      ::= 'cascade' | 'restrict' | 'set' 'null' | 'no' 'action' ;
csv_import     ::= ( 'from_csv' | 'from_text' ) expr ;

create_index   ::= 'create' [ 'unique' | 'text' ] 'index' [ 'if' 'not' 'exists' ]
                   ident 'on' dotted_ident '{' [ dotted_ident { ',' dotted_ident } [ ',' ] ] '}' ;

alter_table    ::= 'alter' 'table' ident
                   ( 'add' col_def
                   | 'drop' [ 'column' ] ident
                   | 'rename' 'to' ident
                   | 'rename' [ 'column' ] ident 'to' ident ) ;

drop_stmt      ::= 'drop' ( 'table' | 'index' | 'type' | 'enum' ) ident ;
```

*(Note: Empty `enum_body` or `create_table` bodies parse syntactically and are rejected by semantic/DDL validation; `create text index` parses `dotted_ident` entries and restricts them to top-level `text` columns in sema.)*

### 3.2 Planned `v1.0` DDL Extensions `[Planned v1.0 — Pinned in Phases 2–5]`

- **Views (Phase 2/3):** `create [or replace] view ['if' 'not' 'exists'] ident '=' '(' pipeline ')'` (`or replace` and `if not exists` are mutually exclusive) and `drop view [if exists] ident`.
- **Richer Indexes (Phase 3):** `create ['unique'] index ... '{' index_key { ',' index_key } '}' ['include' '{' ident { ',' ident } '}'] ['where' expr]`, where `index_key ::= dotted_ident | '(' expr ')'`.
- **Full-Text Tokenizer Clause (Phase 4):** `create text index ... [ 'tokenizer:' ( 'words' | 'trigram' ) ]`.
- **Idempotent Drops (Phase 2/3):** `drop ( 'table' | 'view' | 'index' | 'type' | 'enum' ) [ 'if' 'exists' ] ident`.

---

## 4. DML, Query & Transaction/Admin Grammar

### 4.1 Implemented DML & Transaction/Admin `[Implemented]`

```ebnf
dml_stmt       ::= insert_stmt | pipeline_dml ;

insert_stmt    ::= 'insert' dotted_ident '[' [ row_tuple { ',' row_tuple } [ ',' ] ] ']'
                   [ on_conflict ] [ returning ] ;
row_tuple      ::= '{' [ field_assign { ',' field_assign } [ ',' ] ] '}' ;
field_assign   ::= dotted_ident ( ':' | '=' ) expr ;

pipeline_dml   ::= pipeline '|' 'insert' dotted_ident [ on_conflict ] [ returning ]
                 | pipeline '|' 'update' assignments [ returning ]
                 | pipeline '|' 'delete' [ returning ] ;
assignments    ::= '{' [ field_assign { ',' field_assign } [ ',' ] ] '}'
                 | field_assign ;

on_conflict    ::= 'on' 'conflict' [ dotted_ident ] 'do'
                   ( 'nothing' | 'update' assignments [ 'where' expr ] ) ;
returning      ::= 'returning' '{' tuple_item { ',' tuple_item } [ ',' ] '}' ;

tx_admin_stmt  ::= 'begin'
                 | 'commit'
                 | 'savepoint' ident
                 | 'rollback' [ 'to' ident ]
                 | 'checkpoint'
                 | 'flush' [ ident ]
                 | 'backup' 'to' ( string_lit | param ) ;
```

*(Note on current parser: unbraced `update` assignments and `on conflict ... do update ... [where ...]` currently parse expressions at `precLowest`, so terminating them cleanly before a trailing `returning` clause is deferred to Phase 3.)*

### 4.2 Planned `v1.0` Query, DML & Admin Extensions `[Planned v1.0 — Pinned in Phases 2–5]`

- **Composite `on conflict` target (Phase 3):** `on conflict '{' dotted_ident { ',' dotted_ident } '}' do ...`.
- **Trailing `returning` stop-boundary rule (Phase 3):** Unbraced `update col = <expr>`, `on conflict ... do update <col> = <expr>`, and `on conflict ... do update ... where <expr>` terminate expression parsing before a top-level `returning` token.
- **Full-text `search` transform (Phase 4):** `search <expr> [on:(col | '{' col { ',' col } '}')] [weights:'{' col '=' num { ',' col '=' num } '}'] [score:ident] [index:ident] [mode:(forgiving | strict)]`.
- **Snapshot read tx, savepoint release, `vacuum` (Phases 2–5):** `begin 'read' 'only'`, `release ['savepoint'] ident`, `vacuum`.

---

## 5. Canonical DDL Normalization Principles (`sys_schema`)

Every persistent schema object stored in `sys_schema` carries canonical DDL text satisfying idempotent semantic equivalence `Canonical(Parse(Canonical(stmt))) == Canonical(stmt)`:

1. **Statement form:** Always emit `create ...` (never bare `type` or `enum`); strip transient modifiers (`if not exists`, `or replace`).
2. **Keywords & case:** Keywords are lowercase; identifiers preserve their declared case and are backtick-quoted iff they match a Ghala/PRQL keyword or contain characters outside `[A-Za-z0-9_]` or begin with a digit.
3. **Normalized table columns & constraints:** Columns emit in `ColumnID` order with normalized attribute order (`not_null`, `primary_key`, `autoincrement`, `unique`, `default (<expr>)`, `references <table>(<col>) [on delete <action>]`, `check (<expr>)`), parenthesizing expressions to preserve precedence, followed by any table-level `primary key { ... }`.
4. **CSV imports:** `create table ... from_csv` / `from_text` materializes into a standard `create table <name> { ... }` schema in `sys_schema`.
