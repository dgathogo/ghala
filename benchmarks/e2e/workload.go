package main

import (
	"context"
	"database/sql"
	"fmt"
)

// kind groups a case by the shape of the work it exercises: point lookups and
// single-row writes, scans and projections, and aggregates and joins. The
// lookup/write group is the primary gate; the scan group is the
// allocation-reduction target; the aggregate group is measured so the work on
// the other two does not regress it.
type kind int

const (
	kLookup kind = iota
	kScan
	kAggregate
)

func (k kind) String() string {
	switch k {
	case kLookup:
		return "lookup"
	case kScan:
		return "scan"
	default:
		return "aggregate"
	}
}

// benchCase is one named workload query.
type benchCase struct {
	name string
	kind kind
	// reset, when non-nil, runs once before the measurement loop to put the
	// case's tables into a known state.
	reset func(ctx context.Context, db *sql.DB, engine string) error
	// resetEach, when non-nil, runs before every iteration (untimed) so a case
	// that mutates committed state starts each iteration from the same state.
	// Without it, a case that inserts rows measures a table that grows across
	// iterations.
	resetEach func(ctx context.Context, db *sql.DB, engine string) error
	// run executes the case once. i is the iteration index, so a case can vary
	// its parameter and avoid measuring one cached lookup.
	run func(ctx context.Context, db *sql.DB, engine string, i int) error
	// verify, when non-nil, returns a canonical rendering of the case's result
	// for the differential check against SQLite.
	verify func(ctx context.Context, db *sql.DB, engine string) (string, error)
}

// workload builds the query catalog over the loaded dataset.
func workload(stations []station) []benchCase {
	n := len(stations)
	uuidAt := func(i int) string { return stations[i%n].UUID }
	countryAt := func(i int) string { return stations[i%n].Country }

	return []benchCase{
		// --- Lookups & writes: the primary gate -----------------------------
		{
			name: "pk_point", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT stationuuid, name FROM stations WHERE stationuuid = ?`,
					`from stations | filter stationuuid == $1 | select { stationuuid, name }`,
					uuidAt(i))
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, name FROM stations WHERE stationuuid = ?`,
					`from stations | filter stationuuid == $1 | select { stationuuid, name }`,
					stations[0].UUID)
			},
		},
		{
			name: "unique_point", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT stationuuid FROM history WHERE stationuuid = ?`,
					`from history | filter stationuuid == $1 | select { stationuuid }`,
					uuidAt(i))
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid FROM history WHERE stationuuid = ?`,
					`from history | filter stationuuid == $1 | select { stationuuid }`,
					stations[0].UUID)
			},
		},
		{
			name: "index_range", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT stationuuid FROM stations WHERE country = ? LIMIT 20`,
					`from stations | filter country == $1 | select { stationuuid } | take 20`,
					countryAt(i))
			},
			// verify orders explicitly: LIMIT/take without an order is
			// non-deterministic, so the two engines would return different
			// subsets of the same size.
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid FROM stations WHERE country = ? ORDER BY stationuuid LIMIT 20`,
					`from stations | filter country == $1 | select { stationuuid } | sort {stationuuid} | take 20`,
					stations[0].Country)
			},
		},
		{
			name: "insert_one", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch`, `from bench_scratch | delete`)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return execQuery(ctx, db, engine,
					`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
					`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`,
					uuidAt(i), i)
			},
		},
		{
			name: "update_one", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedScratch(ctx, db, engine, 1000)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, pick(engine,
					`UPDATE bench_scratch SET n = ? WHERE id = ?`,
					`from bench_scratch | filter id == $1 | update { n = $2 }`,
				), updateArgs(engine, i)...); err != nil {
					return err
				}
				return tx.Rollback()
			},
		},
		{
			name: "delete_one", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedScratch(ctx, db, engine, 1000)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, pick(engine,
					`DELETE FROM bench_scratch WHERE id = ?`,
					`from bench_scratch | filter id == $1 | delete`,
				), int64(i%1000+1)); err != nil {
					return err
				}
				return tx.Rollback()
			},
		},
		{
			name: "batch_insert", kind: kLookup,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				return execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch`, `from bench_scratch | delete`)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return batchInsert(ctx, db, engine, stations, 1000)
			},
		},
		{
			name: "commit_latency", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch`, `from bench_scratch | delete`)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, pick(engine,
					`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
					`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`,
				), uuidAt(i), i); err != nil {
					_ = tx.Rollback()
					return err
				}
				return tx.Commit()
			},
		},

		// --- Scans & projections: the allocation target ---------------------
		{
			name: "scan_small", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT * FROM stations LIMIT 1000`,
					`from stations | take 1000`)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 1000`,
					`from stations | select { stationuuid } | sort {stationuuid} | take 1000`)
			},
		},
		{
			name: "scan_wide", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT * FROM stations`, `from stations`)
			},
		},
		{
			name: "scan_projected", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT name FROM stations LIMIT 1000`,
					`from stations | select { name } | take 1000`)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT name FROM stations ORDER BY name LIMIT 1000`,
					`from stations | select { name } | sort {name} | take 1000`)
			},
		},
		{
			name: "filter_selective", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT stationuuid FROM stations WHERE clickcount > 9900`,
					`from stations | filter clickcount > 9900 | select { stationuuid }`)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid FROM stations WHERE clickcount > 9900`,
					`from stations | filter clickcount > 9900 | select { stationuuid }`)
			},
		},

		// --- Aggregates & joins: measured, not a target ---------------------
		{
			name: "facet_tags", kind: kAggregate,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT tag, COUNT(*) FROM station_tags GROUP BY tag ORDER BY COUNT(*) DESC, tag ASC LIMIT 200`,
					`from station_tags | group {tag} (aggregate {n = count}) | sort {-n, tag} | take 200`)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT tag, COUNT(*) FROM station_tags GROUP BY tag`,
					`from station_tags | group {tag} (aggregate {n = count})`)
			},
		},
		{
			name: "count_distinct_pk", kind: kAggregate,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT COUNT(DISTINCT stationuuid) FROM stations`,
					`from stations | aggregate {n = count_distinct stationuuid}`)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT COUNT(DISTINCT stationuuid) FROM stations`,
					`from stations | aggregate {n = count_distinct stationuuid}`)
			},
		},
		{
			name: "hash_join", kind: kAggregate,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(
					ctx,
					db,
					engine,
					`SELECT COUNT(*) FROM (SELECT stationuuid FROM stations LIMIT 50) s
					 JOIN station_tags t ON s.stationuuid = t.stationuuid`,
					`from stations | take 50 | join station_tags (stationuuid == station_tags.stationuuid) | aggregate {n = count}`,
				)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(
					ctx,
					db,
					engine,
					`SELECT COUNT(*) FROM (SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 50) s
					 JOIN station_tags t ON s.stationuuid = t.stationuuid`,
					`from stations | sort {stationuuid} | take 50 | join station_tags (stationuuid == station_tags.stationuuid) | aggregate {n = count}`,
				)
			},
		},
	}
}

// updateArgs returns the arguments for update_one in the engine's parameter
// order: SQLite binds (value, id); PRQL binds (id, value).
func updateArgs(engine string, i int) []any {
	if engine == "zenith" {
		return []any{int64(i%1000 + 1), int64(i)}
	}
	return []any{int64(i), int64(i%1000 + 1)}
}

// seedScratch fills bench_scratch with rows so the update and delete cases have
// something to touch. It is idempotent: it clears the table first.
func seedScratch(ctx context.Context, db *sql.DB, engine string, rows int) error {
	if err := execQuery(ctx, db, engine,
		`DELETE FROM bench_scratch`, `from bench_scratch | delete`); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, pick(engine,
		`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
		`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`))
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for i := range rows {
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("scratch-%06d", i), i); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// batchInsert inserts n stations into bench_scratch in one transaction.
func batchInsert(
	ctx context.Context, db *sql.DB, engine string, stations []station, n int,
) error {
	if n > len(stations) {
		n = len(stations)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, pick(engine,
		`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
		`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`))
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for i := range n {
		if _, err := stmt.ExecContext(ctx, stations[i].UUID, i); err != nil {
			return err
		}
	}
	return tx.Commit()
}
