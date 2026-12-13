package main

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"ghala.dev"
)

func FuzzDifferentialSQLiteOracle(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5})
	f.Add([]byte{1, 2, 3, 4, 5, 6})
	f.Add([]byte{2, 0, 7, 1, 9, 2})
	f.Add([]byte{3, 4, 1, 2, 0, 8})
	f.Add([]byte{4, 5, 2, 6, 3, 1})

	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) < 4 {
			return
		}
		ctx := t.Context()

		sqDB, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("sqlite open: %v", err)
		}
		defer func() { _ = sqDB.Close() }()

		gDB, err := ghala.Open(
			filepath.Join(t.TempDir(), "oracle.ghala"),
			ghala.WithDurability(ghala.DurabilityProcessCrash),
		)
		if err != nil {
			t.Fatalf("ghala open: %v", err)
		}
		defer func() { _ = gDB.Close() }()

		const sqliteDDL = `
			CREATE TABLE cats (id INTEGER PRIMARY KEY, label TEXT NOT NULL);
			CREATE TABLE items (
				id INTEGER PRIMARY KEY,
				cat_id INTEGER NOT NULL,
				score INTEGER,
				tag TEXT
			);
		`
		const ghalaDDL = `
			create table cats { id = int primary_key, label = text not_null }
			create table items { id = int primary_key, cat_id = int not_null, score = int, tag = text }
		`
		if _, err := sqDB.ExecContext(ctx, sqliteDDL); err != nil {
			t.Fatalf("sqlite DDL: %v", err)
		}
		if _, err := gDB.Exec(ctx, ghalaDDL); err != nil {
			t.Fatalf("ghala DDL: %v", err)
		}

		// Deterministic seed dataset (mixes non-null, negative, duplicate, and NULL values).
		const sqliteSeed = `
			INSERT INTO cats (id, label) VALUES (1, 'core'), (2, 'edge'), (3, 'empty');
			INSERT INTO items (id, cat_id, score, tag) VALUES
				(1, 1, 10, 'alpha'),
				(2, 1, NULL, 'beta'),
				(3, 1, -5, NULL),
				(4, 2, 25, 'alpha'),
				(5, 2, 10, 'gamma'),
				(6, 2, NULL, NULL),
				(7, 1, 40, 'delta');
		`
		const ghalaSeed = `
			insert cats [{ id = 1, label = "core" }, { id = 2, label = "edge" }, { id = 3, label = "empty" }];
			insert items [
				{ id = 1, cat_id = 1, score = 10, tag = "alpha" },
				{ id = 2, cat_id = 1, score = null, tag = "beta" },
				{ id = 3, cat_id = 1, score = -5, tag = null },
				{ id = 4, cat_id = 2, score = 25, tag = "alpha" },
				{ id = 5, cat_id = 2, score = 10, tag = "gamma" },
				{ id = 6, cat_id = 2, score = null, tag = null },
				{ id = 7, cat_id = 1, score = 40, tag = "delta" }
			]
		`
		if _, err := sqDB.ExecContext(ctx, sqliteSeed); err != nil {
			t.Fatalf("sqlite seed: %v", err)
		}
		if _, err := gDB.Exec(ctx, ghalaSeed); err != nil {
			t.Fatalf("ghala seed: %v", err)
		}

		sqQ, prqlQ, ordered := buildFuzzedOracleQuery(program)
		if ordered {
			sqRes, err := orderedSQLRows(ctx, sqDB, sqQ)
			if err != nil {
				t.Fatalf("sqlite ordered query %q: %v", sqQ, err)
			}
			gRes, err := orderedNativeRows(ctx, gDB, prqlQ)
			if err != nil {
				t.Fatalf("ghala ordered query %q: %v", prqlQ, err)
			}
			if sqRes != gRes {
				t.Fatalf("ordered divergence\nsqlite: %s\nprql:   %s\nsqRes:\n%s\ngRes:\n%s", sqQ, prqlQ, sqRes, gRes)
			}
			return
		}

		sqRes, err := canonicalSQLRows(ctx, sqDB, sqQ)
		if err != nil {
			t.Fatalf("sqlite query %q: %v", sqQ, err)
		}
		gRes, err := canonicalNativeRows(ctx, gDB, prqlQ)
		if err != nil {
			t.Fatalf("ghala query %q: %v", prqlQ, err)
		}
		if sqRes != gRes {
			t.Fatalf("divergence\nsqlite: %s\nprql:   %s\nsqRes:\n%s\ngRes:\n%s", sqQ, prqlQ, sqRes, gRes)
		}
	})
}

func buildFuzzedOracleQuery(b []byte) (sqliteQ, prqlQ string, ordered bool) {
	pred := []struct {
		sq   string
		prql string
	}{
		{"i.score > 0", "items.score > 0"},
		{"i.score IS NULL", "items.score == null"},
		{"i.score IS NOT NULL AND i.tag != 'alpha'", "items.score != null && items.tag != \"alpha\""},
		{"(i.cat_id = 1 OR i.score >= 25)", "(items.cat_id == 1 || items.score >= 25)"},
		{"COALESCE(i.score, 0) + 5 >= 10", "(coalesce items.score 0) + 5 >= 10"},
	}[int(b[1])%5]

	thresh := int(int8(b[2]))
	lim := 1 + (int(b[3]) % 6)

	switch b[0] % 5 {
	case 0: // Filter + derive + ordered tie-break + take
		sqFmt := "SELECT i.id, COALESCE(i.score, -1) + 2, CASE WHEN i.tag IS NULL " +
			"THEN 'none' ELSE i.tag END FROM items i WHERE %s ORDER BY i.id ASC LIMIT %d"
		prqlFmt := "from items | filter %s | derive { adj = (coalesce items.score (-1)) + 2, " +
			"label = case [ items.tag == null => \"none\", true => items.tag ] } | " +
			"sort { items.id } | take %d | select { items.id, adj, label }"
		return fmt.Sprintf(sqFmt, pred.sq, lim), fmt.Sprintf(prqlFmt, pred.prql, lim), true
	case 1: // Join + filter + sort
		sqFmt := "SELECT c.label, i.id, COALESCE(i.score, 0) FROM cats c " +
			"JOIN items i ON c.id = i.cat_id WHERE %s ORDER BY i.id DESC LIMIT %d"
		prqlFmt := "from cats | join items (cats.id == items.cat_id) | filter %s | " +
			"derive { sc = coalesce items.score 0 } | sort { -items.id } | take %d | select { cats.label, items.id, sc }"
		return fmt.Sprintf(sqFmt, pred.sq, lim), fmt.Sprintf(prqlFmt, pred.prql, lim), true
	case 2: // Left join + aggregate
		sq := "SELECT c.id, COUNT(i.id), COALESCE(SUM(i.score), 0), COALESCE(MAX(i.score), -999) " +
			"FROM cats c LEFT JOIN items i ON c.id = i.cat_id GROUP BY c.id"
		prql := "from cats | join side:left items (cats.id == items.cat_id) | group { cats.id } " +
			"(aggregate { cnt = count items.id, tot = coalesce (sum items.score) 0, mx = coalesce (max items.score) (-999) })"
		return sq, prql, false
	case 3: // Dynamic numeric filter + string concat/coalesce via f-string
		sqFmt := "SELECT id, tag || ':' || COALESCE(score, 0) FROM items " +
			"WHERE COALESCE(score, 0) >= %d AND tag IS NOT NULL ORDER BY id ASC"
		prqlFmt := "from items | filter (coalesce score 0) >= %d && tag != null | " +
			`derive { s = f"{tag}:{coalesce score 0}" } | sort { id } | select { id, s }`
		return fmt.Sprintf(sqFmt, thresh%20), fmt.Sprintf(prqlFmt, thresh%20), true
	default: // Semi-join equivalence filtered by pred
		sqFmt := "SELECT c.id, c.label FROM cats c WHERE EXISTS " +
			"(SELECT 1 FROM items i WHERE i.cat_id = c.id AND %s) ORDER BY c.id LIMIT %d"
		prqlFmt := "from cats | join side:semi items = (from items | filter %s) " +
			"(cats.id == items.cat_id) | sort { cats.id } | take %d | select { cats.id, cats.label }"
		return fmt.Sprintf(sqFmt, pred.sq, lim), fmt.Sprintf(prqlFmt, pred.prql, lim), true
	}
}

func orderedSQLRows(ctx context.Context, db *sql.DB, query string) (string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	return formatRowsInOrderSQL(rows)
}

func formatRowsInOrderSQL(rows *sql.Rows) (string, error) {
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
	return strings.Join(lines, "\n"), rows.Err()
}

func orderedNativeRows(ctx context.Context, db *ghala.DB, query string) (string, error) {
	rows, err := db.Query(ctx, query)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	cols := rows.Columns()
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
	return strings.Join(lines, "\n"), rows.Err()
}
