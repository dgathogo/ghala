// Command e2e is Ghala's tracked end-to-end benchmark suite. It loads a
// synthetic catalog into both Ghala and SQLite, then times the lookup/write,
// scan, and aggregate query paths, reporting latency percentiles and per-op
// allocation counts for each case.
//
// Unlike the micro-benchmarks under internal/*, this suite measures whole
// queries through database/sql, so it captures planning, scanning, decoding,
// and projection together — the full path a caller pays for. It is a separate
// module because it depends on modernc.org/sqlite, which must not enter the
// engine's dependency graph.
//
// Usage:
//
//	cd benchmarks/e2e
//	go run . -n 10000
//	go run . -engine ghala -n 70000
//	go run . -verify
//
// Results are written to benchmarks/data/<machine>.json unless -out overrides
// the path; pass -out - to print only.
package main

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// loadBatch is the number of rows per multi-row insert during the load phase.
const loadBatch = 500

func main() {
	n := flag.Int("n", 10000, "number of stations to load")
	engine := flag.String("engine", "both", "engine to run: both, sqlite, ghala, cgosqlite, or ghala,cgosqlite")
	iters := flag.Int("iters", 200, "measured iterations per case")
	warmup := flag.Int("warmup", 20, "warmup iterations per case")
	concurrency := flag.Int("concurrency", 1, "concurrent workers per case")
	durability := flag.String("durability", "process-crash",
		"ghala commit durability: process-crash, os-crash, power-loss")
	sqliteSync := flag.String("sqlite-sync", "NORMAL", "sqlite synchronous pragma: NORMAL or FULL")
	verify := flag.Bool("verify", false, "differential-check each case's result against SQLite")
	explain := flag.Bool("explain", false,
		"print each read case's plan (ghala: explain analyze; sqlite: EXPLAIN QUERY PLAN)")
	filter := flag.String("filter", "", "run only cases whose name or kind contains this substring (case-insensitive)")
	compare := flag.String("compare", "", "compare results against a saved baseline JSON file")
	with := flag.String("with", "", "second JSON file to compare against -compare without running benchmarks")
	cpuprofile := flag.String("cpuprofile", "", "write a CPU profile of the measurement loop to this file")
	memprofile := flag.String("memprofile", "", "write a heap profile after the measurement loop to this file")
	out := flag.String("out", "", "results file path (default: ../data/<machine>.json; '-' prints only)")
	suite := flag.String("suite", "default",
		"benchmark suite: default, scale, cold, ycsb, churn, open, durability, largetx, soak")
	scales := flag.String("scales", "10000,100000,500000", "comma-separated row counts for -suite=scale")
	poolFrames := flag.Int("pool-frames", 64, "constrained buffer-pool frames (8 KiB/frame) for -suite=cold")
	churnOps := flag.Int("churn-ops", 50000, "mixed insert/update/delete ops for -suite=churn")
	walMB := flag.String("wal-mb", "1,10,50", "comma-separated WAL MiB tiers for -suite=open")
	matrixConc := flag.String("matrix-concurrency", "1,4,8,16", "comma-separated writer counts for -suite=durability")
	largeTxRows := flag.String("largetx-rows", "10000,50000", "comma-separated row counts for -suite=largetx")
	soakDur := flag.Duration("soak-duration", 10*time.Minute, "run duration for -suite=soak")
	soakSample := flag.Duration("soak-sample", 30*time.Second, "telemetry sample interval for -suite=soak")
	flag.Parse()

	if *compare != "" && *with != "" {
		if err := compareFiles(*compare, *with); err != nil {
			log.Fatalf("compare: %v", err)
		}
		return
	}

	engines, err := parseEngines(*engine)
	if err != nil {
		log.Fatal(err)
	}
	if *iters < 1 {
		log.Fatal("-iters must be >= 1")
	}
	if *concurrency < 1 {
		log.Fatal("-concurrency must be >= 1")
	}

	if *suite != "default" {
		scaleList, perr := parseIntCSV(*scales)
		if perr != nil {
			log.Fatalf("invalid -scales: %v", perr)
		}
		walList, perr := parseIntCSV(*walMB)
		if perr != nil {
			log.Fatalf("invalid -wal-mb: %v", perr)
		}
		concList, perr := parseIntCSV(*matrixConc)
		if perr != nil {
			log.Fatalf("invalid -matrix-concurrency: %v", perr)
		}
		txRowsList, perr := parseIntCSV(*largeTxRows)
		if perr != nil {
			log.Fatalf("invalid -largetx-rows: %v", perr)
		}
		scfg := suiteConfig{
			engines:           engines,
			n:                 *n,
			iters:             *iters,
			warmup:            *warmup,
			concurrency:       *concurrency,
			durability:        *durability,
			sqliteSync:        *sqliteSync,
			scales:            scaleList,
			poolFrames:        *poolFrames,
			churnOps:          *churnOps,
			walMB:             walList,
			matrixConcurrency: concList,
			largeTxRows:       txRowsList,
			soakDuration:      *soakDur,
			soakSample:        *soakSample,
		}
		if rerr := runSuite(context.Background(), *suite, scfg); rerr != nil {
			log.Fatalf("suite %s: %v", *suite, rerr)
		}
		return
	}

	dir, err := os.MkdirTemp("", "ghala-e2e-")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	stations := generateStations(*n)
	fmt.Printf("machine=%s go=%s\n", machineName(), runtime.Version())
	fmt.Printf(
		"stations=%d iters=%d warmup=%d concurrency=%d\n",
		len(stations), *iters, *warmup, *concurrency,
	)
	fmt.Printf("ghala durability=%s  sqlite synchronous=%s\n", *durability, *sqliteSync)

	ctx := context.Background()
	dbs := make(map[string]*sql.DB, len(engines))
	for _, e := range engines {
		db, err := openEngine(ctx, e, filepath.Join(dir, e+".db"), *durability, *sqliteSync)
		if err != nil {
			log.Fatalf("open %s: %v", e, err)
		}
		defer func() { _ = db.Close() }()
		if err := applySchema(ctx, db, e); err != nil {
			log.Fatalf("schema %s: %v", e, err)
		}
		start := time.Now()
		if err := loadAll(ctx, db, e, stations); err != nil {
			log.Fatalf("load %s: %v", e, err)
		}
		fmt.Printf("loaded %s in %s\n", e, time.Since(start).Round(time.Millisecond))
		dbs[e] = db
	}

	cases := filterCases(workload(stations), *filter)
	if len(cases) == 0 {
		log.Fatalf("no cases matched -filter %q", *filter)
	}

	if *verify {
		if !verifyAll(ctx, cases, dbs, engines) {
			os.Exit(1)
		}
	}

	if *explain {
		printPlans(ctx, cases, dbs, engines)
	}

	stopCPU, err := startCPUProfile(*cpuprofile)
	if err != nil {
		log.Fatalf("cpuprofile: %v", err)
	}

	byEngine := make(map[string]map[string]stats, len(engines))
	for _, e := range engines {
		byEngine[e] = make(map[string]stats, len(cases))
	}
	for _, c := range cases {
		for _, e := range engines {
			if c.ghalaOnly && e != "ghala" {
				continue
			}
			byEngine[e][c.name] = measure(ctx, dbs[e], e, c, *iters, *warmup, *concurrency)
		}
		if c.cleanup != nil {
			c.cleanup()
		}
	}

	stopCPU()
	if err := writeHeapProfile(*memprofile); err != nil {
		log.Fatalf("memprofile: %v", err)
	}

	printTables(cases, byEngine, engines)

	rep := buildReport(cases, byEngine, engines, *n, *iters, *warmup, *concurrency, *durability, *sqliteSync)
	if *compare != "" {
		if err := compareWithFile(*compare, rep); err != nil {
			log.Fatalf("compare: %v", err)
		}
	}

	if *out != "-" {
		path := *out
		if path == "" {
			path = filepath.Join(dataDir(), machineName()+".json")
		}
		if err := writeReportFile(path, rep); err != nil {
			log.Fatalf("write results: %v", err)
		}
		fmt.Printf("\nwrote %s\n", path)
	}
}

func filterCases(cases []benchCase, substr string) []benchCase {
	if substr == "" {
		return cases
	}
	needle := strings.ToLower(substr)
	var out []benchCase
	for _, c := range cases {
		if strings.Contains(strings.ToLower(c.name), needle) ||
			strings.Contains(strings.ToLower(c.kind.String()), needle) {
			out = append(out, c)
		}
	}
	return out
}

// parseEngines expands the -engine flag into the ordered engine list.
func parseEngines(s string) ([]string, error) {
	switch s {
	case "both":
		return []string{"sqlite", "ghala"}, nil
	case "sqlite", "ghala", "cgosqlite":
		return []string{s}, nil
	case "ghala,cgosqlite", "cgosqlite,ghala":
		return []string{"cgosqlite", "ghala"}, nil
	default:
		return nil, fmt.Errorf("invalid -engine %q: want both, sqlite, ghala, cgosqlite, or ghala,cgosqlite", s)
	}
}

// openEngine opens one engine handle. SQLite runs in WAL mode with the requested
// synchronous level; Ghala takes its durability mode through the DSN.
func openEngine(ctx context.Context, engine, path, durability, sqliteSync string) (*sql.DB, error) {
	return openEngineConfigured(ctx, engine, path, durability, sqliteSync, 0, 0)
}

func runSuite(ctx context.Context, name string, cfg suiteConfig) error {
	switch name {
	case "scale":
		return runScaleSuite(ctx, cfg)
	case "cold":
		return runColdSuite(ctx, cfg)
	case "ycsb":
		return runYCSBSuite(ctx, cfg)
	case "churn":
		return runChurnSuite(ctx, cfg)
	case "open":
		return runOpenSuite(ctx, cfg)
	case "durability":
		return runDurabilitySuite(ctx, cfg)
	case "largetx":
		return runLargeTxSuite(ctx, cfg)
	case "soak":
		return runSoakSuite(ctx, cfg)
	default:
		return fmt.Errorf(
			"unknown -suite %q (want default, scale, cold, ycsb, churn, open, durability, largetx, or soak)",
			name,
		)
	}
}

// applySchema creates the engine-appropriate schema.
func applySchema(ctx context.Context, db *sql.DB, engine string) error {
	schema := sqliteSchema
	if engine == "ghala" {
		schema = ghalaSchema
	}
	_, err := db.ExecContext(ctx, schema)
	return err
}

// execer is satisfied by both *sql.DB and *sql.Tx, so the loaders can run inside
// a single transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// loadAll loads the synthetic catalog in one transaction: stations, their tags
// and languages, and a bounded history so the unique-index point lookup has
// content.
func loadAll(ctx context.Context, db *sql.DB, engine string, stations []station) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := loadStations(ctx, tx, engine, stations); err != nil {
		return fmt.Errorf("stations: %w", err)
	}
	if err := loadTags(ctx, tx, engine, stations); err != nil {
		return fmt.Errorf("tags: %w", err)
	}
	if err := loadLanguages(ctx, tx, engine, stations); err != nil {
		return fmt.Errorf("languages: %w", err)
	}
	if err := loadHistory(ctx, tx, engine, stations); err != nil {
		return fmt.Errorf("history: %w", err)
	}
	return tx.Commit()
}

func loadStations(ctx context.Context, ex execer, engine string, stations []station) error {
	for start := 0; start < len(stations); start += loadBatch {
		batch := stations[start:min(start+loadBatch, len(stations))]
		var sb strings.Builder
		args := make([]any, 0, len(batch)*15)
		if isSQLiteDialect(engine) {
			sb.WriteString(
				`INSERT INTO stations (stationuuid, name, url, url_resolved, homepage, tags, country, countrycode, language, codec, bitrate, votes, clickcount, clicktrend, lastcheckok) VALUES `,
			)
			for i, s := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
				args = append(
					args, s.UUID, s.Name, s.URL, s.URLResolved, s.Homepage, s.Tags,
					s.Country, s.CountryCode, s.Language, s.Codec, s.Bitrate, s.Votes,
					s.ClickCount, s.ClickTrend, s.LastCheckOK,
				)
			}
		} else {
			sb.WriteString(`insert stations [ `)
			for i, s := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				p := len(args)
				fmt.Fprintf(
					&sb,
					`{ stationuuid = $%d, name = $%d, url = $%d, url_resolved = $%d, homepage = $%d, tags = $%d, country = $%d, countrycode = $%d, language = $%d, codec = $%d, bitrate = $%d, votes = $%d, clickcount = $%d, clicktrend = $%d, lastcheckok = $%d }`,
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
					p+13,
					p+14,
					p+15,
				)
				args = append(
					args, s.UUID, s.Name, s.URL, s.URLResolved, s.Homepage, s.Tags,
					s.Country, s.CountryCode, s.Language, s.Codec, s.Bitrate, s.Votes,
					s.ClickCount, s.ClickTrend, s.LastCheckOK,
				)
			}
			sb.WriteString(` ]`)
		}
		if _, err := ex.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

func loadTags(ctx context.Context, ex execer, engine string, stations []station) error {
	type pair struct{ uuid, tag string }
	rows := make([]pair, 0, len(stations)*3)
	for _, s := range stations {
		for tag := range strings.SplitSeq(s.Tags, ",") {
			rows = append(rows, pair{s.UUID, tag})
		}
	}
	for start := 0; start < len(rows); start += loadBatch {
		batch := rows[start:min(start+loadBatch, len(rows))]
		var sb strings.Builder
		args := make([]any, 0, len(batch)*2)
		if isSQLiteDialect(engine) {
			sb.WriteString(`INSERT INTO station_tags (stationuuid, tag) VALUES `)
			for i, r := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				sb.WriteString("(?,?)")
				args = append(args, r.uuid, r.tag)
			}
			sb.WriteString(` ON CONFLICT DO NOTHING`)
		} else {
			sb.WriteString(`insert station_tags [ `)
			for i, r := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				p := len(args)
				fmt.Fprintf(&sb, `{ stationuuid = $%d, tag = $%d }`, p+1, p+2)
				args = append(args, r.uuid, r.tag)
			}
			sb.WriteString(` ] on conflict do nothing`)
		}
		if _, err := ex.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

func loadLanguages(ctx context.Context, ex execer, engine string, stations []station) error {
	for start := 0; start < len(stations); start += loadBatch {
		batch := stations[start:min(start+loadBatch, len(stations))]
		var sb strings.Builder
		args := make([]any, 0, len(batch)*2)
		if isSQLiteDialect(engine) {
			sb.WriteString(`INSERT INTO station_languages (stationuuid, language) VALUES `)
			for i, s := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				sb.WriteString("(?,?)")
				args = append(args, s.UUID, s.Language)
			}
			sb.WriteString(` ON CONFLICT DO NOTHING`)
		} else {
			sb.WriteString(`insert station_languages [ `)
			for i, s := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				p := len(args)
				fmt.Fprintf(&sb, `{ stationuuid = $%d, language = $%d }`, p+1, p+2)
				args = append(args, s.UUID, s.Language)
			}
			sb.WriteString(` ] on conflict do nothing`)
		}
		if _, err := ex.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// loadHistory seeds up to historySeed rows so the unique-index point lookup has
// content to find.
func loadHistory(ctx context.Context, ex execer, engine string, stations []station) error {
	const historySeed = 5000
	n := min(len(stations), historySeed)
	for start := 0; start < n; start += loadBatch {
		batch := stations[start:min(start+loadBatch, n)]
		var sb strings.Builder
		args := make([]any, 0, len(batch))
		if isSQLiteDialect(engine) {
			sb.WriteString(`INSERT INTO history (stationuuid) VALUES `)
			for i, s := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				sb.WriteString("(?)")
				args = append(args, s.UUID)
			}
		} else {
			sb.WriteString(`insert history [ `)
			for i, s := range batch {
				if i > 0 {
					sb.WriteString(",")
				}
				fmt.Fprintf(&sb, `{ stationuuid = $%d }`, len(args)+1)
				args = append(args, s.UUID)
			}
			sb.WriteString(` ]`)
		}
		if _, err := ex.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// verifyAll runs every case's verify query on both engines and compares the
// canonical results. It returns false on any mismatch or error.
func verifyAll(ctx context.Context, cases []benchCase, dbs map[string]*sql.DB, engines []string) bool {
	if len(engines) < 2 {
		fmt.Println("verify: needs both engines; pass -engine both")
		return true
	}
	ref, other := engines[0], engines[1]
	ok := true
	checked := 0
	for _, c := range cases {
		if c.verify == nil || c.ghalaOnly {
			continue
		}
		checked++
		want, err := c.verify(ctx, dbs[ref], ref)
		if err != nil {
			fmt.Printf("verify %-20s %-7s ERROR: %v\n", c.name, ref, err)
			ok = false
			continue
		}
		got, err := c.verify(ctx, dbs[other], other)
		if err != nil {
			fmt.Printf("verify %-20s %-7s ERROR: %v\n", c.name, other, err)
			ok = false
			continue
		}
		if want != got {
			fmt.Printf(
				"verify %-20s MISMATCH\n  %s: %s\n  %s: %s\n",
				c.name, ref, preview(want), other, preview(got),
			)
			ok = false
		}
	}
	if ok {
		fmt.Printf("verify: %d cases match\n", checked)
	}
	return ok
}

// preview truncates a canonical rendering for display.
func preview(s string) string {
	const max = 400
	if len(s) <= max {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf("%q… (%d bytes)", s[:max], len(s))
}

// printTables prints one table per case kind. With two engines it shows each
// engine's p50/p99 and the ghala/sqlite ratio; with one it shows the full
// percentile set and allocation counts.
func printTables(cases []benchCase, byEngine map[string]map[string]stats, engines []string) {
	two := len(engines) == 2
	for _, k := range []kind{kLookup, kScan, kAggregate, kFeature} {
		var rows []benchCase
		for _, c := range cases {
			if c.kind == k {
				rows = append(rows, c)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Printf("\n=== %s ===\n", kindTitle(k))
		if two {
			a, b := engines[0], engines[1]
			fmt.Printf(
				"%-26s %11s %11s %8s %11s %11s %8s %10s\n",
				"case", a+" p50", b+" p50", "p50 x", a+" p99", b+" p99", "p99 x", b+" allocs",
			)
			for _, c := range rows {
				if c.ghalaOnly {
					sb := byEngine["ghala"][c.name]
					if sb.err != nil {
						fmt.Printf("%-26s ERROR: %v\n", c.name, sb.err)
						continue
					}
					fmt.Printf(
						"%-26s %11s %11s %8s %11s %11s %8s %10d\n",
						c.name, "-", dur(sb.p50), "-", "-", dur(sb.p99), "-", sb.allocsPerOp,
					)
					continue
				}
				sa, sb := byEngine[a][c.name], byEngine[b][c.name]
				if sa.err != nil || sb.err != nil {
					fmt.Printf("%-26s ERROR: %v %v\n", c.name, sa.err, sb.err)
					continue
				}
				fmt.Printf(
					"%-26s %11s %11s %8s %11s %11s %8s %10d\n",
					c.name,
					dur(sa.p50), dur(sb.p50), ratio(sb.p50, sa.p50),
					dur(sa.p99), dur(sb.p99), ratio(sb.p99, sa.p99),
					sb.allocsPerOp,
				)
			}
		} else {
			e := engines[0]
			fmt.Printf(
				"%-26s %11s %11s %11s %11s %10s %10s\n",
				"case", "p50", "p95", "p99", "mean", "allocs/op", "B/op",
			)
			for _, c := range rows {
				if c.ghalaOnly && e != "ghala" {
					continue
				}
				s := byEngine[e][c.name]
				if s.err != nil {
					fmt.Printf("%-26s ERROR: %v\n", c.name, s.err)
					continue
				}
				fmt.Printf(
					"%-26s %11s %11s %11s %11s %10d %10d\n",
					c.name, dur(s.p50), dur(s.p95), dur(s.p99), dur(s.mean), s.allocsPerOp, s.bytesPerOp,
				)
			}
		}
	}
}

func kindTitle(k kind) string {
	switch k {
	case kLookup:
		return "Lookups & writes (primary gate)"
	case kScan:
		return "Scans & projections (allocation target)"
	case kAggregate:
		return "Aggregates & joins"
	default:
		return "Features, rich types & storage lifecycle"
	}
}

// printPlans runs each read case's plan query and prints the result. On ghala
// this is `explain analyze`, which executes the pipeline and reports per-operator
// actual rows and wall time; on sqlite it is `EXPLAIN QUERY PLAN`.
func printPlans(ctx context.Context, cases []benchCase, dbs map[string]*sql.DB, engines []string) {
	fmt.Printf("\n=== plans ===\n")
	for _, c := range cases {
		if c.explain == nil {
			continue
		}
		for _, e := range engines {
			if c.ghalaOnly && e != "ghala" {
				continue
			}
			if c.reset != nil {
				if err := c.reset(ctx, dbs[e], e); err != nil {
					fmt.Printf("\n--- %s [%s] ---\nERROR reset: %v\n", c.name, e, err)
					continue
				}
			}
			query, args := c.explain(e)
			fmt.Printf("\n--- %s [%s] ---\n", c.name, e)
			rows, err := dbs[e].QueryContext(ctx, query, args...)
			if err != nil {
				fmt.Printf("ERROR: %v\n", err)
				continue
			}
			cols, err := rows.Columns()
			if err != nil {
				_ = rows.Close()
				fmt.Printf("ERROR: %v\n", err)
				continue
			}
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			for rows.Next() {
				if err := rows.Scan(ptrs...); err != nil {
					break
				}
				parts := make([]string, len(vals))
				for i, v := range vals {
					parts[i] = fmt.Sprintf("%v", v)
				}
				fmt.Println(strings.Join(parts, "\t"))
			}
			if err := rows.Err(); err != nil {
				fmt.Printf("ERROR: %v\n", err)
			}
			_ = rows.Close()
		}
	}
}

// startCPUProfile begins CPU profiling to path, returning a stop function. An
// empty path is a no-op.
func startCPUProfile(path string) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		pprof.StopCPUProfile()
		_ = f.Close()
	}, nil
}

// writeHeapProfile writes a heap profile to path. An empty path is a no-op.
func writeHeapProfile(path string) error {
	if path == "" {
		return nil
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	runtime.GC()
	return pprof.WriteHeapProfile(f)
}

// dur renders a duration in the most readable unit.
func dur(d time.Duration) string {
	switch {
	case d == 0:
		return "0"
	case d < time.Microsecond:
		return fmt.Sprintf("%dns", d.Nanoseconds())
	case d < time.Millisecond:
		return fmt.Sprintf("%.1fµs", float64(d.Nanoseconds())/1e3)
	case d < time.Second:
		return fmt.Sprintf("%.2fms", float64(d.Nanoseconds())/1e6)
	default:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
}

// ratio renders a/b, or "-" when b is zero.
func ratio(a, b time.Duration) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f", float64(a)/float64(b))
}

// meta describes the machine and configuration a results file was produced with.
type meta struct {
	Timestamp   string `json:"timestamp"`
	GoVersion   string `json:"go_version"`
	GOOS        string `json:"goos"`
	GOARCH      string `json:"goarch"`
	Machine     string `json:"machine"`
	Stations    int    `json:"stations"`
	Iters       int    `json:"iters"`
	Warmup      int    `json:"warmup"`
	Concurrency int    `json:"concurrency"`
	Durability  string `json:"durability"`
	SQLiteSync  string `json:"sqlite_sync"`
}

// caseResult is one case's measured result for one engine.
type caseResult struct {
	Name        string  `json:"name"`
	Kind        string  `json:"kind"`
	Engine      string  `json:"engine"`
	P50Ms       float64 `json:"p50_ms"`
	P95Ms       float64 `json:"p95_ms"`
	P99Ms       float64 `json:"p99_ms"`
	MeanMs      float64 `json:"mean_ms"`
	AllocsPerOp uint64  `json:"allocs_per_op"`
	BytesPerOp  uint64  `json:"bytes_per_op"`
	Error       string  `json:"error,omitempty"`
}

// report is the machine-readable results file.
type report struct {
	Meta  meta         `json:"meta"`
	Cases []caseResult `json:"cases"`
}

func buildReport(
	cases []benchCase,
	byEngine map[string]map[string]stats,
	engines []string,
	n, iters, warmup, concurrency int,
	durability, sqliteSync string,
) report {
	rep := report{Meta: meta{
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
		GoVersion:   runtime.Version(),
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
		Machine:     machineName(),
		Stations:    n,
		Iters:       iters,
		Warmup:      warmup,
		Concurrency: concurrency,
		Durability:  durability,
		SQLiteSync:  sqliteSync,
	}}
	for _, c := range cases {
		for _, e := range engines {
			if c.ghalaOnly && e != "ghala" {
				continue
			}
			s := byEngine[e][c.name]
			cr := caseResult{
				Name:        c.name,
				Kind:        c.kind.String(),
				Engine:      e,
				P50Ms:       ms(s.p50),
				P95Ms:       ms(s.p95),
				P99Ms:       ms(s.p99),
				MeanMs:      ms(s.mean),
				AllocsPerOp: s.allocsPerOp,
				BytesPerOp:  s.bytesPerOp,
			}
			if s.err != nil {
				cr.Error = s.err.Error()
			}
			rep.Cases = append(rep.Cases, cr)
		}
	}
	return rep
}

func writeReportFile(path string, rep report) error {
	data, err := json.Marshal(rep, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func ms(d time.Duration) float64 {
	return float64(d.Nanoseconds()) / 1e6
}

// dataDir resolves benchmarks/data relative to this source file, so the default
// output path does not depend on the working directory.
func dataDir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return filepath.Join("..", "data")
	}
	return filepath.Join(filepath.Dir(file), "..", "data")
}

// machineName is a filesystem-safe identifier for the current machine, used as
// the default results filename.
func machineName() string {
	if model := cpuModel(); model != "" {
		return runtime.GOOS + "-" + runtime.GOARCH + "-" + slug(model)
	}
	return runtime.GOOS + "-" + runtime.GOARCH
}

// cpuModel returns the CPU brand string, or "" when it cannot be read.
func cpuModel() string {
	switch runtime.GOOS {
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "sysctl", "-n", "machdep.cpu.brand_string").Output()
		if err == nil {
			return strings.TrimSpace(string(out))
		}
	case "linux":
		data, err := os.ReadFile("/proc/cpuinfo")
		if err != nil {
			return ""
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if name, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "model name" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

// slug lowercases s and replaces runs of non-alphanumeric characters with a
// single dash, for use in a filename.
func slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
