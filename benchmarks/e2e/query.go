package main

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// pick returns the engine-specific SQL for a case.
func pick(engine, sqliteSQL, zenithSQL string) string {
	if engine == "zenith" {
		return zenithSQL
	}
	return sqliteSQL
}

// drainQuery runs a read query and discards the rows. The measurement therefore
// covers the full path — plan, scan, decode, project — without the caller's own
// scan cost.
func drainQuery(
	ctx context.Context, db *sql.DB, engine, sqliteSQL, zenithSQL string, args ...any,
) error {
	rows, err := db.QueryContext(ctx, pick(engine, sqliteSQL, zenithSQL), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	return drainRows(rows)
}

// drainRows scans every row of an open result set and discards it.
func drainRows(rows *sql.Rows) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
	}
	return rows.Err()
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// canonicalQuery runs a read query and returns a canonical (sorted) rendering of
// its rows, for the differential check between engines.
func canonicalQuery(
	ctx context.Context, db queryer, engine, sqliteSQL, zenithSQL string, args ...any,
) (string, error) {
	rows, err := db.QueryContext(ctx, pick(engine, sqliteSQL, zenithSQL), args...)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var lines []string
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, v := range vals {
			fmt.Fprintf(&sb, "%v|", v)
		}
		lines = append(lines, sb.String())
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}

// execQuery runs a write statement.
func execQuery(
	ctx context.Context, db *sql.DB, engine, sqliteSQL, zenithSQL string, args ...any,
) error {
	_, err := db.ExecContext(ctx, pick(engine, sqliteSQL, zenithSQL), args...)
	return err
}

type execContext interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// execExpectRows runs a write statement and verifies RowsAffected matches want.
func execExpectRows(
	ctx context.Context, db execContext, engine, sqliteSQL, zenithSQL string, want int64, args ...any,
) error {
	res, err := db.ExecContext(ctx, pick(engine, sqliteSQL, zenithSQL), args...)
	if err != nil {
		return err
	}
	got, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("rows affected = %d, want %d (%s)", got, want, engine)
	}
	return nil
}
