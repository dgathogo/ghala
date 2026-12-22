package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"ghala.dev"
)

func closeDB(d *ghala.DB, retErr *error) {
	if d == nil {
		return
	}
	if cerr := d.Close(); cerr != nil {
		if retErr != nil {
			*retErr = errors.Join(*retErr, cerr)
		}
	}
}

func readInputOrArg(rest []string, stdin io.Reader) (string, error) {
	if len(rest) > 0 {
		return strings.Join(rest, " "), nil
	}
	if stdin == nil {
		return "", errors.New("no statement provided")
	}
	b, err := io.ReadAll(stdin)
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(b))
	if text == "" {
		return "", errors.New("empty statement")
	}
	return text, nil
}

func runExec(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("exec", recordFormats, false, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, false, stdin, stdinIfNoArgs)
	if err != nil {
		return err
	}
	script, err := readInputOrArg(rest, stdin)
	if err != nil {
		return err
	}
	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	res, err := db.Exec(ctx, script)
	if err != nil {
		return err
	}
	if cf.format == "json" || cf.format == "jsonl" {
		out := struct {
			RowsAffected int64 `json:"rows_affected"`
			LastInsertID int64 `json:"last_insert_id"`
		}{res.RowsAffected, res.LastInsertID}
		return writeJSONValue(stdout, out, cf.format == "json")
	}
	_, err = fmt.Fprintf(stdout, "rows_affected=%d last_insert_id=%d\n", res.RowsAffected, res.LastInsertID)
	return err
}

func runQuery(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("query", queryFormats, false, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, false, stdin, stdinIfNoArgs)
	if err != nil {
		return err
	}
	queryText, err := readInputOrArg(rest, stdin)
	if err != nil {
		return err
	}
	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	rows, err := db.Query(ctx, queryText)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	return writeRows(rows, cf.format, stdout)
}

func prepareExplainQuery(queryText string, analyze bool) string {
	// Advance past leading Unicode whitespace and `# ...` comments to inspect keywords safely.
	trimmedLeft := strings.TrimLeftFunc(queryText, unicode.IsSpace)
	consumed := len(queryText) - len(trimmedLeft)
	for strings.HasPrefix(queryText[consumed:], "#") {
		nl := strings.IndexByte(queryText[consumed:], '\n')
		if nl < 0 {
			consumed = len(queryText)
			break
		}
		consumed += nl + 1
		restTrimmed := strings.TrimLeftFunc(queryText[consumed:], unicode.IsSpace)
		consumed = len(queryText) - len(restTrimmed)
	}

	prefix := queryText[:consumed]
	body := queryText[consumed:]
	if strings.TrimSpace(body) == "" {
		return ""
	}
	fields := strings.Fields(body)
	if len(fields) > 0 && strings.EqualFold(fields[0], "explain") {
		afterExplain := strings.TrimLeftFunc(body[len("explain"):], unicode.IsSpace)
		if analyze || (len(fields) >= 2 && strings.EqualFold(fields[1], "analyze")) {
			if len(fields) >= 2 && strings.EqualFold(fields[1], "analyze") {
				afterExplain = strings.TrimLeftFunc(afterExplain[len("analyze"):], unicode.IsSpace)
			}
			return prefix + "explain analyze " + afterExplain
		}
		return prefix + "explain " + afterExplain
	}
	if analyze {
		return prefix + "explain analyze " + body
	}
	return prefix + "explain " + body
}

func writeExplainReport(rep *ghala.ExplainReport, format string, w io.Writer) error {
	if format != "json" && format != "jsonl" {
		_, err := fmt.Fprintln(w, rep.Text)
		return err
	}
	return writeJSONValue(w, rep, format == "json")
}

func runExplain(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("explain", []string{"text", "json", "jsonl"}, true, stderr)
	fs.StringVar(&cf.socketPath, "socket", "", "Unix domain socket path for live process diagnostics")
	var analyze bool
	fs.BoolVar(&analyze, "analyze", false, "execute query and include runtime operator metrics")
	opts, rest, err := parseCommonFlags(fs, cf, args, true, stdin, stdinIfNoArgs)
	if err != nil {
		return err
	}
	queryText, err := readInputOrArg(rest, stdin)
	if err != nil {
		return err
	}

	if cf.socketPath != "" {
		client := newDiagClient(cf.socketPath)
		defer client.Close()
		rep, err := client.Explain(ctx, queryText, analyze)
		if err != nil {
			return err
		}
		return writeExplainReport(rep, cf.format, stdout)
	}

	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	var explainOpts []ghala.ExplainOption
	if analyze {
		explainOpts = append(explainOpts, ghala.WithExplainAnalyze(true))
	}
	rep, err := db.Explain(ctx, queryText, explainOpts...)
	if err != nil {
		return err
	}
	return writeExplainReport(rep, cf.format, stdout)
}

func runSchema(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("schema", nil, true, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, true, stdin, stdinNever)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}
	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	return db.DumpSchema(ctx, stdout)
}

func runStats(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("stats", recordFormats, true, stderr)
	fs.StringVar(&cf.socketPath, "socket", "", "Unix domain socket path for live process diagnostics")
	tables := false
	includeToast := true
	fs.BoolVar(&tables, "tables", false, "include per-table, index, FTS, and TOAST storage utilization")
	fs.BoolVar(&includeToast, "include-toast", true, "include column TOAST overflow page scans when --tables is set")
	opts, rest, err := parseCommonFlags(fs, cf, args, true, stdin, stdinNever)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}

	if cf.socketPath != "" {
		client := newDiagClient(cf.socketPath)
		defer client.Close()
		st, err := client.Stats(ctx)
		if err != nil {
			return err
		}
		var tableStats []ghala.StorageObjectStats
		if tables {
			tableStats, err = client.Storage(ctx, includeToast)
			if err != nil {
				return err
			}
		}
		return printStats(st, tableStats, tables, cf.format, stdout)
	}

	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	var tableStats []ghala.StorageObjectStats
	if tables {
		tableStats, err = db.StorageStats(ctx, ghala.WithIncludeToast(includeToast))
		if err != nil {
			return err
		}
	}
	return printStats(db.Stats(), tableStats, tables, cf.format, stdout)
}

func printStats(
	st ghala.Stats,
	tableStats []ghala.StorageObjectStats,
	showTables bool,
	format string,
	w io.Writer,
) error {
	if format == "json" || format == "jsonl" {
		return writeStatsJSON(st, tableStats, showTables, format == "json", w)
	}
	_, err := fmt.Fprintf(
		w,
		"plan_cache_hits=%d plan_cache_misses=%d plan_cache_entries=%d\n"+
			"pager_cache_hits=%d pager_cache_misses=%d dirty_spills=%d "+
			"wal_frames_written=%d wal_frames_replayed=%d wal_size_bytes=%d\n"+
			"active_readers=%d oldest_reader_lsn=%d oldest_reader_age=%s "+
			"checkpoints_completed=%d free_pages=%d free_pages_pending=%d encrypted_page_writes=%d "+
			"background_errors=%d\n",
		st.PlanCacheHits,
		st.PlanCacheMisses,
		st.PlanCacheEntries,
		st.Pager.CacheHits,
		st.Pager.CacheMisses,
		st.Pager.DirtySpills,
		st.Pager.WALFramesWritten,
		st.Pager.WALFramesReplayed,
		st.Pager.WALSizeBytes,
		st.Pager.ActiveReaders,
		st.Pager.OldestReaderLSN,
		st.Pager.OldestReaderAge,
		st.Pager.CheckpointsCompleted,
		st.Pager.FreePagesAvailable,
		st.Pager.FreePagesPending,
		st.Pager.EncryptedPageWrites,
		st.Pager.BackgroundErrors,
	)
	if err != nil || !showTables {
		return err
	}
	if _, err := fmt.Fprintln(w, "storage_objects:"); err != nil {
		return err
	}
	for _, obj := range tableStats {
		fillStr := "-"
		heightStr := "-"
		if obj.HasTreeMetrics {
			fillStr = fmt.Sprintf("%.1f%%", obj.ApproxFillPct)
			heightStr = strconv.Itoa(obj.TreeHeight)
		}
		rootStr := "-"
		if obj.Kind != "toast" && obj.RootPageID != 0 {
			rootStr = strconv.FormatUint(uint64(obj.RootPageID), 10)
		}
		if _, err := fmt.Fprintf(
			w,
			"  object=%s table=%s kind=%s root=%s pages=%d height=%s fill=%s bytes=%d\n",
			obj.ObjectName,
			obj.TableName,
			obj.Kind,
			rootStr,
			obj.PageCount,
			heightStr,
			fillStr,
			obj.Bytes,
		); err != nil {
			return err
		}
	}
	return nil
}

func buildStorageObjectsJSON(tableStats []ghala.StorageObjectStats) []storageObjectJSON {
	storage := make([]storageObjectJSON, len(tableStats))
	for i, obj := range tableStats {
		item := storageObjectJSON{
			ObjectName:     obj.ObjectName,
			TableName:      obj.TableName,
			Kind:           obj.Kind,
			PageCount:      obj.PageCount,
			HasTreeMetrics: obj.HasTreeMetrics,
			Bytes:          obj.Bytes,
		}
		if obj.Kind != "toast" && obj.RootPageID != 0 {
			rp := obj.RootPageID
			item.RootPageID = &rp
		}
		if obj.HasTreeMetrics {
			lp := obj.LeafPages
			ip := obj.InteriorPages
			th := obj.TreeHeight
			fp := obj.ApproxFillPct
			item.LeafPages = &lp
			item.InteriorPages = &ip
			item.TreeHeight = &th
			item.ApproxFillPct = &fp
		}
		storage[i] = item
	}
	return storage
}

func buildStatsJSON(
	st ghala.Stats,
	tableStats []ghala.StorageObjectStats,
	showTables bool,
) statsJSON {
	payload := statsJSON{
		PlanCacheHits:    st.PlanCacheHits,
		PlanCacheMisses:  st.PlanCacheMisses,
		PlanCacheEntries: st.PlanCacheEntries,
		Pager: pagerStatsJSON{
			CacheHits:            st.Pager.CacheHits,
			CacheMisses:          st.Pager.CacheMisses,
			CacheEvictions:       st.Pager.CacheEvictions,
			DirtySpills:          st.Pager.DirtySpills,
			InPlaceSlotReuses:    st.Pager.InPlaceSlotReuses,
			WALFramesWritten:     st.Pager.WALFramesWritten,
			WALFramesCommitted:   st.Pager.WALFramesCommitted,
			WALFramesReplayed:    st.Pager.WALFramesReplayed,
			BackgroundErrors:     st.Pager.BackgroundErrors,
			EncryptedPageWrites:  st.Pager.EncryptedPageWrites,
			WALSizeBytes:         st.Pager.WALSizeBytes,
			ActiveReaders:        st.Pager.ActiveReaders,
			PinnedFrames:         st.Pager.PinnedFrames,
			OldestReaderLSN:      st.Pager.OldestReaderLSN,
			OldestReaderAgeNs:    st.Pager.OldestReaderAge.Nanoseconds(),
			CheckpointsCompleted: st.Pager.CheckpointsCompleted,
			FreePagesAvailable:   st.Pager.FreePagesAvailable,
			FreePagesPending:     st.Pager.FreePagesPending,
		},
	}
	payload.Telemetry = make([]metricJSON, len(st.Telemetry))
	for i, m := range st.Telemetry {
		payload.Telemetry[i] = metricJSON{Name: m.Name, Value: m.Value, Kind: string(m.Kind)}
	}
	if showTables {
		storage := buildStorageObjectsJSON(tableStats)
		payload.Storage = &storage
	}
	return payload
}

func writeStatsJSON(
	st ghala.Stats,
	tableStats []ghala.StorageObjectStats,
	showTables bool,
	pretty bool,
	w io.Writer,
) error {
	return writeJSONValue(w, buildStatsJSON(st, tableStats, showTables), pretty)
}

func runVerify(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs, cf := newFlagSet("verify", recordFormats, false, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, false, stdin, stdinNever)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}
	rep, err := ghala.VerifyFile(ctx, cf.dbPath, opts...)
	if err != nil {
		if rep.TotalPages > 0 {
			_ = printVerifyReport(rep, false, cf.format, stdout)
		}
		return err
	}
	return printVerifyReport(rep, true, cf.format, stdout)
}

func printVerifyReport(rep ghala.VerifyReport, verified bool, format string, w io.Writer) error {
	if format == "json" || format == "jsonl" {
		payload := struct {
			Verified bool `json:"verified"`
			verifyReportJSON
		}{
			verified,
			verifyReportJSON{
				TotalPages:          rep.TotalPages,
				FreePages:           rep.FreePages,
				TablePages:          rep.TablePages,
				IndexPages:          rep.IndexPages,
				ToastPages:          rep.ToastPages,
				SchemaPages:         rep.SchemaPages,
				TextIndexPages:      rep.TextIndexPages,
				VerifiedTables:      rep.VerifiedTables,
				VerifiedIndexes:     rep.VerifiedIndexes,
				VerifiedTextIndexes: rep.VerifiedTextIndexes,
			},
		}
		return writeJSONValue(w, payload, format == "json")
	}
	prefix := "verified"
	if !verified {
		prefix = "verify_failed"
	}
	_, err := fmt.Fprintf(
		w,
		"%s: total_pages=%d free_pages=%d tables=%d indexes=%d text_indexes=%d\n",
		prefix,
		rep.TotalPages,
		rep.FreePages,
		rep.VerifiedTables,
		rep.VerifiedIndexes,
		rep.VerifiedTextIndexes,
	)
	return err
}

func runBackup(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("backup", nil, false, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, true, stdin, stdinNever)
	if err != nil {
		return err
	}
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return errors.New("backup requires exactly one <destination-path> argument")
	}
	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	if err := db.Backup(ctx, rest[0]); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "backed up to %s\n", rest[0])
	return err
}

func runVacuum(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("vacuum", nil, false, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, true, stdin, stdinNever)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}
	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	if err := db.Vacuum(ctx); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "vacuum complete")
	return err
}

func runDump(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("dump", nil, true, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, true, stdin, stdinNever)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}
	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	return db.Dump(ctx, stdout)
}

func openCLIInputFile(path string) (*os.File, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("input file path cannot be empty")
	}
	cleaned := filepath.Clean(path)
	return os.Open(cleaned) // #nosec G703 -- CLI opens explicit user-supplied input file path
}

func runRestore(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (retErr error) {
	fs, cf := newFlagSet("restore", nil, false, stderr)
	opts, rest, err := parseCommonFlags(fs, cf, args, false, stdin, stdinIfMissingOrDash)
	if err != nil {
		return err
	}
	r := stdin
	if len(rest) == 1 && rest[0] != "-" {
		f, oerr := openCLIInputFile(rest[0])
		if oerr != nil {
			return oerr
		}
		defer func() { _ = f.Close() }()
		r = f
	} else if len(rest) > 1 {
		return fmt.Errorf("unexpected positional arguments: %v", rest)
	}
	if r == nil {
		return errors.New("no restore input provided")
	}

	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer closeDB(db, &retErr)

	if err := db.Restore(ctx, r); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "restore complete")
	return err
}
