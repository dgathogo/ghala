package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

func extendedWorkload(stations []station) []benchCase {
	n := len(stations)
	uuidAt := func(i int) string { return stations[i%n].UUID }
	cteThreshold := max(1, n/15)

	const (
		sortTopNSQLite = `SELECT stationuuid, name, clickcount FROM stations ORDER BY clickcount DESC, name ASC LIMIT 50`
		sortTopNGhala  = `from stations | sort {-clickcount, name} | select { stationuuid, name, clickcount } | take 50`

		sortFullSQLite = `SELECT stationuuid, votes FROM stations ORDER BY votes DESC, stationuuid ASC`
		sortFullGhala  = `from stations | sort {-votes, stationuuid} | select { stationuuid, votes }`

		countStarSQLite = `SELECT COUNT(*) FROM stations`
		countStarGhala  = `from stations | aggregate { n = count }`

		aggMultiSQLite = `SELECT country, COUNT(*), SUM(clickcount), AVG(bitrate), MAX(votes) FROM stations GROUP BY country ORDER BY country`
		aggMultiGhala  = `from stations | group {country} (aggregate { n = count, total_clicks = sum clickcount, avg_br = average bitrate, max_votes = max votes }) | sort {country}`

		aggCompSQLite = `SELECT country, MAX(clickcount) - MIN(clickcount), SUM(votes) FROM stations GROUP BY country ORDER BY country`
		aggCompGhala  = `from stations | group {country} (aggregate { spread = (max clickcount) - (min clickcount), total = sum votes }) | sort {country}`

		winTopSQLite = `SELECT country, stationuuid, clickcount, r FROM (SELECT country, stationuuid, clickcount, ROW_NUMBER() OVER (PARTITION BY country ORDER BY clickcount DESC, stationuuid ASC) AS r FROM stations) WHERE r <= 3`
		winTopGhala  = `from stations | sort {-clickcount, stationuuid} | group {country} (derive { r = row_number }) | filter r <= 3 | select { country, stationuuid, clickcount, r }`

		winRollSQLite = `SELECT stationuuid, SUM(clickcount) OVER (ORDER BY stationuuid ROWS BETWEEN 9 PRECEDING AND CURRENT ROW) FROM (SELECT stationuuid, clickcount FROM stations ORDER BY stationuuid LIMIT 500)`
		winRollGhala  = `from stations | sort {stationuuid} | take 500 | window rolling:10 (derive { s = sum clickcount }) | select { stationuuid, s }`

		winLagSQLite = `SELECT stationuuid, clickcount - LAG(clickcount) OVER (ORDER BY stationuuid) FROM (SELECT stationuuid, clickcount FROM stations ORDER BY stationuuid LIMIT 500)`
		winLagGhala  = `from stations | sort {stationuuid} | take 500 | derive { diff = clickcount - (lag clickcount) } | select { stationuuid, diff }`

		setAppendSQLite = `SELECT stationuuid FROM stations WHERE country = 'US' UNION ALL SELECT stationuuid FROM stations WHERE country = 'GB'`
		setAppendGhala  = "let us = (from stations | filter country == \"US\" | select { stationuuid })\nlet gb = (from stations | filter country == \"GB\" | select { stationuuid })\nfrom us | append gb"

		setRemoveSQLite = `SELECT stationuuid FROM stations WHERE clickcount > 5000 EXCEPT SELECT stationuuid FROM stations WHERE votes > 500`
		setRemoveGhala  = "let a = (from stations | filter clickcount > 5000 | select { stationuuid })\nlet b = (from stations | filter votes > 500 | select { stationuuid })\nfrom a | remove b"

		setIntersectSQLite = `SELECT stationuuid FROM stations WHERE clickcount > 5000 INTERSECT SELECT stationuuid FROM stations WHERE votes > 500`
		setIntersectGhala  = "let a = (from stations | filter clickcount > 5000 | select { stationuuid })\nlet b = (from stations | filter votes > 500 | select { stationuuid })\nfrom a | intersect b"

		missSQLite = `SELECT stationuuid, name FROM stations WHERE stationuuid = ?`
		missGhala  = `from stations | filter stationuuid == $1 | select { stationuuid, name }`

		containsSQLite = `SELECT stationuuid FROM stations WHERE INSTR(name, 'Jazz') > 0`
		containsGhala  = `from stations | filter (text.contains "Jazz" name) | select { stationuuid }`

		caseSQLite = `SELECT stationuuid, CASE WHEN clickcount > 7000 THEN 'high' WHEN clickcount > 3000 THEN 'mid' ELSE 'low' END FROM stations LIMIT 1000`
		caseGhala  = `from stations | take 1000 | derive { tier = case [ clickcount > 7000 => "high", clickcount > 3000 => "mid", true => "low" ] } | select { stationuuid, tier }`

		joinRightSQLite = `SELECT COUNT(*) FROM (SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 50) s RIGHT JOIN (SELECT stationuuid FROM station_tags ORDER BY stationuuid, tag LIMIT 200) t ON s.stationuuid = t.stationuuid`
		joinRightGhala  = "let rhs = (from station_tags | sort {stationuuid, tag} | take 200)\nfrom stations | sort {stationuuid} | take 50 | join side:right rhs (stationuuid == rhs.stationuuid) | aggregate { n = count }"

		joinFullSQLite = `SELECT COUNT(*) FROM (SELECT stationuuid FROM stations ORDER BY stationuuid LIMIT 50) s FULL OUTER JOIN (SELECT stationuuid FROM station_tags ORDER BY stationuuid, tag LIMIT 200) t ON s.stationuuid = t.stationuuid`
		joinFullGhala  = "let rhs = (from station_tags | sort {stationuuid, tag} | take 200)\nfrom stations | sort {stationuuid} | take 50 | join side:full rhs (stationuuid == rhs.stationuuid) | aggregate { n = count }"

		flipSQLite = `SELECT COUNT(*) FROM station_tags t JOIN (SELECT stationuuid FROM stations WHERE clickcount > 9950) s ON t.stationuuid = s.stationuuid`
		flipGhala  = "let small = (from stations | filter clickcount > 9950)\nfrom station_tags | join small (stationuuid == small.stationuuid) | aggregate { n = count }"

		ftsGhala        = `from stations | filter (text.search "jazz") | select { stationuuid }`
		ftsIndexedGhala = `from stations_fts | filter (name ~ "jazz" || tags ~ "jazz") | select { stationuuid }`

		distinctCountrySQLite = `SELECT DISTINCT country FROM stations ORDER BY country`
		distinctCountryGhala  = `from stations | group {country} (take 1) | sort {country} | select { country }`

		groupHighCardSQLite = `SELECT country, language, COUNT(*), AVG(clickcount) FROM stations GROUP BY country, language ORDER BY country, language LIMIT 100`
		groupHighCardGhala  = `from stations | group {country, language} (aggregate { n = count, avg_clicks = average clickcount }) | sort {country, language} | take 100`

		filterInListSQLite = `SELECT stationuuid, country FROM stations WHERE country IN ('US', 'DE', 'FR', 'GB', 'BR', 'JP') ORDER BY stationuuid LIMIT 200`
		filterInListGhala  = `from stations | filter (country | in ["US", "DE", "FR", "GB", "BR", "JP"]) | sort {stationuuid} | select { stationuuid, country } | take 200`

		prefixStartsSQLite = `SELECT stationuuid, name FROM stations WHERE name GLOB 'Station 1*' ORDER BY stationuuid LIMIT 200`
		prefixStartsGhala  = `from stations | filter (text.starts_with "Station 1" name) | sort {stationuuid} | select { stationuuid, name } | take 200`

		offsetPaginateSQLite = `SELECT stationuuid, votes FROM stations ORDER BY votes DESC, stationuuid ASC LIMIT 50 OFFSET 500`
		offsetPaginateGhala  = `from stations | sort {-votes, stationuuid} | select { stationuuid, votes } | take 501..550`

		antiFacetSQLite = `SELECT st.tag, COUNT(*) FROM station_tags st LEFT JOIN blocks b ON st.stationuuid = b.stationuuid WHERE b.stationuuid IS NULL GROUP BY st.tag ORDER BY COUNT(*) DESC, st.tag ASC LIMIT 200`
		antiFacetGhala  = `from station_tags | join side:left blocks (stationuuid == blocks.stationuuid) | filter blocks.stationuuid == null | group {tag} (aggregate {n = count}) | sort {-n, tag} | take 200`
	)

	cteSQLite := fmt.Sprintf(
		`WITH top_countries AS (SELECT country FROM stations GROUP BY country HAVING COUNT(*) > %d) SELECT COUNT(*) FROM stations s JOIN top_countries tc ON s.country = tc.country`,
		cteThreshold,
	)
	cteGhala := fmt.Sprintf(
		"let top_countries = (from stations | group {country} (aggregate { n = count }) | filter n > %d)\nfrom stations | join top_countries (country == top_countries.country) | aggregate { total = count }",
		cteThreshold,
	)

	upsertStmtSQLite, upsertStmtGhala, upsertArgs := buildUpsertBatch(500, 0)
	upsertUpdateArgsA := buildUpsertUpdateArgs(500, 1000)
	upsertUpdateArgsB := buildUpsertUpdateArgs(500, 2000)
	bulkStmtSQLite, bulkStmtGhala := buildBulkScratchInsert(1000)
	largePayload := strings.Repeat("overflow-data-0123456789abcdef-", 350) // ~10.8 KiB (>8 KiB page)

	const fkTmpUUID = "fk-tmp-station-000"
	var updateCommitIDs engineIDs
	var updateMultiIDs engineIDs
	var deleteMultiIDs engineIDs

	return []benchCase{
		// --- Tier 1: committed mutations, upserts, bulk, FK, savepoints -----
		{
			name: "update_commit", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				ids, err := seedScratch(ctx, db, engine, 1000)
				if err != nil {
					return err
				}
				updateCommitIDs.set(engine, ids)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				ids := updateCommitIDs.get(engine)
				id := ids[i%len(ids)]
				return execExpectRows(ctx, db, engine,
					`UPDATE bench_scratch SET n = ? WHERE id = ?`,
					`from bench_scratch | filter id == $1 | update { n = $2 }`,
					1,
					updateArgsForID(engine, id, int64(i+10000))...)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if _, err := seedScratch(ctx, db, engine, 10); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine,
					`UPDATE bench_scratch SET n = ? WHERE stationuuid = ?`,
					`from bench_scratch | filter stationuuid == $1 | update { n = $2 }`,
					pickArgs(engine, "scratch-000001", int64(777))...); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
			},
		},
		{
			name: "update_overflow_grow", kind: kLookup, resetEvery: 50,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedOverflowShort(ctx, db, engine, 50)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return execQuery(ctx, db, engine,
					`UPDATE bench_overflow SET payload = ? WHERE id = ?`,
					`from bench_overflow | filter id == $1 | update { payload = $2 }`,
					pickArgs(engine, int64(i%50+1), largePayload)...)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := seedOverflowShort(ctx, db, engine, 4); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine,
					`UPDATE bench_overflow SET payload = ? WHERE id = ?`,
					`from bench_overflow | filter id == $1 | update { payload = $2 }`,
					pickArgs(engine, int64(2), largePayload)...); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT id, LENGTH(payload) FROM bench_overflow`,
					`from bench_overflow | derive { len = text.length payload } | select { id, len }`)
			},
		},
		{
			name: "delete_commit", kind: kLookup, resetEvery: 500,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				_, err := seedScratch(ctx, db, engine, 500)
				return err
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				key := fmt.Sprintf("scratch-%06d", i%500)
				return execExpectRows(ctx, db, engine,
					`DELETE FROM bench_scratch WHERE stationuuid = ?`,
					`from bench_scratch | filter stationuuid == $1 | delete`,
					1,
					key)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if _, err := seedScratch(ctx, db, engine, 5); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch WHERE stationuuid = ?`,
					`from bench_scratch | filter stationuuid == $1 | delete`,
					"scratch-000002"); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
			},
		},
		{
			name: "upsert_conflict_update", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				if err := execQuery(ctx, db, engine,
					`DELETE FROM bench_upsert`, `from bench_upsert | delete`); err != nil {
					return err
				}
				return execQuery(ctx, db, engine, upsertStmtSQLite, upsertStmtGhala, upsertArgs...)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				args := upsertUpdateArgsA
				if i%2 == 1 {
					args = upsertUpdateArgsB
				}
				return execQuery(ctx, db, engine, upsertStmtSQLite, upsertStmtGhala, args...)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := execQuery(ctx, db, engine,
					`DELETE FROM bench_upsert`, `from bench_upsert | delete`); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine, upsertStmtSQLite, upsertStmtGhala, upsertArgs...); err != nil {
					return "", err
				}
				if err := execQuery(
					ctx,
					db,
					engine,
					upsertStmtSQLite,
					upsertStmtGhala,
					upsertUpdateArgsA...); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT COUNT(*), SUM(v) FROM bench_upsert`,
					`from bench_upsert | aggregate { c = count, s = sum v }`)
			},
		},
		{
			name: "upsert_no_conflict", kind: kLookup,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				return execQuery(ctx, db, engine,
					`DELETE FROM bench_upsert`, `from bench_upsert | delete`)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return execQuery(ctx, db, engine, upsertStmtSQLite, upsertStmtGhala, upsertArgs...)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := execQuery(ctx, db, engine,
					`DELETE FROM bench_upsert`, `from bench_upsert | delete`); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine, upsertStmtSQLite, upsertStmtGhala, upsertArgs...); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT COUNT(*), SUM(v) FROM bench_upsert`,
					`from bench_upsert | aggregate { c = count, s = sum v }`)
			},
		},
		{
			name: "bulk_insert_stmt", kind: kLookup,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				return execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch`, `from bench_scratch | delete`)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				args := make([]any, 0, 2000)
				for r := range 1000 {
					args = append(args, uuidAt(r), r)
				}
				return execQuery(ctx, db, engine, bulkStmtSQLite, bulkStmtGhala, args...)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch`, `from bench_scratch | delete`); err != nil {
					return "", err
				}
				args := make([]any, 0, 2000)
				for r := range 1000 {
					args = append(args, uuidAt(r), r)
				}
				if err := execQuery(ctx, db, engine, bulkStmtSQLite, bulkStmtGhala, args...); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT COUNT(*), SUM(n) FROM bench_scratch`,
					`from bench_scratch | aggregate { c = count, s = sum n }`)
			},
		},
		{
			name: "fk_delete_cascade", kind: kLookup,
			resetEach: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedFKTempStation(ctx, db, engine, fkTmpUUID)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return execQuery(ctx, db, engine,
					`DELETE FROM stations WHERE stationuuid = ?`,
					`from stations | filter stationuuid == $1 | delete`,
					fkTmpUUID)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := seedFKTempStation(ctx, db, engine, fkTmpUUID); err != nil {
					return "", err
				}
				if err := execQuery(ctx, db, engine,
					`DELETE FROM stations WHERE stationuuid = ?`,
					`from stations | filter stationuuid == $1 | delete`,
					fkTmpUUID); err != nil {
					return "", err
				}
				p, err := canonicalQuery(ctx, db, engine,
					`SELECT COUNT(*) FROM stations WHERE stationuuid = ?`,
					`from stations | filter stationuuid == $1 | aggregate { n = count }`,
					fkTmpUUID)
				if err != nil {
					return "", err
				}
				c1, err := canonicalQuery(ctx, db, engine,
					`SELECT COUNT(*) FROM station_tags WHERE stationuuid = ?`,
					`from station_tags | filter stationuuid == $1 | aggregate { n = count }`,
					fkTmpUUID)
				if err != nil {
					return "", err
				}
				c2, err := canonicalQuery(ctx, db, engine,
					`SELECT COUNT(*) FROM station_languages WHERE stationuuid = ?`,
					`from station_languages | filter stationuuid == $1 | aggregate { n = count }`,
					fkTmpUUID)
				if err != nil {
					return "", err
				}
				return p + "|" + c1 + "|" + c2, nil
			},
		},
		{
			name: "savepoint_rollback", kind: kLookup, resetEvery: 500,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch`, `from bench_scratch | delete`)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return runSavepointTx(ctx, db, engine, uuidAt(i), i)
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := execQuery(ctx, db, engine,
					`DELETE FROM bench_scratch`, `from bench_scratch | delete`); err != nil {
					return "", err
				}
				if err := runSavepointTx(ctx, db, engine, stations[0].UUID, 11); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, n FROM bench_scratch`,
					`from bench_scratch | select { stationuuid, n }`)
			},
		},
		{
			name: "pk_point_miss", kind: kLookup,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, missSQLite, missGhala, fmt.Sprintf("missing-%06d", i))
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, missSQLite, missGhala), []any{"missing-000000"}
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, missSQLite, missGhala, "missing-000000")
			},
		},

		// --- Tier 1 & 2: sorting, predicates, expressions -------------------
		{
			name: "sort_top_n", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, sortTopNSQLite, sortTopNGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, sortTopNSQLite, sortTopNGhala), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, sortTopNSQLite, sortTopNGhala)
			},
		},
		{
			name: "sort_full", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, sortFullSQLite, sortFullGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, sortFullSQLite, sortFullGhala), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine,
					`SELECT stationuuid, votes FROM stations ORDER BY votes DESC, stationuuid ASC LIMIT 200`,
					`from stations | sort {-votes, stationuuid} | select { stationuuid, votes } | take 200`)
			},
		},
		{
			name: "filter_text_contains", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, containsSQLite, containsGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, containsSQLite, containsGhala), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(ctx, db, engine, containsSQLite, containsGhala)
			},
		},
		{
			name: "case_derive", kind: kScan,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, caseSQLite, caseGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, caseSQLite, caseGhala), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				return canonicalQuery(
					ctx,
					db,
					engine,
					`SELECT stationuuid, CASE WHEN clickcount > 7000 THEN 'high' WHEN clickcount > 3000 THEN 'mid' ELSE 'low' END FROM stations ORDER BY stationuuid LIMIT 500`,
					`from stations | sort {stationuuid} | take 500 | derive { tier = case [ clickcount > 7000 => "high", clickcount > 3000 => "mid", true => "low" ] } | select { stationuuid, tier }`,
				)
			},
		},

		// --- Tier 1 & 2: aggregates, windows, CTEs, set ops, joins ----------
		joinShape("count_star", countStarSQLite, countStarGhala, countStarSQLite, countStarGhala),
		joinShape("agg_multi", aggMultiSQLite, aggMultiGhala, aggMultiSQLite, aggMultiGhala),
		joinShape("agg_composite_expr", aggCompSQLite, aggCompGhala, aggCompSQLite, aggCompGhala),
		joinShape("window_rank_top_per_group", winTopSQLite, winTopGhala, winTopSQLite, winTopGhala),
		joinShape("window_rolling", winRollSQLite, winRollGhala, winRollSQLite, winRollGhala),
		joinShape("window_lag_diff", winLagSQLite, winLagGhala, winLagSQLite, winLagGhala),
		joinShape("cte_join", cteSQLite, cteGhala, cteSQLite, cteGhala),
		joinShape("set_append", setAppendSQLite, setAppendGhala, setAppendSQLite, setAppendGhala),
		joinShape("set_remove", setRemoveSQLite, setRemoveGhala, setRemoveSQLite, setRemoveGhala),
		joinShape("set_intersect", setIntersectSQLite, setIntersectGhala, setIntersectSQLite, setIntersectGhala),
		joinShape("join_right", joinRightSQLite, joinRightGhala, joinRightSQLite, joinRightGhala),
		joinShape("join_full", joinFullSQLite, joinFullGhala, joinFullSQLite, joinFullGhala),
		joinShape("join_driving_leaf_flip", flipSQLite, flipGhala, flipSQLite, flipGhala),

		// --- Tier 2: Ghala-specific features, JSONB, rich types, overflow -
		{
			name: "fts_text_search", kind: kFeature, ghalaOnly: true,
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, "", ftsGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, "", ftsGhala), nil
			},
		},
		{
			name: "fts_indexed_search", kind: kFeature, ghalaOnly: true,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedStationsFTS(ctx, db, stations)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, "", ftsIndexedGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, "", ftsIndexedGhala), nil
			},
		},
		{
			name: "docs_text_small_and_large", kind: kFeature,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedJSONDocs(ctx, db, engine, "bench_text_docs")
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT id, payload FROM bench_text_docs ORDER BY id`,
					`from bench_text_docs | sort {id} | select { id, payload }`)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine,
					`SELECT id, payload FROM bench_text_docs ORDER BY id`,
					`from bench_text_docs | sort {id} | select { id, payload }`), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := seedJSONDocs(ctx, db, engine, "bench_text_docs"); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT id, payload FROM bench_text_docs WHERE id <= 20 ORDER BY id`,
					`from bench_text_docs | filter id <= 20 | sort {id} | select { id, payload }`)
			},
		},
		{
			name: "jsonb_extract_and_filter", kind: kFeature,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedJSONDocs(ctx, db, engine, "bench_docs")
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(
					ctx,
					db,
					engine,
					`SELECT id, json_extract(payload, '$.kind'), json_extract(payload, '$.items[1200].val') FROM bench_docs WHERE json_extract(payload, '$.kind') = 'large' OR json_extract(payload, '$.id') <= 20 ORDER BY id`,
					`from bench_docs | sort {id} | filter (json.get "$.kind" payload) == "large" || (json.get "$.id" payload) <= 20 | derive { kind = json.get "$.kind" payload, item = json.get "$.items[1200].val" payload } | select { id, kind, item }`,
				)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(
					engine,
					`SELECT id, json_extract(payload, '$.kind'), json_extract(payload, '$.items[1200].val') FROM bench_docs WHERE json_extract(payload, '$.kind') = 'large' OR json_extract(payload, '$.id') <= 20 ORDER BY id`,
					`from bench_docs | sort {id} | filter (json.get "$.kind" payload) == "large" || (json.get "$.id" payload) <= 20 | derive { kind = json.get "$.kind" payload, item = json.get "$.items[1200].val" payload } | select { id, kind, item }`,
				), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := seedJSONDocs(ctx, db, engine, "bench_docs"); err != nil {
					return "", err
				}
				return canonicalQuery(
					ctx,
					db,
					engine,
					`SELECT id, json_extract(payload, '$.kind'), json_extract(payload, '$.items[1200].val') FROM bench_docs WHERE json_extract(payload, '$.kind') = 'large' OR json_extract(payload, '$.id') <= 20 ORDER BY id`,
					`from bench_docs | sort {id} | filter (json.get "$.kind" payload) == "large" || (json.get "$.id" payload) <= 20 | derive { kind = json.get "$.kind" payload, item = json.get "$.items[1200].val" payload } | select { id, kind, item }`,
				)
			},
		},
		{
			name: "rich_types_scan", kind: kFeature, ghalaOnly: true,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedRichTypes(ctx, db)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, "",
					`from bench_rich | filter tier == "gold" | select { id, tier, loc.lat, loc.lon, raw }`)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, "",
					`from bench_rich | filter tier == "gold" | select { id, tier, loc.lat, loc.lon, raw }`), nil
			},
		},
		{
			// 1600 rows * ~10.8 KiB = ~17 MiB (> Ghala's 8 MiB / 1024-frame pool),
			// exercising overflow chains and page eviction across sequential scans.
			name: "overflow_pool_evict", kind: kFeature,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedOverflowLarge(ctx, db, engine, 1600, largePayload)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine,
					`SELECT id, payload FROM bench_overflow`,
					`from bench_overflow | select { id, payload }`)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine,
					`SELECT id, payload FROM bench_overflow`,
					`from bench_overflow | select { id, payload }`), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := seedOverflowLarge(ctx, db, engine, 8, largePayload); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine,
					`SELECT id, LENGTH(payload) FROM bench_overflow`,
					`from bench_overflow | derive { n = text.length payload } | select { id, n }`)
			},
		},
		queryCase("distinct_country", kAggregate, distinctCountrySQLite, distinctCountryGhala),
		queryCase("group_high_card", kAggregate, groupHighCardSQLite, groupHighCardGhala),
		queryCase("filter_in_list", kScan, filterInListSQLite, filterInListGhala),
		queryCase("prefix_starts_with", kScan, prefixStartsSQLite, prefixStartsGhala),
		queryCase("offset_paginate", kScan, offsetPaginateSQLite, offsetPaginateGhala),
		{
			name: "update_multi_row", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				ids, err := seedScratch(ctx, db, engine, 1000)
				if err != nil {
					return err
				}
				updateMultiIDs.set(engine, ids)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				ids := updateMultiIDs.get(engine)
				off := (i * 50) % (len(ids) - 50)
				lo, hi := ids[off], ids[off+49]
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := execExpectRows(ctx, tx, engine,
					`UPDATE bench_scratch SET n = ? WHERE id BETWEEN ? AND ?`,
					`from bench_scratch | filter id >= $1 && id <= $2 | update { n = $3 }`,
					50,
					multiUpdateArgs(engine, lo, hi, int64(i+20000))...,
				); err != nil {
					return err
				}
				return tx.Rollback()
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				ids, err := seedScratch(ctx, db, engine, 100)
				if err != nil {
					return "", err
				}
				lo, hi := ids[0], ids[49]
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return "", err
				}
				defer func() { _ = tx.Rollback() }()
				if err := execExpectRows(ctx, tx, engine,
					`UPDATE bench_scratch SET n = ? WHERE id BETWEEN ? AND ?`,
					`from bench_scratch | filter id >= $1 && id <= $2 | update { n = $3 }`,
					50,
					multiUpdateArgs(engine, lo, hi, int64(999))...,
				); err != nil {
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
			name: "delete_multi_row", kind: kLookup,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				ids, err := seedScratch(ctx, db, engine, 1000)
				if err != nil {
					return err
				}
				deleteMultiIDs.set(engine, ids)
				return nil
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				ids := deleteMultiIDs.get(engine)
				off := (i * 50) % (len(ids) - 50)
				lo, hi := ids[off], ids[off+49]
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := execExpectRows(ctx, tx, engine,
					`DELETE FROM bench_scratch WHERE id BETWEEN ? AND ?`,
					`from bench_scratch | filter id >= $1 && id <= $2 | delete`,
					50,
					lo, hi,
				); err != nil {
					return err
				}
				return tx.Rollback()
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				ids, err := seedScratch(ctx, db, engine, 100)
				if err != nil {
					return "", err
				}
				lo, hi := ids[0], ids[49]
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return "", err
				}
				defer func() { _ = tx.Rollback() }()
				if err := execExpectRows(ctx, tx, engine,
					`DELETE FROM bench_scratch WHERE id BETWEEN ? AND ?`,
					`from bench_scratch | filter id >= $1 && id <= $2 | delete`,
					50,
					lo, hi,
				); err != nil {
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
			name: "anti_join_facet_empty", kind: kAggregate,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return clearBlocks(ctx, db, engine)
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, antiFacetSQLite, antiFacetGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, antiFacetSQLite, antiFacetGhala), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := clearBlocks(ctx, db, engine); err != nil {
					return "", err
				}
				return canonicalQuery(ctx, db, engine, antiFacetSQLite, antiFacetGhala)
			},
		},
		{
			name: "anti_join_facet_nonempty", kind: kAggregate,
			reset: func(ctx context.Context, db *sql.DB, engine string) error {
				return seedBlocks(ctx, db, engine, stations, min(50, max(1, n/20)))
			},
			run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
				return drainQuery(ctx, db, engine, antiFacetSQLite, antiFacetGhala)
			},
			explain: func(engine string) (string, []any) {
				return explainQuery(engine, antiFacetSQLite, antiFacetGhala), nil
			},
			verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
				if err := seedBlocks(ctx, db, engine, stations, min(50, max(1, n/20))); err != nil {
					return "", err
				}
				res, err := canonicalQuery(ctx, db, engine, antiFacetSQLite, antiFacetGhala)
				if cerr := clearBlocks(ctx, db, engine); cerr != nil && err == nil {
					return "", cerr
				}
				return res, err
			},
		},
	}
}

func queryCase(name string, k kind, sqliteQuery, ghalaQuery string) benchCase {
	return benchCase{
		name: name, kind: k,
		run: func(ctx context.Context, db *sql.DB, engine string, i int) error {
			return drainQuery(ctx, db, engine, sqliteQuery, ghalaQuery)
		},
		explain: func(engine string) (string, []any) {
			return explainQuery(engine, sqliteQuery, ghalaQuery), nil
		},
		verify: func(ctx context.Context, db *sql.DB, engine string) (string, error) {
			return canonicalQuery(ctx, db, engine, sqliteQuery, ghalaQuery)
		},
	}
}

func multiUpdateArgs(engine string, lo, hi, val int64) []any {
	if isSQLiteDialect(engine) {
		return []any{val, lo, hi}
	}
	return []any{lo, hi, val}
}

func buildUpsertBatch(n, valueOffset int) (sqliteStmt, ghalaStmt string, insertArgs []any) {
	var sq, zn strings.Builder
	sq.WriteString(`INSERT INTO bench_upsert (id, k, v) VALUES `)
	zn.WriteString(`insert bench_upsert [ `)
	insertArgs = make([]any, 0, n*3)
	for i := range n {
		if i > 0 {
			sq.WriteString(",")
			zn.WriteString(",")
		}
		sq.WriteString("(?,?,?)")
		p := len(insertArgs)
		fmt.Fprintf(&zn, `{ id = $%d, k = $%d, v = $%d }`, p+1, p+2, p+3)
		insertArgs = append(insertArgs, i+1, fmt.Sprintf("key-%04d", i), i+valueOffset)
	}
	sq.WriteString(` ON CONFLICT(id) DO UPDATE SET k = excluded.k, v = excluded.v`)
	zn.WriteString(` ] on conflict id do update { k = excluded.k, v = excluded.v }`)
	return sq.String(), zn.String(), insertArgs
}

func buildUpsertUpdateArgs(n, valueOffset int) []any {
	_, _, args := buildUpsertBatch(n, valueOffset)
	return args
}

func buildBulkScratchInsert(n int) (sqliteStmt, ghalaStmt string) {
	var sq, zn strings.Builder
	sq.WriteString(`INSERT INTO bench_scratch (stationuuid, n) VALUES `)
	zn.WriteString(`insert bench_scratch [ `)
	for i := range n {
		if i > 0 {
			sq.WriteString(",")
			zn.WriteString(",")
		}
		sq.WriteString("(?,?)")
		p := i * 2
		fmt.Fprintf(&zn, `{ stationuuid = $%d, n = $%d }`, p+1, p+2)
	}
	zn.WriteString(` ]`)
	return sq.String(), zn.String()
}

func seedFKTempStation(ctx context.Context, db *sql.DB, engine, uuid string) error {
	if err := execQuery(ctx, db, engine,
		`DELETE FROM stations WHERE stationuuid = ?`,
		`from stations | filter stationuuid == $1 | delete`, uuid); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pick(engine,
		`INSERT INTO stations (stationuuid, name, url) VALUES (?, ?, ?)`,
		`insert stations [ { stationuuid = $1, name = $2, url = $3 } ]`,
	), uuid, "Temp Cascade Station", "http://stream.example.com/tmp"); err != nil {
		return err
	}
	for tIdx := range 5 {
		if _, err := tx.ExecContext(ctx, pick(engine,
			`INSERT INTO station_tags (stationuuid, tag) VALUES (?, ?)`,
			`insert station_tags [ { stationuuid = $1, tag = $2 } ]`,
		), uuid, fmt.Sprintf("tmptag-%d", tIdx)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, pick(engine,
		`INSERT INTO station_languages (stationuuid, language) VALUES (?, ?)`,
		`insert station_languages [ { stationuuid = $1, language = $2 } ]`,
	), uuid, "english"); err != nil {
		return err
	}
	return tx.Commit()
}

func runSavepointTx(ctx context.Context, db *sql.DB, engine, uuid string, n int) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	insSQL := pick(engine,
		`INSERT INTO bench_scratch (stationuuid, n) VALUES (?, ?)`,
		`insert bench_scratch [ { stationuuid = $1, n = $2 } ]`)
	if _, err := tx.ExecContext(ctx, insSQL, uuid, n); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, pick(engine, `SAVEPOINT s1`, `savepoint s1`)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insSQL, uuid+"-rolled-back", n+1); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, pick(engine, `ROLLBACK TO s1`, `rollback to s1`)); err != nil {
		return err
	}
	return tx.Commit()
}

func seedOverflowShort(ctx context.Context, db *sql.DB, engine string, rows int) error {
	if err := execQuery(ctx, db, engine,
		`DELETE FROM bench_overflow`, `from bench_overflow | delete`); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, pick(engine,
		`INSERT INTO bench_overflow (id, payload) VALUES (?, ?)`,
		`insert bench_overflow [ { id = $1, payload = $2 } ]`))
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for i := range rows {
		if _, err := stmt.ExecContext(ctx, i+1, "short"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func seedOverflowLarge(ctx context.Context, db *sql.DB, engine string, rows int, payload string) error {
	if err := execQuery(ctx, db, engine,
		`DELETE FROM bench_overflow`, `from bench_overflow | delete`); err != nil {
		return err
	}
	const chunk = 100
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for start := 0; start < rows; start += chunk {
		end := min(start+chunk, rows)
		var sq, zn strings.Builder
		args := make([]any, 0, (end-start)*2)
		sq.WriteString(`INSERT INTO bench_overflow (id, payload) VALUES `)
		zn.WriteString(`insert bench_overflow [ `)
		for i := start; i < end; i++ {
			if i > start {
				sq.WriteString(",")
				zn.WriteString(",")
			}
			sq.WriteString("(?,?)")
			p := len(args)
			fmt.Fprintf(&zn, `{ id = $%d, payload = $%d }`, p+1, p+2)
			args = append(args, i+1, payload)
		}
		zn.WriteString(` ]`)
		if _, err := tx.ExecContext(ctx, pick(engine, sq.String(), zn.String()), args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func seedStationsFTS(ctx context.Context, db *sql.DB, stations []station) error {
	var cnt int64
	if err := db.QueryRowContext(ctx, `from stations_fts | aggregate { n = count }`).Scan(&cnt); err == nil &&
		int(cnt) == len(stations) {
		return nil
	}
	if _, err := db.ExecContext(ctx, `from stations_fts | delete`); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	const ftsBatch = 200
	for start := 0; start < len(stations); start += ftsBatch {
		batch := stations[start:min(start+ftsBatch, len(stations))]
		var sb strings.Builder
		args := make([]any, 0, len(batch)*3)
		sb.WriteString(`insert stations_fts [ `)
		for i, s := range batch {
			if i > 0 {
				sb.WriteString(",")
			}
			p := len(args)
			fmt.Fprintf(&sb, `{ stationuuid = $%d, name = $%d, tags = $%d }`, p+1, p+2, p+3)
			args = append(args, s.UUID, s.Name, s.Tags)
		}
		sb.WriteString(` ]`)
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func seedJSONDocs(ctx context.Context, db *sql.DB, engine, tableName string) error {
	if err := execQuery(ctx, db, engine,
		`DELETE FROM `+tableName, `from `+tableName+` | delete`); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, pick(engine,
		`INSERT INTO `+tableName+` (id, payload) VALUES (?, ?)`,
		`insert `+tableName+` [ { id = $1, payload = $2 } ]`))
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for i := 1; i <= 200; i++ {
		doc := fmt.Sprintf(`{"id": %d, "kind": "small", "tags": ["a", "b"]}`, i)
		if _, err := stmt.ExecContext(ctx, i, doc); err != nil {
			return err
		}
	}

	// Build a ~72 KiB JSON array document (exceeds 64 KiB to exercise 32-bit
	// length headers in encoding/overflow).
	var big strings.Builder
	big.WriteString(`{"kind": "large", "items": [`)
	for j := range 2400 {
		if j > 0 {
			big.WriteString(", ")
		}
		fmt.Fprintf(&big, `{"idx": %d, "val": "payload-%05d"}`, j, j)
	}
	big.WriteString(`]}`)
	bigDoc := big.String()
	for i := 201; i <= 205; i++ {
		if _, err := stmt.ExecContext(ctx, i, bigDoc); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func clearBlocks(ctx context.Context, db *sql.DB, engine string) error {
	return execQuery(ctx, db, engine, `DELETE FROM blocks`, `from blocks | delete`)
}

func seedBlocks(ctx context.Context, db *sql.DB, engine string, stations []station, count int) error {
	if err := clearBlocks(ctx, db, engine); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, pick(engine,
		`INSERT INTO blocks (stationuuid, reason) VALUES (?, 'bench')`,
		`insert blocks [ { stationuuid = $1, reason = "bench" } ]`,
	))
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	limit := min(count, len(stations))
	for i := range limit {
		if _, err := stmt.ExecContext(ctx, stations[i].UUID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func seedRichTypes(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `from bench_rich | delete`); err != nil {
		return err
	}
	tiers := []string{"bronze", "silver", "gold"}
	blob := []byte("0123456789abcdef0123456789abcdef")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx,
		`insert bench_rich [ { id = $1, tier = $2, loc.lat = $3, loc.lon = $4, raw = $5 } ]`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for i := range 500 {
		if _, err := stmt.ExecContext(
			ctx, i+1, tiers[i%len(tiers)], -1.29+float64(i)*0.001, 36.82+float64(i)*0.001, blob,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}
