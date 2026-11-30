package main

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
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
	kFeature
)

func (k kind) String() string {
	switch k {
	case kLookup:
		return "lookup"
	case kScan:
		return "scan"
	case kAggregate:
		return "aggregate"
	default:
		return "feature"
	}
}

// benchCase is one named workload query.
type benchCase struct {
	name string
	kind kind
	// zenithOnly marks workloads covering ZenithDB-specific features (FTS, rich
	// types, WAL recovery/checkpoint/backup, cold cache misses).
	zenithOnly bool
	// reset, when non-nil, runs once before the measurement loop to put the
	// case's tables into a known state.
	reset func(ctx context.Context, db *sql.DB, engine string) error
	// resetEach, when non-nil, runs before every iteration (untimed and outside
	// allocation measurement) so a case that mutates committed state starts each
	// iteration from the same state.
	resetEach func(ctx context.Context, db *sql.DB, engine string) error
	// resetEvery, when > 0, runs reset every resetEvery iterations (untimed and
	// outside allocation measurement) so append-heavy workloads stay bounded.
	resetEvery int
	// cleanup, when non-nil, runs once after measurement finishes to release any
	// auxiliary handles or temporary directories owned by the case.
	cleanup func()
	// run executes the case once. i is the iteration index, so a case can vary
	// its parameter and avoid measuring one cached lookup.
	run func(ctx context.Context, db *sql.DB, engine string, i int) error
	// explain, when non-nil, returns the engine's plan query and its arguments
	// for the -explain report. Only read cases define it: `explain analyze`
	// applies to pipelines, not to DML statements.
	explain func(engine string) (string, []any)
	// verify, when non-nil, returns a canonical rendering of the case's result
	// for the differential check against SQLite.
	verify func(ctx context.Context, db *sql.DB, engine string) (string, error)
}

// explainQuery returns the engine's plan query for a read case: `explain
// analyze` on zenith, which executes the pipeline and reports per-operator
// actuals, and `EXPLAIN QUERY PLAN` on sqlite.
func explainQuery(engine, sqliteSQL, zenithSQL string) string {
	if engine == "zenith" {
		return "explain analyze " + zenithSQL
	}
	return "EXPLAIN QUERY PLAN " + sqliteSQL
}

// workload builds the query catalog over the loaded dataset.
func workload(stations []station) []benchCase {
	n := len(stations)
	uuidAt := func(i int) string { return stations[i%n].UUID }
	countryAt := func(i int) string { return stations[i%n].Country }

	// Read queries, shared by the measurement and the -explain report so the two
	// cannot drift.
	const (
		pkSQLite    = `SELECT stationuuid, name FROM stations WHERE stationuuid = ?`
		pkZenith    = `from stations | filter stationuuid == $1 | select { stationuuid, name }`
		uniqSQLite  = `SELECT stationuuid FROM history WHERE stationuuid = ?`
		uniqZenith  = `from history | filter stationuuid == $1 | select { stationuuid }`
		rangeSQLite = `SELECT stationuuid FROM stations WHERE country = ? LIMIT 20`
		rangeZenith = `from stations | filter country == $1 | select { stationuuid } | take 20`
		smallSQLite = `SELECT * FROM stations LIMIT 1000`
		smallZenith = `from stations | take 1000`
		wideSQLite  = `SELECT * FROM stations`
		wideZenith  = `from stations`
		projSQLite  = `SELECT name FROM stations LIMIT 1000`
		projZenith  = `from stations | select { name } | take 1000`
		filtSQLite  = `SELECT stationuuid FROM stations WHERE clickcount > 9900`
		filtZenith  = `from stations | filter clickcount > 9900 | select { stationuuid }`
		facetSQLite = `SELECT tag, COUNT(*) FROM station_tags GROUP BY tag ORDER BY COUNT(*) DESC, tag ASC LIMIT 200`
		facetZenith = `from station_tags | group {tag} (aggregate {n = count}) | sort {-n, tag} | take 200`
		distSQLite  = `SELECT COUNT(DISTINCT stationuuid) FROM stations`
		distZenith  = `from stations | aggregate {n = count_distinct stationuuid}`
		joinSQLite  = `SELECT COUNT(*) FROM (SELECT stationuuid FROM stations LIMIT 50) s JOIN station_tags t ON s.stationuuid = t.stationuuid`
		joinZenith  = `from stations | take 50 | join station_tags (stationuuid == station_tags.stationuuid) | aggregate {n = count}`

		// Join-shape coverage (J7). join_left forces the NULL-extension path: the
		// residual `tag == 'jazz'` matches only some of the 50 outer stations, and a
		// left join must still emit one row for each, so the count is always 50.
		leftSQLite       = `SELECT COUNT(*) FROM (SELECT stationuuid FROM stations LIMIT 50) s LEFT JOIN station_tags t ON s.stationuuid = t.stationuuid AND t.tag = 'jazz'`
		leftZenith       = `from stations | take 50 | join side:left station_tags (stationuuid == station_tags.stationuuid && station_tags.tag == 'jazz') | aggregate {n = count}`
		compoundSQLite   = `SELECT COUNT(*) FROM (SELECT stationuuid FROM stations LIMIT 50) s JOIN station_tags t ON s.stationuuid = t.stationuuid AND t.tag = 'jazz'`
		compoundZenith   = `from stations | take 50 | join station_tags (stationuuid == station_tags.stationuuid && station_tags.tag == 'jazz') | aggregate {n = count}`
		multiSQLite      = `SELECT COUNT(*) FROM (SELECT stationuuid, tag FROM station_tags LIMIT 200) t1 JOIN station_tags t2 ON t1.stationuuid = t2.stationuuid AND t1.tag = t2.tag`
		multiZenith      = `from station_tags | take 200 | join other=station_tags (stationuuid == other.stationuuid && tag == other.tag) | aggregate {n = count}`
		rngJoinSQLite    = `SELECT COUNT(*) FROM (SELECT votes FROM stations LIMIT 2) s JOIN stations t ON s.votes < t.votes`
		rngJoinZenith    = `from stations | take 2 | join other=stations (votes < other.votes) | aggregate {n = count}`
		rngIdxJoinSQLite = `SELECT COUNT(*) FROM (SELECT clickcount FROM stations LIMIT 2) s JOIN stations t ON s.clickcount < t.clickcount`
		rngIdxJoinZenith = `from stations | take 2 | join other=stations (clickcount < other.clickcount) | aggregate {n = count}`
		filtJoinSQLite   = `SELECT COUNT(*) FROM stations s JOIN station_tags t ON s.stationuuid = t.stationuuid WHERE s.clickcount > 9900`
		filtJoinZenith   = `from stations | filter clickcount > 9900 | join station_tags (stationuuid == station_tags.stationuuid) | aggregate {n = count}`
		multiwaySQLite   = `SELECT COUNT(*) FROM (SELECT stationuuid FROM stations LIMIT 20) s JOIN station_tags t ON s.stationuuid = t.stationuuid JOIN stations s2 ON s.stationuuid = s2.stationuuid`
		multiwayZenith   = `from stations | take 20 | join station_tags (stationuuid == station_tags.stationuuid) | join other=stations (stationuuid == other.stationuuid) | aggregate {n = count}`
		crossSQLite      = `SELECT COUNT(*) FROM (SELECT stationuuid FROM stations LIMIT 4) s CROSS JOIN stations t`
		crossZenith      = `from stations | take 4 | join other=stations true | aggregate {n = count}`
	)

	// prepared holds one prepared statement per engine for prepared_repeat, so
	// the statement is prepared once and executed across iterations.
	var (
		prepMu    sync.Mutex
		prepStmts = map[string]*sql.Stmt{}
		updateIDs engineIDs
		deleteIDs engineIDs
	)
	prepareOnce := func(ctx context.Context, db *sql.DB, engine, sqliteSQL, zenithSQL string) (*sql.Stmt, error) {
		prepMu.Lock()
		defer prepMu.Unlock()
		if s, ok := prepStmts[engine]; ok {
			return s, nil
		}
		s, err := db.PrepareContext(ctx, pick(engine, sqliteSQL, zenithSQL))
		if err != nil {
			return nil, err
		}
		prepStmts[engine] = s
		return s, nil
	}

	cases := []benchCase{
		// --- Lookups & writes: the primary gate -----------------------------
		{
			name: "pk_point", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, pkSQLite, pkZenith, uuidAt(i))
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, pkSQLite, pkZenith), []any{stations[0].UUID}
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, pkSQLite, pkZenith, stations[0].UUID)
			},
		},
		{
			name: "unique_point", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, uniqSQLite, uniqZenith, uuidAt(i))
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, uniqSQLite, uniqZenith), []any{stations[0].UUID}
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, uniqSQLite, uniqZenith, stations[0].UUID)
			},
		},
		{
			// prepared_repeat executes one prepared statement across iterations,
			// the shape a real caller uses (prepare once, bind many).
			name: "prepared_repeat", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				stmt, err := prepareOnce(ctx, db, engine, pkSQLite, pkZenith)
				if err != nil {
					return err
				}
				rows, err := stmt.QueryContext(ctx, uuidAt(i))
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				return drainRows(rows)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, pkSQLite, pkZenith), []any{stations[0].UUID}
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, pkSQLite, pkZenith, stations[0].UUID)
			},
		},
		{
			name: "index_range", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, rangeSQLite, rangeZenith, countryAt(i))
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, rangeSQLite, rangeZenith), []any{stations[0].Country}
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
			name: "insert_one", kind: kLookup, resetEvery: 500,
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
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := execQuery(
					ctx,
					db,
					engine,
					`DELETE FROM bench_scratch`,
					`from bench_scratch | delete`,
				); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine,
					`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
					`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`,
					stations[0].UUID, 42); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
			},
		},
		{
			name: "update_one", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				ids, err := seedScratch(ctx, db, engine, 1000)
				if err != nil {
					return err
				}
				updateIDs.set(engine, ids)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				ids := updateIDs.get(engine)
				id := ids[i%len(ids)]
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := execExpectRows(ctx, tx, engine,
					`UPDATE bench_scratch SET n = ? WHERE id = ?`,
					`from bench_scratch | filter id == $1 | update { n = $2 }`,
					1,
					updateArgsForID(engine, id, int64(i+10000))...,
				); err != nil {
					return err
				}
				return tx.Rollback()
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if _, err := seedScratch(ctx, db, engine, 10); err != nil {
					return "", err
				}
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return "", err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, pick(engine,
					`UPDATE bench_scratch SET n = ? WHERE stationuuid = ?`,
					`from bench_scratch | filter stationuuid == $1 | update { n = $2 }`,
				), pickArgs(engine, "scratch-000000", int64(999))...); err != nil {
					return "", err
				}
				inTx, err := canonicalQuery(ctx, tx, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
				if err != nil {
					return "", err
				}
				if err := tx.Rollback(); err != nil {
					return "", err
				}
				after, err := canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
				if err != nil {
					return "", err
				}
				return inTx + "\n--\n" + after, nil
			},
		},
		{
			name: "delete_one", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				ids, err := seedScratch(ctx, db, engine, 1000)
				if err != nil {
					return err
				}
				deleteIDs.set(engine, ids)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				ids := deleteIDs.get(engine)
				id := ids[i%len(ids)]
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := execExpectRows(ctx, tx, engine,
					`DELETE FROM bench_scratch WHERE id = ?`,
					`from bench_scratch | filter id == $1 | delete`,
					1,
					id,
				); err != nil {
					return err
				}
				return tx.Rollback()
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if _, err := seedScratch(ctx, db, engine, 10); err != nil {
					return "", err
				}
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return "", err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, pick(engine,
					`DELETE FROM bench_scratch WHERE stationuuid = ?`,
					`from bench_scratch | filter stationuuid == $1 | delete`,
				), "scratch-000000"); err != nil {
					return "", err
				}
				inTx, err := canonicalQuery(ctx, tx, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
				if err != nil {
					return "", err
				}
				if err := tx.Rollback(); err != nil {
					return "", err
				}
				after, err := canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
				if err != nil {
					return "", err
				}
				return inTx + "\n--\n" + after, nil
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
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := execQuery(
					ctx,
					db,
					engine,
					`DELETE FROM bench_scratch`,
					`from bench_scratch | delete`,
				); err != nil {
					return "", err
				}
				if err := batchInsert(ctx, db, engine, stations, 100); err != nil {
					return "", err
				}
				return canonicalQuery(
					ctx,
					db,
					engine,
					`SELECT COUNT(*), MIN(stationuuid), MAX(stationuuid), SUM(n) FROM bench_scratch`,
					`from bench_scratch | aggregate { c = count, lo = min stationuuid, hi = max stationuuid, s = sum n }`,
				)
			},
		},
		{
			name: "commit_latency", kind: kLookup, resetEvery: 500,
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
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := execQuery(
					ctx,
					db,
					engine,
					`DELETE FROM bench_scratch`,
					`from bench_scratch | delete`,
				); err != nil {
					return "", err
				}
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return "", err
				}
				if _, err := tx.ExecContext(ctx, pick(engine,
					`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
					`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`,
				), stations[0].UUID, 77); err != nil {
					_ = tx.Rollback()
					return "", err
				}
				if err := tx.Commit(); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
			},
		},

		// --- Scans & projections: the allocation target ---------------------
		{
			name: "scan_small", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, smallSQLite, smallZenith)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, smallSQLite, smallZenith), nil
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
				return drainQuery(ctx, db, engine, wideSQLite, wideZenith)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, wideSQLite, wideZenith), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(
					ctx,
					db,
					engine,
					`SELECT stationuuid, name, url, url_resolved, homepage, favicon, tags, country, countrycode, language, codec, bitrate, votes, clickcount, clicktrend, lastcheckok FROM stations ORDER BY stationuuid LIMIT 500`,
					`from stations | select { stationuuid, name, url, url_resolved, homepage, favicon, tags, country, countrycode, language, codec, bitrate, votes, clickcount, clicktrend, lastcheckok } | sort {stationuuid} | take 500`,
				)
			},
		},
		{
			name: "scan_projected", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, projSQLite, projZenith)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, projSQLite, projZenith), nil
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
				return drainQuery(ctx, db, engine, filtSQLite, filtZenith)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, filtSQLite, filtZenith), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, filtSQLite, filtZenith)
			},
		},

		// --- Aggregates & joins: measured, not a target ---------------------
		{
			name: "facet_tags", kind: kAggregate,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, facetSQLite, facetZenith)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, facetSQLite, facetZenith), nil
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
				return drainQuery(ctx, db, engine, distSQLite, distZenith)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, distSQLite, distZenith), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, distSQLite, distZenith)
			},
		},
		{
			name: "hash_join", kind: kAggregate,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, joinSQLite, joinZenith)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, joinSQLite, joinZenith), nil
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
		joinShape(
			"join_left",
			leftSQLite,
			leftZenith,
			`SELECT COUNT(*) FROM (SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 50) s LEFT JOIN station_tags t ON s.stationuuid = t.stationuuid AND t.tag = 'jazz'`,
			`from stations | sort {stationuuid} | take 50 | join side:left station_tags (stationuuid == station_tags.stationuuid && station_tags.tag == 'jazz') | aggregate {n = count}`,
		),
		joinShape(
			"join_compound",
			compoundSQLite,
			compoundZenith,
			`SELECT COUNT(*) FROM (SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 50) s JOIN station_tags t ON s.stationuuid = t.stationuuid AND t.tag = 'jazz'`,
			`from stations | sort {stationuuid} | take 50 | join station_tags (stationuuid == station_tags.stationuuid && station_tags.tag == 'jazz') | aggregate {n = count}`,
		),
		joinShape(
			"join_multi_column",
			multiSQLite,
			multiZenith,
			`SELECT COUNT(*) FROM (SELECT stationuuid, tag FROM station_tags ORDER BY stationuuid, tag LIMIT 200) t1
			 JOIN station_tags t2 ON t1.stationuuid = t2.stationuuid AND t1.tag = t2.tag`,
			`from station_tags | sort {stationuuid, tag} | take 200 | join other=station_tags (stationuuid == other.stationuuid && tag == other.tag) | aggregate {n = count}`,
		),
		joinShape(
			"join_range",
			rngJoinSQLite,
			rngJoinZenith,
			`SELECT COUNT(*) FROM (SELECT votes FROM stations ORDER BY stationuuid LIMIT 2) s JOIN stations t ON s.votes < t.votes`,
			`from stations | sort {stationuuid} | take 2 | join other=stations (votes < other.votes) | aggregate {n = count}`,
		),
		joinShape(
			"join_range_indexed",
			rngIdxJoinSQLite,
			rngIdxJoinZenith,
			`SELECT COUNT(*) FROM (SELECT clickcount FROM stations ORDER BY stationuuid LIMIT 2) s JOIN stations t ON s.clickcount < t.clickcount`,
			`from stations | sort {stationuuid} | take 2 | join other=stations (clickcount < other.clickcount) | aggregate {n = count}`,
		),
		joinShape(
			"join_filtered_outer", filtJoinSQLite, filtJoinZenith,
			filtJoinSQLite, filtJoinZenith,
		),
		joinShape(
			"join_multiway",
			multiwaySQLite,
			multiwayZenith,
			`SELECT COUNT(*) FROM (SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 20) s JOIN station_tags t ON s.stationuuid = t.stationuuid JOIN stations s2 ON s.stationuuid = s2.stationuuid`,
			`from stations | sort {stationuuid} | take 20 | join station_tags (stationuuid == station_tags.stationuuid) | join other=stations (stationuuid == other.stationuuid) | aggregate {n = count}`,
		),
		joinShape(
			"join_cross",
			crossSQLite,
			crossZenith,
			`SELECT COUNT(*) FROM (SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 4) s CROSS JOIN stations t`,
			`from stations | sort {stationuuid} | take 4 | join other=stations true | aggregate {n = count}`,
		),
	}
	cases = append(cases, extendedWorkload(stations)...)
	cases = append(cases, opsWorkload(stations)...)
	cases = append(cases, nativeWorkload(stations)...)
	cases = append(cases, shapesWorkload(stations)...)
	return cases
}

func pickArgs(engine string, zenithFirst, sqliteFirst any) []any {
	if engine == "zenith" {
		return []any{zenithFirst, sqliteFirst}
	}
	return []any{sqliteFirst, zenithFirst}
}

// joinShape builds a measured join case from its run pair and its verify pair. The
// verify pair orders the outer side where the run pair does not: an unordered
// LIMIT/take makes the two engines pick different subsets, which would fail the
// differential check even when both joins are correct.
func joinShape(name, runSQLite, runZenith, verifySQLite, verifyZenith string) benchCase {
	return benchCase{
		name: name, kind: kAggregate,
		run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
			return drainQuery(ctx, db, engine, runSQLite, runZenith)
		},
		explain: func(engine string) (string, []any) {
			return explainQuery(engine, runSQLite, runZenith), nil
		},
		verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
			return canonicalQuery(ctx, db, engine, verifySQLite, verifyZenith)
		},
	}
}

type engineIDs struct {
	sqlite []int64
	zenith []int64
}

func (s *engineIDs) set(engine string, ids []int64) {
	if engine == "zenith" {
		s.zenith = ids
	} else {
		s.sqlite = ids
	}
}

func (s *engineIDs) get(engine string) []int64 {
	if engine == "zenith" {
		return s.zenith
	}
	return s.sqlite
}

// updateArgsForID returns the arguments for update_one/update_commit in the
// engine's parameter order: SQLite binds (value, id); PRQL binds (id, value).
func updateArgsForID(engine string, id, val int64) []any {
	if engine == "zenith" {
		return []any{id, val}
	}
	return []any{val, id}
}

// seedScratch fills bench_scratch with rows so the update and delete cases have
// something to touch, and returns the autoincrement IDs generated for them. It
// is idempotent: it clears the table first.
func seedScratch(ctx context.Context, db *sql.DB, engine string, rows int) ([]int64, error) {
	if err := execQuery(ctx, db, engine,
		`DELETE FROM bench_scratch`, `from bench_scratch | delete`); err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, pick(engine,
		`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
		`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`))
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	for i := range rows {
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("scratch-%06d", i), i); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	qRows, err := db.QueryContext(ctx, pick(engine,
		`SELECT id FROM bench_scratch ORDER BY id`,
		`from bench_scratch | sort {id} | select { id }`))
	if err != nil {
		return nil, err
	}
	defer func() { _ = qRows.Close() }()
	ids := make([]int64, 0, rows)
	for qRows.Next() {
		var id int64
		if err := qRows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := qRows.Err(); err != nil {
		return nil, err
	}
	if len(ids) != rows {
		return nil, fmt.Errorf("seedScratch(%s): got %d ids, want %d", engine, len(ids), rows)
	}
	return ids, nil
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
