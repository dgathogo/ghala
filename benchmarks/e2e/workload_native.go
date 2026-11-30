package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	zenith "github.com/dgathogo/zenithdb"
)

type richGeoStruct struct {
	Lat float64 `zenithdb:"lat"`
	Lon float64 `zenithdb:"lon"`
}

type richRowStruct struct {
	ID   int64         `zenithdb:"id"`
	Tier any           `zenithdb:"tier"`
	Loc  richGeoStruct `zenithdb:"loc"`
}

func nativeWorkload(stations []station) []benchCase {
	const csvRows = 1000
	var (
		csvDir  string
		csvPath string
	)

	writeTempCSV := func() error {
		if csvPath != "" {
			return nil
		}
		dir, err := os.MkdirTemp("", "zenith-e2e-csv-")
		if err != nil {
			return err
		}
		csvDir = dir
		csvPath = filepath.Join(dir, "stations_sample.csv")
		f, err := os.Create(csvPath)
		if err != nil {
			return err
		}
		w := csv.NewWriter(f)
		if err := w.Write([]string{"stationuuid", "name", "country", "votes"}); err != nil {
			_ = f.Close()
			return err
		}
		limit := min(csvRows, len(stations))
		for i := range limit {
			s := stations[i]
			if err := w.Write([]string{s.UUID, s.Name, s.Country, strconv.Itoa(s.Votes)}); err != nil {
				_ = f.Close()
				return err
			}
		}
		w.Flush()
		if err := w.Error(); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}

	importCSVSQLite := func(ctx context.Context, db *sql.DB) error {
		f, err := os.Open(csvPath)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		recs, err := csv.NewReader(f).ReadAll()
		if err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx,
			`CREATE TABLE bench_csv (stationuuid TEXT, name TEXT, country TEXT, votes INTEGER)`,
		); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO bench_csv (stationuuid, name, country, votes) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, rec := range recs[1:] {
			if _, err := stmt.ExecContext(ctx, rec[0], rec[1], rec[2], rec[3]); err != nil {
				return err
			}
		}
		return tx.Commit()
	}

	dropCSVTable := func(ctx context.Context, db *sql.DB, engine string) error {
		if isSQLiteDialect(engine) {
			_, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS bench_csv`)
			return err
		}
		_, _ = db.ExecContext(ctx, `drop table bench_csv`)
		return nil
	}

	seedPopulatedDDL := func(ctx context.Context, db *sql.DB, engine, dropIdx string) error {
		if isSQLiteDialect(engine) {
			if dropIdx != "" {
				_, _ = db.ExecContext(ctx, "DROP INDEX IF EXISTS "+dropIdx)
			}
			var cnt int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='bench_ddl_pop'`).
				Scan(&cnt); err == nil &&
				cnt > 0 {
				return nil
			}
			_, err := db.ExecContext(ctx, `
CREATE TABLE bench_ddl_pop AS SELECT stationuuid, name, country, tags, clickcount FROM stations;
`)
			return err
		}
		if dropIdx != "" {
			_, _ = db.ExecContext(ctx, "drop index "+dropIdx)
		}
		var n int64
		if err := db.QueryRowContext(ctx, `from information_schema.tables | filter table_name == "bench_ddl_pop" | aggregate { c = count }`).
			Scan(&n); err == nil &&
			n > 0 {
			return nil
		}
		if _, err := db.ExecContext(ctx, `
create table bench_ddl_pop {
  stationuuid = text primary_key,
  name = text not_null,
  country = text not_null,
  tags = text not_null,
  clickcount = int not_null
}
`); err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for start := 0; start < len(stations); start += loadBatch {
			end := min(start+loadBatch, len(stations))
			args := make([]any, 0, (end-start)*5)
			var q strings.Builder
			q.WriteString(`insert bench_ddl_pop [ `)
			for j := start; j < end; j++ {
				if j > start {
					q.WriteByte(',')
				}
				p := len(args)
				fmt.Fprintf(&q, `{ stationuuid = $%d, name = $%d, country = $%d, tags = $%d, clickcount = $%d }`,
					p+1, p+2, p+3, p+4, p+5)
				s := stations[j]
				args = append(args, s.UUID, s.Name, s.Country, s.Tags, s.ClickCount)
			}
			q.WriteString(` ]`)
			if _, err := tx.ExecContext(ctx, q.String(), args...); err != nil {
				return err
			}
		}
		return tx.Commit()
	}

	return []benchCase{
		{
			name: "csv_import_bulk", kind: kFeature,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return writeTempCSV()
			},
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				return dropCSVTable(ctx, db, engine)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				if isSQLiteDialect(engine) {
					return importCSVSQLite(ctx, db)
				}
				_, err := db.ExecContext(ctx, fmt.Sprintf(`create table bench_csv from_csv "%s"`, csvPath))
				return err
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := writeTempCSV(); err != nil {
					return "", err
				}
				if err := dropCSVTable(ctx, db, engine); err != nil {
					return "", err
				}
				if isSQLiteDialect(engine) {
					if err := importCSVSQLite(ctx, db); err != nil {
						return "", err
					}
				} else {
					if _, err := db.ExecContext(
						ctx,
						fmt.Sprintf(`create table bench_csv from_csv "%s"`, csvPath),
					); err != nil {
						return "", err
					}
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, name, country, votes FROM bench_csv ORDER BY stationuuid LIMIT 50`,
					`from bench_csv | sort {stationuuid} | take 50 | select { stationuuid, name, country, votes }`)
			},
			cleanup: func() {
				if csvDir != "" {
					_ = os.RemoveAll(csvDir)
					csvDir = ""
					csvPath = ""
				}
			},
		},
		{
			name: "scan_struct_composite_enum", kind: kFeature, zenithOnly: true,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedRichTypes(ctx, db)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				rows, err := db.QueryContext(ctx,
					`from bench_rich | select { id, tier, loc.lat, loc.lon }`)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				var dst richRowStruct
				for rows.Next() {
					if err := zenith.ScanStruct(rows, &dst); err != nil {
						return err
					}
				}
				return rows.Err()
			},
		},
		{
			name: "scan_flat_composite_enum", kind: kFeature, zenithOnly: true,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedRichTypes(ctx, db)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				rows, err := db.QueryContext(ctx,
					`from bench_rich | select { id, tier, loc.lat, loc.lon }`)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				var (
					id       int64
					tier     any
					lat, lon float64
				)
				for rows.Next() {
					if err := rows.Scan(&id, &tier, &lat, &lon); err != nil {
						return err
					}
				}
				return rows.Err()
			},
		},
		{
			name: "ddl_create_index_populated", kind: kFeature,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedPopulatedDDL(ctx, db, engine, "idx_ddl_pop_country")
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				if isSQLiteDialect(engine) {
					_, err := db.ExecContext(ctx, `CREATE INDEX idx_ddl_pop_country ON bench_ddl_pop(country)`)
					return err
				}
				_, err := db.ExecContext(ctx, `create index idx_ddl_pop_country on bench_ddl_pop { country }`)
				return err
			},
		},
		{
			name: "ddl_create_fts_populated", kind: kFeature, zenithOnly: true,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedPopulatedDDL(ctx, db, engine, "idx_ddl_pop_fts")
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				_, err := db.ExecContext(ctx, `create text index idx_ddl_pop_fts on bench_ddl_pop { name, tags }`)
				return err
			},
		},
		{
			name: "ddl_alter_table_add_drop", kind: kFeature,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				if isSQLiteDialect(engine) {
					_, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS bench_ddl_alter`)
					_, err := db.ExecContext(ctx, `CREATE TABLE bench_ddl_alter (id INTEGER PRIMARY KEY, a TEXT)`)
					return err
				}
				_, _ = db.ExecContext(ctx, `drop table bench_ddl_alter`)
				_, err := db.ExecContext(ctx, `create table bench_ddl_alter { id = int primary_key, a = text }`)
				return err
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				if isSQLiteDialect(engine) {
					if _, err := db.ExecContext(ctx, `ALTER TABLE bench_ddl_alter ADD COLUMN extra TEXT`); err != nil {
						return err
					}
					_, err := db.ExecContext(ctx, `ALTER TABLE bench_ddl_alter DROP COLUMN extra`)
					return err
				}
				if _, err := db.ExecContext(ctx, `alter table bench_ddl_alter add extra = text`); err != nil {
					return err
				}
				_, err := db.ExecContext(ctx, `alter table bench_ddl_alter drop extra`)
				return err
			},
		},
		{
			name: "telemetry_query_overhead", kind: kFeature, zenithOnly: true,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, "",
					`from information_schema.telemetry | select { metric_name, value }`)
			},
		},
	}
}
