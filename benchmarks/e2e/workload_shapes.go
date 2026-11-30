package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

func shapesWorkload(stations []station) []benchCase {
	ensureShapesTables := func(ctx context.Context, db *sql.DB, engine string) error {
		if isSQLiteDialect(engine) {
			var cnt int
			if err := db.QueryRowContext(
				ctx,
				`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='bench_shapes'`,
			).Scan(&cnt); err == nil && cnt > 0 {
				return nil
			}
			if _, err := db.ExecContext(ctx, `
CREATE TABLE bench_shapes_ref (
  country TEXT PRIMARY KEY,
  weight INTEGER NOT NULL
);
CREATE TABLE bench_shapes (
  id INTEGER PRIMARY KEY,
  country TEXT NOT NULL,
  clickcount INTEGER NOT NULL,
  opt_tag TEXT,
  opt_note TEXT,
  c1 TEXT NOT NULL,
  c2 TEXT NOT NULL,
  c3 TEXT NOT NULL,
  c4 TEXT NOT NULL,
  c5 INTEGER NOT NULL,
  c6 INTEGER NOT NULL,
  note TEXT NOT NULL
);
CREATE INDEX idx_shapes_country_click ON bench_shapes(country, clickcount);
CREATE INDEX idx_shapes_opt_tag ON bench_shapes(opt_tag);
`); err != nil {
				return err
			}
		} else {
			var cnt int64
			if err := db.QueryRowContext(
				ctx,
				`from information_schema.tables | filter table_name == "bench_shapes" | aggregate { n = count }`,
			).Scan(&cnt); err == nil && cnt > 0 {
				return nil
			}
			if _, err := db.ExecContext(ctx, `
create table bench_shapes_ref {
  country = text primary_key,
  weight = int not_null
}
create table bench_shapes {
  id = int primary_key,
  country = text not_null,
  clickcount = int not_null,
  opt_tag = text,
  opt_note = text,
  c1 = text not_null,
  c2 = text not_null,
  c3 = text not_null,
  c4 = text not_null,
  c5 = int not_null,
  c6 = int not_null,
  note = text not_null
}
create index idx_shapes_country_click on bench_shapes { country, clickcount }
create index idx_shapes_opt_tag on bench_shapes { opt_tag }
`); err != nil {
				return err
			}
		}

		// Populate bench_shapes_ref for unique countries from stations.
		seenCountries := make(map[string]struct{}, 16)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		w := 10
		for _, s := range stations {
			if _, dup := seenCountries[s.Country]; dup {
				continue
			}
			seenCountries[s.Country] = struct{}{}
			q := `insert bench_shapes_ref [ { country = $1, weight = $2 } ]`
			if isSQLiteDialect(engine) {
				q = `INSERT INTO bench_shapes_ref (country, weight) VALUES (?, ?)`
			}
			if _, err := tx.ExecContext(ctx, q, s.Country, w); err != nil {
				return err
			}
			w += 15
		}

		for start := 0; start < len(stations); start += 150 {
			end := min(start+150, len(stations))
			var sb strings.Builder
			args := make([]any, 0, (end-start)*12)
			if isSQLiteDialect(engine) {
				sb.WriteString(
					`INSERT INTO bench_shapes (id, country, clickcount, opt_tag, opt_note, c1, c2, c3, c4, c5, c6, note) VALUES `,
				)
				for j := start; j < end; j++ {
					if j > start {
						sb.WriteByte(',')
					}
					s := stations[j]
					var optTag, optNote any
					if j%10 < 3 {
						optTag = s.Language
						optNote = fmt.Sprintf("note-%d", j)
					}
					sb.WriteString(`(?,?,?,?,?,?,?,?,?,?,?,?)`)
					args = append(args,
						j+1, s.Country, s.ClickCount, optTag, optNote,
						"pad1-"+s.Country, "pad2-"+s.Language, s.Codec, s.CountryCode,
						s.Votes, s.Bitrate, s.Name,
					)
				}
			} else {
				sb.WriteString(`insert bench_shapes [ `)
				for j := start; j < end; j++ {
					if j > start {
						sb.WriteByte(',')
					}
					s := stations[j]
					var optTag, optNote any
					if j%10 < 3 {
						optTag = s.Language
						optNote = fmt.Sprintf("note-%d", j)
					}
					p := len(args)
					fmt.Fprintf(
						&sb,
						`{ id = $%d, country = $%d, clickcount = $%d, opt_tag = $%d, opt_note = $%d, c1 = $%d, c2 = $%d, c3 = $%d, c4 = $%d, c5 = $%d, c6 = $%d, note = $%d }`,
						p+1,
						p+2,
						p+3,
						p+4,
						p+5,
						p+6,
						p+7,
						p+8,
						p+9,
						p+10,
						p+11,
						p+12,
					)
					args = append(args,
						j+1, s.Country, s.ClickCount, optTag, optNote,
						"pad1-"+s.Country, "pad2-"+s.Language, s.Codec, s.CountryCode,
						s.Votes, s.Bitrate, s.Name,
					)
				}
				sb.WriteString(` ]`)
			}
			if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
				return err
			}
		}
		return tx.Commit()
	}

	countryAt := func(i int) string { return stations[i%len(stations)].Country }

	return []benchCase{
		{
			name: "shape_composite_range_sort", kind: kLookup,
			reset: ensureShapesTables,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(
					ctx,
					db,
					engine,
					`SELECT id, clickcount, note FROM bench_shapes WHERE country = ? AND clickcount >= ? AND clickcount <= ? ORDER BY clickcount, id LIMIT 50`,
					`from bench_shapes | filter country == $1 && clickcount >= $2 && clickcount <= $3 | sort { clickcount, id } | take 50 | select { id, clickcount, note }`,
					countryAt(i),
					2000,
					6000,
				)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(
						engine,
						`SELECT id, clickcount, note FROM bench_shapes WHERE country = ? AND clickcount >= ? AND clickcount <= ? ORDER BY clickcount, id LIMIT 50`,
						`from bench_shapes | filter country == $1 && clickcount >= $2 && clickcount <= $3 | sort { clickcount, id } | take 50 | select { id, clickcount, note }`,
					),
					[]any{countryAt(0), 2000, 6000}
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := ensureShapesTables(ctx, db, engine); err != nil {
					return "", err
				}
				return canonicalQuery(
					ctx,
					db,
					engine,
					`SELECT id, clickcount, note FROM bench_shapes WHERE country = ? AND clickcount >= ? AND clickcount <= ? ORDER BY clickcount, id LIMIT 50`,
					`from bench_shapes | filter country == $1 && clickcount >= $2 && clickcount <= $3 | sort { clickcount, id } | take 50 | select { id, clickcount, note }`,
					countryAt(0),
					2000,
					6000,
				)
			},
		},
		{
			name: "shape_null_heavy_filter_join", kind: kAggregate,
			reset: ensureShapesTables,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(
					ctx,
					db,
					engine,
					`SELECT r.country, COUNT(*), SUM(b.c5) FROM bench_shapes b JOIN bench_shapes_ref r ON b.country = r.country WHERE b.opt_tag IS NOT NULL GROUP BY r.country ORDER BY r.country`,
					`from bench_shapes | filter opt_tag != null | join bench_shapes_ref (==country) | derive { grp_country = bench_shapes_ref.country } | group { grp_country } (aggregate { cnt = count, tot = sum bench_shapes.c5 }) | sort { grp_country }`,
				)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(
					engine,
					`SELECT r.country, COUNT(*), SUM(b.c5) FROM bench_shapes b JOIN bench_shapes_ref r ON b.country = r.country WHERE b.opt_tag IS NOT NULL GROUP BY r.country ORDER BY r.country`,
					`from bench_shapes | filter opt_tag != null | join bench_shapes_ref (==country) | derive { grp_country = bench_shapes_ref.country } | group { grp_country } (aggregate { cnt = count, tot = sum bench_shapes.c5 }) | sort { grp_country }`,
				), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := ensureShapesTables(ctx, db, engine); err != nil {
					return "", err
				}
				return canonicalQuery(
					ctx,
					db,
					engine,
					`SELECT r.country, COUNT(*), SUM(b.c5) FROM bench_shapes b JOIN bench_shapes_ref r ON b.country = r.country WHERE b.opt_tag IS NOT NULL GROUP BY r.country ORDER BY r.country`,
					`from bench_shapes | filter opt_tag != null | join bench_shapes_ref (==country) | derive { grp_country = bench_shapes_ref.country } | group { grp_country } (aggregate { cnt = count, tot = sum bench_shapes.c5 }) | sort { grp_country }`,
				)
			},
		},
		{
			name: "shape_correlated_exists_cte", kind: kAggregate,
			reset: ensureShapesTables,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(
					ctx,
					db,
					engine,
					`WITH heavy_refs AS (SELECT country FROM bench_shapes_ref WHERE weight >= 40), popped AS (SELECT country FROM bench_shapes WHERE opt_tag IS NOT NULL GROUP BY country HAVING COUNT(*) > 5) SELECT b.id, b.country, b.c5 FROM bench_shapes b WHERE EXISTS (SELECT 1 FROM heavy_refs h JOIN popped p ON h.country = p.country WHERE h.country = b.country) AND b.clickcount >= 8000 ORDER BY b.id LIMIT 50`,
					"let heavy_refs = (from bench_shapes_ref | filter weight >= 40 | select { country })\nlet popped = (from bench_shapes | filter opt_tag != null | group {country} (aggregate { c = count }) | filter c > 5 | select { country })\nlet qualifying = (from heavy_refs | join popped (==country) | select { country = heavy_refs.country })\nfrom bench_shapes | filter clickcount >= 8000 | join qualifying (==country) | sort { id } | take 50 | select { id = bench_shapes.id, country = bench_shapes.country, c5 = bench_shapes.c5 }",
				)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(
					engine,
					`WITH heavy_refs AS (SELECT country FROM bench_shapes_ref WHERE weight >= 40), popped AS (SELECT country FROM bench_shapes WHERE opt_tag IS NOT NULL GROUP BY country HAVING COUNT(*) > 5) SELECT b.id, b.country, b.c5 FROM bench_shapes b WHERE EXISTS (SELECT 1 FROM heavy_refs h JOIN popped p ON h.country = p.country WHERE h.country = b.country) AND b.clickcount >= 8000 ORDER BY b.id LIMIT 50`,
					"let heavy_refs = (from bench_shapes_ref | filter weight >= 40 | select { country })\nlet popped = (from bench_shapes | filter opt_tag != null | group {country} (aggregate { c = count }) | filter c > 5 | select { country })\nlet qualifying = (from heavy_refs | join popped (==country) | select { country = heavy_refs.country })\nfrom bench_shapes | filter clickcount >= 8000 | join qualifying (==country) | sort { id } | take 50 | select { id = bench_shapes.id, country = bench_shapes.country, c5 = bench_shapes.c5 }",
				), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := ensureShapesTables(ctx, db, engine); err != nil {
					return "", err
				}
				return canonicalQuery(
					ctx,
					db,
					engine,
					`WITH heavy_refs AS (SELECT country FROM bench_shapes_ref WHERE weight >= 40), popped AS (SELECT country FROM bench_shapes WHERE opt_tag IS NOT NULL GROUP BY country HAVING COUNT(*) > 5) SELECT b.id, b.country, b.c5 FROM bench_shapes b WHERE EXISTS (SELECT 1 FROM heavy_refs h JOIN popped p ON h.country = p.country WHERE h.country = b.country) AND b.clickcount >= 8000 ORDER BY b.id LIMIT 50`,
					"let heavy_refs = (from bench_shapes_ref | filter weight >= 40 | select { country })\nlet popped = (from bench_shapes | filter opt_tag != null | group {country} (aggregate { c = count }) | filter c > 5 | select { country })\nlet qualifying = (from heavy_refs | join popped (==country) | select { country = heavy_refs.country })\nfrom bench_shapes | filter clickcount >= 8000 | join qualifying (==country) | sort { id } | take 50 | select { id = bench_shapes.id, country = bench_shapes.country, c5 = bench_shapes.c5 }",
				)
			},
		},
		{
			name: "shape_wide_update_non_indexed", kind: kLookup,
			reset: ensureShapesTables,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				id := (i % len(stations)) + 1
				return execQuery(ctx, db, engine,
					`UPDATE bench_shapes SET c5 = ? WHERE id = ?`,
					`from bench_shapes | filter id == $2 | update { c5 = $1 }`,
					i+1000, id)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := ensureShapesTables(ctx, db, engine); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine,
					`UPDATE bench_shapes SET c5 = ? WHERE id = ?`,
					`from bench_shapes | filter id == $2 | update { c5 = $1 }`,
					99999, 1); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT id, c5 FROM bench_shapes WHERE id = 1`,
					`from bench_shapes | filter id == 1 | select { id, c5 }`)
			},
		},
		{
			name: "shape_wide_update_indexed", kind: kLookup,
			reset: ensureShapesTables,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				id := (i % len(stations)) + 1
				return execQuery(ctx, db, engine,
					`UPDATE bench_shapes SET clickcount = ? WHERE id = ?`,
					`from bench_shapes | filter id == $2 | update { clickcount = $1 }`,
					(i%9000)+1, id)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := ensureShapesTables(ctx, db, engine); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine,
					`UPDATE bench_shapes SET clickcount = ? WHERE id = ?`,
					`from bench_shapes | filter id == $2 | update { clickcount = $1 }`,
					7777, 1); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT id, clickcount FROM bench_shapes WHERE id = 1`,
					`from bench_shapes | filter id == 1 | select { id, clickcount }`)
			},
		},
	}
}
