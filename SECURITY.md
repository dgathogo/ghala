# Security Policy

## Supported Versions

Security fixes are targeted at `main` and tagged `v1.0.0-rc.x` / upcoming `v1.0.x` releases:

| Version | Supported |
| :--- | :--- |
| `v1.0.0-rc.10` (latest `v1.0.0-rc.x`) / `v1.0.x` | Yes |
| `< v1.0.0-rc.10` (`v0.x` and older RC tags) | No |

## Reporting a Vulnerability

Please report suspected security vulnerabilities privately through **GitHub Private Vulnerability Reporting**:

- [Open a private security advisory](https://github.com/dgathogo/ghala/security/advisories/new)

**Do not** open a public GitHub issue, pull request, or discussion for security-sensitive bugs.

### Scope

Reports are especially welcome for issues affecting:
- Storage engine integrity, crash recovery, or WAL / B+Tree / FTS corruption leading to safety bugs or arbitrary memory growth (`internal/page`, `internal/pager`, `internal/record`, `internal/btree`, `internal/ftsindex`)
- Encryption-at-rest (`AES-256-GCM`), key verification, nonce accounting, or Page 0 authentication (`internal/page`)
- PRQL parser, planner, or expression/query execution denial-of-service or resource-limit bypasses (`WorkMem`, `MaxWALSize`, recursion depth, statement scanner bounds)
- `cmd/ghala` CLI/REPL handling or `database/sql` parameter binding

### What to Expect

- We aim to acknowledge new advisory reports within 72 hours and provide an assessment or remediation plan once reproduced.
- Please allow reasonable time for investigation and a tagged patch release before public disclosure.
