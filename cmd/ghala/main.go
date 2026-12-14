package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"ghala.dev"
)

const importCSVMaxRows = 100

// version is injected at build time via -ldflags "-X main.version=..."
var version = ""

var (
	queryFormats  = []string{"table", "csv", "json", "jsonl"}
	recordFormats = []string{"table", "json", "jsonl"}
)

type commonFlags struct {
	dbPath                string
	socketPath            string
	keyHex                string
	keyFile               string
	keyStdin              bool
	readOnly              bool
	defaultReadOnly       bool
	noCreate              bool
	durability            string
	busyTimeout           time.Duration
	cacheSize             int64
	workMem               string
	maxWALSize            int64
	maxValueBytes         int64
	autoCheckpoint        int64
	disableAutoCheckpoint bool
	reservedBytes         int
	planCacheSize         int
	format                string
	allowedFormats        []string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func formatCLIVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == "dev" {
		return "ghala dev"
	}
	if v[0] >= '0' && v[0] <= '9' {
		v = "v" + v
	}
	return "ghala " + v
}

func resolveCLIVersion(injected string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	if strings.TrimSpace(injected) != "" {
		return formatCLIVersion(injected)
	}
	if readBuildInfo != nil {
		if info, ok := readBuildInfo(); ok && info != nil {
			if info.Main.Version != "" && info.Main.Version != "(devel)" {
				return formatCLIVersion(info.Main.Version)
			}
			var rev, modified string
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					rev = s.Value
				case "vcs.modified":
					modified = s.Value
				}
			}
			if rev != "" {
				if len(rev) > 7 {
					rev = rev[:7]
				}
				if modified == "true" {
					rev += "-dirty"
				}
				return "ghala dev (" + rev + ")"
			}
		}
	}
	return "ghala dev"
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "version", "-v", "--version":
		_, _ = fmt.Fprintln(stdout, resolveCLIVersion(version, debug.ReadBuildInfo))
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	}

	ctx := context.Background()
	if sub != "repl" {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, shutdownSignals()...)
		defer stop()
	}

	if err := dispatchSubcommand(ctx, sub, rest, stdin, stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "ghala %s: %v\n", sub, err)
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: ghala <command> [flags] [args]

Commands:
  version      Print Ghala CLI version
  exec         Execute PRQL statements from argument or stdin
  query        Run a PRQL query and stream results (table, csv, json, jsonl)
  explain      Show logical/physical query plan (--analyze executes and reports stats)
  schema       Print database DDL schema
  stats        Print live pager and plan-cache statistics
  inspect      Inspect database header, WAL, page, or freelist offline read-only
  doctor       Collect a read-only sanitized diagnostic support bundle
  verify       Verify database file pages and indexes offline/online
  backup       Write a consistent database backup to destination path
  vacuum       Compact database pages, reclaim freelist, and rotate encryption salt
  dump         Stream database schema and data as PRQL statements
  restore      Restore a database atomically from PRQL statements on stdin or file
  import-csv   Import a CSV file into a table
  repl         Start an interactive PRQL shell session`)
}

func dispatchSubcommand(
	ctx context.Context,
	sub string,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) error {
	switch sub {
	case "exec":
		return runExec(ctx, args, stdin, stdout, stderr)
	case "query":
		return runQuery(ctx, args, stdin, stdout, stderr)
	case "explain":
		return runExplain(ctx, args, stdin, stdout, stderr)
	case "schema":
		return runSchema(ctx, args, stdin, stdout, stderr)
	case "stats":
		return runStats(ctx, args, stdin, stdout, stderr)
	case "inspect":
		return runInspect(args, stdin, stdout, stderr)
	case "doctor":
		return runDoctor(ctx, args, stdin, stdout, stderr)
	case "verify":
		return runVerify(ctx, args, stdin, stdout, stderr)
	case "backup":
		return runBackup(ctx, args, stdin, stdout, stderr)
	case "vacuum":
		return runVacuum(ctx, args, stdin, stdout, stderr)
	case "dump":
		return runDump(ctx, args, stdin, stdout, stderr)
	case "restore":
		return runRestore(ctx, args, stdin, stdout, stderr)
	case "import-csv":
		return runImportCSV(ctx, args, stdin, stdout, stderr)
	case "repl":
		return runREPL(ctx, args, stdin, stdout, stderr)
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown command %q", sub)
	}
}

type stdinMode uint8

const (
	stdinNever stdinMode = iota
	stdinAlways
	stdinIfNoArgs
	stdinIfMissingOrDash
)

const maxCLIKeyBytes = 4096

func newFlagSet(
	name string,
	allowedFormats []string,
	defaultReadOnly bool,
	stderr io.Writer,
) (*flag.FlagSet, *commonFlags) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := &commonFlags{
		durability:      "os-crash",
		defaultReadOnly: defaultReadOnly,
		readOnly:        defaultReadOnly,
		allowedFormats:  allowedFormats,
	}
	fs.StringVar(&cf.dbPath, "db", "", "database file path or :memory:")
	fs.StringVar(
		&cf.keyHex,
		"key-hex",
		"",
		"64-hex-character AES-256-GCM encryption key (legacy; visible to local process listings)",
	)
	fs.StringVar(
		&cf.keyFile,
		"key-file",
		"",
		"path to encryption key file (raw 32 bytes or 64 hex characters)",
	)
	fs.BoolVar(&cf.keyStdin, "key-stdin", false, "read 64-hex-character encryption key line from stdin")
	fs.BoolVar(&cf.readOnly, "read-only", defaultReadOnly, "open database in read-only mode")
	fs.BoolVar(&cf.noCreate, "no-create", false, "require database file to already exist")
	fs.StringVar(&cf.durability, "durability", "os-crash", "WAL durability: process-crash, os-crash, power-loss")
	fs.DurationVar(&cf.busyTimeout, "busy-timeout", 0, "write lock wait timeout (default 5s; explicit 0 disables wait)")
	fs.Int64Var(&cf.cacheSize, "cache-size", 0, "buffer pool size in bytes")
	fs.StringVar(&cf.workMem, "work-mem", "", `per-query working memory limit in bytes or "unlimited"`)
	fs.Int64Var(&cf.maxWALSize, "max-wal-size", 0, "maximum WAL size in bytes before backpressure")
	fs.Int64Var(&cf.maxValueBytes, "max-value-bytes", 0, "maximum TOASTed value size in bytes")
	fs.Int64Var(&cf.autoCheckpoint, "auto-checkpoint", 0, "WAL page threshold triggering auto-checkpoint")
	fs.BoolVar(&cf.disableAutoCheckpoint, "disable-auto-checkpoint", false, "disable automatic WAL checkpointing")
	fs.IntVar(&cf.reservedBytes, "reserved-bytes", 0, "per-page reserved byte count")
	fs.IntVar(&cf.planCacheSize, "plan-cache-size", 0, "compiled query plan cache capacity (0 disables)")
	if len(allowedFormats) > 0 {
		cf.format = allowedFormats[0]
		fs.StringVar(&cf.format, "format", allowedFormats[0], "output format: "+strings.Join(allowedFormats, ", "))
	}
	return fs, cf
}

func validateSocketOnlyFlags(cf *commonFlags, setFlags map[string]bool) error {
	if strings.TrimSpace(cf.socketPath) == "" {
		return errors.New("--socket requires a non-empty socket path")
	}
	if setFlags["db"] || cf.dbPath != "" {
		return errors.New("cannot combine --db and --socket")
	}
	disallowed := []string{
		"key-hex",
		"key-file",
		"key-stdin",
		"read-only",
		"no-create",
		"durability",
		"busy-timeout",
		"cache-size",
		"work-mem",
		"max-wal-size",
		"max-value-bytes",
		"auto-checkpoint",
		"disable-auto-checkpoint",
		"reserved-bytes",
		"plan-cache-size",
	}
	for _, name := range disallowed {
		if setFlags[name] {
			return fmt.Errorf("--%s cannot be used with --socket", name)
		}
	}
	return nil
}

func parseCommonFlags(
	fs *flag.FlagSet,
	cf *commonFlags,
	args []string,
	forceNoCreate bool,
	stdin io.Reader,
	sMode stdinMode,
) ([]ghala.Option, []string, error) {
	if err := fs.Parse(args); err != nil {
		return nil, nil, err
	}
	if len(cf.allowedFormats) > 0 {
		if err := validateAllowedFormat(cf.format, cf.allowedFormats); err != nil {
			return nil, nil, err
		}
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	if setFlags["socket"] || cf.socketPath != "" {
		if err := validateSocketOnlyFlags(cf, setFlags); err != nil {
			return nil, nil, err
		}
		return nil, fs.Args(), nil
	}
	if cf.dbPath == "" {
		if fs.Lookup("socket") != nil {
			return nil, nil, errors.New("missing required --db or --socket flag")
		}
		return nil, nil, errors.New("missing required --db flag")
	}

	rest := fs.Args()
	stdinConsumed := false
	switch sMode {
	case stdinAlways:
		stdinConsumed = true
	case stdinIfNoArgs:
		stdinConsumed = len(rest) == 0
	case stdinIfMissingOrDash:
		stdinConsumed = len(rest) == 0 || (len(rest) == 1 && rest[0] == "-")
	}

	opts := make([]ghala.Option, 0, 12)
	keyOpt, hasKey, err := resolveEncryptionKey(cf, setFlags, stdin, stdinConsumed)
	if err != nil {
		return nil, nil, err
	}
	if hasKey {
		opts = append(opts, keyOpt)
	}

	readOnly := cf.readOnly
	if cf.defaultReadOnly && !setFlags["read-only"] && cf.dbPath == ":memory:" {
		readOnly = false
	}
	if readOnly {
		opts = append(opts, ghala.WithReadOnly(true))
	}
	if (cf.noCreate || (forceNoCreate && cf.dbPath != ":memory:")) && !readOnly {
		opts = append(opts, ghala.WithNoCreate(true))
	}
	durOpt, err := parseDurabilityFlag(cf.durability)
	if err != nil {
		return nil, nil, err
	}
	opts = append(opts, durOpt)

	numOpts, err := buildNumericOptions(cf, setFlags)
	if err != nil {
		return nil, nil, err
	}
	opts = append(opts, numOpts...)
	return opts, rest, nil
}

func resolveEncryptionKey(
	cf *commonFlags,
	setFlags map[string]bool,
	stdin io.Reader,
	stdinConsumed bool,
) (ghala.Option, bool, error) {
	key, hasKey, err := resolveRawEncryptionKey(cf, setFlags, stdin, stdinConsumed)
	if err != nil || !hasKey {
		return nil, false, err
	}
	defer clear(key)
	return ghala.WithEncryption(key), true, nil
}

func resolveRawEncryptionKey(
	cf *commonFlags,
	setFlags map[string]bool,
	stdin io.Reader,
	stdinConsumed bool,
) ([]byte, bool, error) {
	if setFlags["key-file"] && strings.TrimSpace(cf.keyFile) == "" {
		return nil, false, errors.New("--key-file requires a non-empty file path")
	}
	if setFlags["key-hex"] && strings.TrimSpace(cf.keyHex) == "" {
		return nil, false, errors.New("--key-hex must be 64 hexadecimal characters (32 bytes)")
	}
	envKeyHex := os.Getenv("GHALA_KEY_HEX")
	hasEnvKey := strings.TrimSpace(envKeyHex) != ""
	sources := 0
	for _, set := range []bool{setFlags["key-hex"], setFlags["key-file"], cf.keyStdin, hasEnvKey} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return nil, false, errors.New(
			"specify at most one encryption key source (--key-file, --key-stdin, GHALA_KEY_HEX, or --key-hex)",
		)
	}
	if sources == 0 {
		return nil, false, nil
	}

	if cf.keyFile != "" {
		f, err := openCLIInputFile(cf.keyFile)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = f.Close() }()
		buf, err := io.ReadAll(io.LimitReader(f, maxCLIKeyBytes+1))
		defer clear(buf)
		if err != nil {
			return nil, false, err
		}
		if len(buf) > maxCLIKeyBytes {
			return nil, false, fmt.Errorf("--key-file exceeds maximum size of %d bytes", maxCLIKeyBytes)
		}
		// Check exact 32-byte binary keys before trimming whitespace so raw 0x20/0x0a key bytes stay intact.
		if len(buf) == 32 {
			key := make([]byte, 32)
			copy(key, buf)
			return key, true, nil
		}
		key, err := decodeHexKeyBytes(buf, "--key-file")
		if err != nil {
			return nil, false, errors.New("--key-file must contain 32 raw bytes or 64 hexadecimal characters")
		}
		return key, true, nil
	}

	if cf.keyStdin {
		if stdinConsumed {
			return nil, false, errors.New("--key-stdin cannot be used when command input is also read from stdin")
		}
		if stdin == nil {
			return nil, false, errors.New("no stdin reader provided for --key-stdin")
		}
		br := bufio.NewReader(io.LimitReader(stdin, maxCLIKeyBytes+1))
		line, err := br.ReadBytes('\n')
		defer clear(line)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		if len(line) > maxCLIKeyBytes {
			return nil, false, errors.New("--key-stdin line exceeds maximum length")
		}
		key, err := decodeHexKeyBytes(line, "--key-stdin")
		return key, err == nil, err
	}

	if hasEnvKey {
		raw := []byte(envKeyHex)
		defer clear(raw)
		key, err := decodeHexKeyBytes(raw, "GHALA_KEY_HEX")
		return key, err == nil, err
	}

	raw := []byte(cf.keyHex)
	defer clear(raw)
	key, err := decodeHexKeyBytes(raw, "--key-hex")
	return key, err == nil, err
}

func decodeHexKeyBytes(raw []byte, srcName string) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) != 64 {
		return nil, fmt.Errorf("%s must be 64 hexadecimal characters (32 bytes)", srcName)
	}
	key := make([]byte, 32)
	if _, err := hex.Decode(key, trimmed); err != nil {
		clear(key)
		return nil, fmt.Errorf("%s must be 64 hexadecimal characters (32 bytes)", srcName)
	}
	return key, nil
}

func parseDurabilityFlag(mode string) (ghala.Option, error) {
	switch mode {
	case "process-crash":
		return ghala.WithDurability(ghala.DurabilityProcessCrash), nil
	case "os-crash":
		return ghala.WithDurability(ghala.DurabilityOSCrash), nil
	case "power-loss":
		return ghala.WithDurability(ghala.DurabilityPowerLoss), nil
	default:
		return nil, fmt.Errorf("invalid --durability %q", mode)
	}
}

func buildNumericOptions(cf *commonFlags, setFlags map[string]bool) ([]ghala.Option, error) {
	var opts []ghala.Option
	if setFlags["busy-timeout"] {
		if cf.busyTimeout < 0 {
			return nil, fmt.Errorf("negative --busy-timeout %v", cf.busyTimeout)
		}
		opts = append(opts, ghala.WithBusyTimeout(cf.busyTimeout))
	}
	if setFlags["cache-size"] {
		if cf.cacheSize < 0 {
			return nil, fmt.Errorf("negative --cache-size %d", cf.cacheSize)
		}
		opts = append(opts, ghala.WithCacheSize(cf.cacheSize))
	}
	if setFlags["work-mem"] {
		trimmed := strings.TrimSpace(cf.workMem)
		if strings.EqualFold(trimmed, "unlimited") {
			opts = append(opts, ghala.WithUnlimitedWorkMem())
		} else {
			n, err := strconv.ParseInt(trimmed, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid --work-mem %q: %w", cf.workMem, err)
			}
			if n < 0 {
				return nil, fmt.Errorf("negative --work-mem %d", n)
			}
			opts = append(opts, ghala.WithWorkMem(n))
		}
	}
	if setFlags["max-wal-size"] {
		if cf.maxWALSize < 0 {
			return nil, fmt.Errorf("negative --max-wal-size %d", cf.maxWALSize)
		}
		opts = append(opts, ghala.WithMaxWALSize(cf.maxWALSize))
	}
	if setFlags["max-value-bytes"] {
		if cf.maxValueBytes < 0 || cf.maxValueBytes > math.MaxUint32 {
			return nil, fmt.Errorf("invalid --max-value-bytes %d", cf.maxValueBytes)
		}
		opts = append(opts, ghala.WithMaxValueBytes(uint32(cf.maxValueBytes)))
	}
	if setFlags["auto-checkpoint"] {
		if cf.autoCheckpoint < 0 || cf.autoCheckpoint > math.MaxUint32 {
			return nil, fmt.Errorf("invalid --auto-checkpoint %d", cf.autoCheckpoint)
		}
		if setFlags["disable-auto-checkpoint"] {
			if (cf.autoCheckpoint == 0 && !cf.disableAutoCheckpoint) ||
				(cf.autoCheckpoint > 0 && cf.disableAutoCheckpoint) {
				return nil, fmt.Errorf(
					"conflicting --auto-checkpoint=%d and --disable-auto-checkpoint=%v",
					cf.autoCheckpoint,
					cf.disableAutoCheckpoint,
				)
			}
		}
		opts = append(opts, ghala.WithAutoCheckpoint(uint32(cf.autoCheckpoint)))
		if cf.autoCheckpoint == 0 {
			opts = append(opts, ghala.WithDisableAutoCheckpoint(true))
		}
	}
	if setFlags["disable-auto-checkpoint"] {
		opts = append(opts, ghala.WithDisableAutoCheckpoint(cf.disableAutoCheckpoint))
	}
	if setFlags["reserved-bytes"] {
		if cf.reservedBytes < 0 || cf.reservedBytes > math.MaxUint16 {
			return nil, fmt.Errorf("invalid --reserved-bytes %d", cf.reservedBytes)
		}
		opts = append(opts, ghala.WithReservedBytes(uint16(cf.reservedBytes)))
	}
	if setFlags["plan-cache-size"] {
		if cf.planCacheSize < 0 {
			return nil, fmt.Errorf("negative --plan-cache-size %d", cf.planCacheSize)
		}
		opts = append(opts, ghala.WithPlanCacheSize(cf.planCacheSize))
	}
	return opts, nil
}

func openDB(ctx context.Context, path string, opts []ghala.Option) (*ghala.DB, error) {
	return ghala.OpenWithContext(ctx, path, opts...)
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

func runExec(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

	res, err := db.Exec(ctx, script)
	if err != nil {
		return err
	}
	if cf.format == "json" || cf.format == "jsonl" {
		out := struct {
			RowsAffected int64 `json:"rows_affected"`
			LastInsertID int64 `json:"last_insert_id"`
		}{res.RowsAffected, res.LastInsertID}
		b, merr := json.Marshal(out)
		if merr != nil {
			return merr
		}
		_, err = fmt.Fprintln(stdout, string(b))
		return err
	}
	_, err = fmt.Fprintf(stdout, "rows_affected=%d last_insert_id=%d\n", res.RowsAffected, res.LastInsertID)
	return err
}

func runQuery(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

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
	fields := strings.Fields(body)
	if len(fields) > 0 && fields[0] == "explain" {
		if analyze {
			afterExplain := strings.TrimLeftFunc(body[len("explain"):], unicode.IsSpace)
			if len(fields) < 2 || fields[1] != "analyze" {
				return prefix + "explain analyze " + afterExplain
			}
		}
		return queryText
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
	var b []byte
	var err error
	if format == "json" {
		b, err = json.Marshal(rep, jsontext.WithIndent("  "))
	} else {
		b, err = json.Marshal(rep)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

func runExplain(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
		rep, err := newDiagClient(cf.socketPath).Explain(ctx, queryText, analyze)
		if err != nil {
			return err
		}
		return writeExplainReport(rep, cf.format, stdout)
	}

	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if cf.format == "json" || cf.format == "jsonl" {
		rep, err := db.Explain(ctx, queryText, ghala.WithExplainAnalyze(analyze))
		if err != nil {
			return err
		}
		return writeExplainReport(rep, cf.format, stdout)
	}

	prepared := prepareExplainQuery(queryText, analyze)
	rows, err := db.Query(ctx, prepared)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var plan string
		if err := rows.Scan(&plan); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(stdout, plan); err != nil {
			return err
		}
	}
	return rows.Err()
}

func runSchema(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

	return db.DumpSchema(ctx, stdout)
}

type statsJSON struct {
	PlanCacheHits    uint64               `json:"cache_hits"`
	PlanCacheMisses  uint64               `json:"cache_misses"`
	PlanCacheEntries int                  `json:"plan_cache_entries"`
	Pager            pagerStatsJSON       `json:"pager"`
	Telemetry        []metricJSON         `json:"telemetry,omitempty"`
	Storage          *[]storageObjectJSON `json:"storage,omitzero"`
}

type storageObjectJSON struct {
	ObjectName    string   `json:"object_name"`
	TableName     string   `json:"table_name"`
	Kind          string   `json:"kind"`
	RootPageID    *uint32  `json:"root_page_id"`
	PageCount     int      `json:"page_count"`
	LeafPages     *int     `json:"leaf_pages"`
	InteriorPages *int     `json:"interior_pages"`
	TreeHeight    *int     `json:"tree_height"`
	ApproxFillPct *float64 `json:"approx_fill_pct"`
	Bytes         int64    `json:"bytes"`
}

type pagerStatsJSON struct {
	CacheHits            uint64 `json:"cache_hits"`
	CacheMisses          uint64 `json:"cache_misses"`
	CacheEvictions       uint64 `json:"cache_evictions"`
	DirtySpills          uint64 `json:"dirty_spills"`
	InPlaceSlotReuses    uint64 `json:"in_place_slot_reuses"`
	WALFramesWritten     uint64 `json:"wal_frames_written"`
	WALFramesCommitted   uint64 `json:"wal_frames_committed"`
	WALFramesReplayed    uint64 `json:"wal_frames_replayed"`
	EncryptedPageWrites  uint64 `json:"encrypted_page_writes"`
	WALSizeBytes         int64  `json:"wal_size_bytes"`
	ActiveReaders        int64  `json:"active_readers"`
	PinnedFrames         int64  `json:"pinned_frames"`
	OldestReaderLSN      uint64 `json:"oldest_reader_lsn"`
	OldestReaderAgeNs    int64  `json:"oldest_reader_age_ns"`
	CheckpointsCompleted uint64 `json:"checkpoints_completed"`
	FreePagesAvailable   uint32 `json:"free_pages_available"`
	FreePagesPending     uint32 `json:"free_pages_pending"`
}

type metricJSON struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

func runStats(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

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
			"checkpoints_completed=%d free_pages=%d free_pages_pending=%d encrypted_page_writes=%d\n",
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
			ObjectName: obj.ObjectName,
			TableName:  obj.TableName,
			Kind:       obj.Kind,
			PageCount:  obj.PageCount,
			Bytes:      obj.Bytes,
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
	if len(st.Telemetry) > 0 {
		payload.Telemetry = make([]metricJSON, len(st.Telemetry))
		for i, m := range st.Telemetry {
			payload.Telemetry[i] = metricJSON{Name: m.Name, Value: m.Value}
		}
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
	payload := buildStatsJSON(st, tableStats, showTables)
	var b []byte
	var err error
	if pretty {
		b, err = json.Marshal(payload, jsontext.WithIndent("  "))
	} else {
		b, err = json.Marshal(payload)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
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
		return err
	}
	return printVerifyReport(rep, cf.format, stdout)
}

func printVerifyReport(rep ghala.VerifyReport, format string, w io.Writer) error {
	if format == "json" || format == "jsonl" {
		payload := struct {
			Verified            bool   `json:"verified"`
			TotalPages          uint32 `json:"total_pages"`
			FreePages           int    `json:"free_pages"`
			TablePages          int    `json:"table_pages"`
			IndexPages          int    `json:"index_pages"`
			ToastPages          int    `json:"toast_pages"`
			SchemaPages         int    `json:"schema_pages"`
			TextIndexPages      int    `json:"text_index_pages"`
			VerifiedTables      int    `json:"verified_tables"`
			VerifiedIndexes     int    `json:"verified_indexes"`
			VerifiedTextIndexes int    `json:"verified_text_indexes"`
		}{
			Verified:            true,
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
		}
		b, merr := json.Marshal(payload)
		if merr != nil {
			return merr
		}
		_, err := fmt.Fprintln(w, string(b))
		return err
	}
	_, err := fmt.Fprintf(
		w,
		"verified: total_pages=%d free_pages=%d tables=%d indexes=%d text_indexes=%d\n",
		rep.TotalPages,
		rep.FreePages,
		rep.VerifiedTables,
		rep.VerifiedIndexes,
		rep.VerifiedTextIndexes,
	)
	return err
}

func runBackup(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

	if err := db.Backup(ctx, rest[0]); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "backed up to %s\n", rest[0])
	return err
}

func runVacuum(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

	if err := db.Vacuum(ctx); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "vacuum complete")
	return err
}

func runDump(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

	return db.Dump(ctx, stdout)
}

func openCLIInputFile(path string) (*os.File, error) {
	cleaned := filepath.Clean(path)
	return os.Open(cleaned) // #nosec G703 -- CLI opens explicit user-supplied input file path
}

func runRestore(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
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
	defer func() { _ = db.Close() }()

	if err := db.Restore(ctx, r); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "restore complete")
	return err
}

type importCSVConfig struct {
	commitEvery   int
	delim         rune
	nullString    string
	hasNullString bool
	createTable   bool
}

func runImportCSV(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs, cf := newFlagSet("import-csv", nil, false, stderr)
	var tableName string
	var noHeader bool
	var delimRaw string
	csvCfg := importCSVConfig{createTable: true}
	fs.StringVar(&tableName, "table", "", "target table name")
	fs.BoolVar(&noHeader, "no-header", false, "CSV has no header row (generates col_1..col_N)")
	fs.IntVar(&csvCfg.commitEvery, "commit-every", 0, "rows per commit transaction (0 = single atomic transaction)")
	fs.StringVar(&delimRaw, "delimiter", ",", `single-character field delimiter (supports \t for tab)`)
	fs.StringVar(
		&csvCfg.nullString,
		"null-string",
		"",
		"field value treated as NULL (omit to keep empty fields as empty text)",
	)
	fs.BoolVar(&csvCfg.createTable, "create", true, "create target table with text columns if it does not exist")
	opts, rest, err := parseCommonFlags(fs, cf, args, false, stdin, stdinIfMissingOrDash)
	if err != nil {
		return err
	}
	if strings.TrimSpace(tableName) == "" {
		return errors.New("missing required --table flag")
	}
	if csvCfg.commitEvery < 0 {
		return fmt.Errorf("negative --commit-every %d", csvCfg.commitEvery)
	}
	delim, err := parseCSVDelimiter(delimRaw)
	if err != nil {
		return err
	}
	csvCfg.delim = delim
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "null-string" {
			csvCfg.hasNullString = true
		}
	})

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
		return errors.New("no CSV input provided")
	}

	cr := csv.NewReader(r)
	cr.Comma = csvCfg.delim
	firstRow, err := cr.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("CSV input is empty")
		}
		return err
	}
	headers, firstData := resolveCSVHeaders(firstRow, noHeader)

	quotedTable, quotedCols, err := validateAndQuoteCSVIdents(tableName, headers)
	if err != nil {
		return err
	}

	db, err := openDB(ctx, cf.dbPath, opts)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	inserted, err := importCSVRows(ctx, db, quotedTable, quotedCols, firstData, cr, csvCfg)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "imported %d rows into %s\n", inserted, tableName)
	return err
}

func parseCSVDelimiter(raw string) (rune, error) {
	if raw == `\t` {
		return '\t', nil
	}
	r, size := utf8.DecodeRuneInString(raw)
	if raw == "" || r == utf8.RuneError || size != len(raw) || r == '\r' || r == '\n' || r == '"' {
		return 0, fmt.Errorf("invalid --delimiter %q: must be a single valid character or \\t", raw)
	}
	return r, nil
}

func resolveCSVHeaders(firstRow []string, noHeader bool) (headers, firstData []string) {
	if !noHeader {
		headers = make([]string, len(firstRow))
		for i, col := range firstRow {
			col = strings.TrimSpace(col)
			if col == "" {
				col = "col_" + strconv.Itoa(i+1)
			}
			headers[i] = col
		}
		return headers, nil
	}
	headers = make([]string, len(firstRow))
	for i := range firstRow {
		headers[i] = "col_" + strconv.Itoa(i+1)
	}
	return headers, firstRow
}

func validateAndQuoteCSVIdents(tableName string, headers []string) (string, []string, error) {
	quotedTable, err := formatPRQLIdent(tableName)
	if err != nil {
		return "", nil, fmt.Errorf("invalid table name: %w", err)
	}
	quotedCols := make([]string, len(headers))
	for i, h := range headers {
		quotedCols[i], err = formatPRQLIdent(h)
		if err != nil {
			return "", nil, fmt.Errorf("invalid CSV column header %d: %w", i+1, err)
		}
	}
	return quotedTable, quotedCols, nil
}

func importCSVRows(
	ctx context.Context,
	db *ghala.DB,
	quotedTable string,
	quotedCols []string,
	firstData []string,
	cr *csv.Reader,
	cfg importCSVConfig,
) (int64, error) {
	var createDDL string
	if cfg.createTable {
		colDefs := make([]string, len(quotedCols))
		for i, qc := range quotedCols {
			colDefs[i] = qc + " = text"
		}
		createDDL = fmt.Sprintf("create table if not exists %s { %s }", quotedTable, strings.Join(colDefs, ", "))
	}

	batchRows := max(1, min(importCSVMaxRows, 500/max(1, len(quotedCols))))
	if cfg.commitEvery == 0 {
		var inserted int64
		err := db.Update(ctx, func(tx *ghala.WriteTx) error {
			if createDDL != "" {
				if _, err := tx.Exec(ctx, createDDL); err != nil {
					return err
				}
			}
			batch := make([][]string, 0, batchRows)
			if firstData != nil {
				batch = append(batch, firstData)
				if len(batch) >= batchRows {
					n, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, batch, cfg)
					if berr != nil {
						return berr
					}
					inserted += n
					batch = batch[:0]
				}
			}
			for {
				rec, rerr := cr.Read()
				if errors.Is(rerr, io.EOF) {
					break
				}
				if rerr != nil {
					return rerr
				}
				if len(rec) != len(quotedCols) {
					return fmt.Errorf("CSV row width %d != header width %d", len(rec), len(quotedCols))
				}
				batch = append(batch, rec)
				if len(batch) >= batchRows {
					n, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, batch, cfg)
					if berr != nil {
						return berr
					}
					inserted += n
					batch = batch[:0]
				}
			}
			if len(batch) > 0 {
				n, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, batch, cfg)
				if berr != nil {
					return berr
				}
				inserted += n
			}
			return nil
		})
		return inserted, err
	}

	var inserted int64
	created := createDDL == ""
	chunk := make([][]string, 0, cfg.commitEvery)
	if firstData != nil {
		chunk = append(chunk, firstData)
	}
	commitChunk := func() error {
		if len(chunk) == 0 && created {
			return nil
		}
		var n int64
		err := db.Update(ctx, func(tx *ghala.WriteTx) error {
			if !created {
				if _, derr := tx.Exec(ctx, createDDL); derr != nil {
					return derr
				}
			}
			for start := 0; start < len(chunk); start += batchRows {
				end := min(start+batchRows, len(chunk))
				wrote, berr := flushCSVBatch(ctx, tx, quotedTable, quotedCols, chunk[start:end], cfg)
				if berr != nil {
					return berr
				}
				n += wrote
			}
			return nil
		})
		if err != nil {
			return err
		}
		created = true
		inserted += n
		chunk = chunk[:0]
		return nil
	}
	if len(chunk) >= cfg.commitEvery {
		if err := commitChunk(); err != nil {
			return inserted, err
		}
	}

	for {
		rec, rerr := cr.Read()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return inserted, rerr
		}
		if len(rec) != len(quotedCols) {
			return inserted, fmt.Errorf("CSV row width %d != header width %d", len(rec), len(quotedCols))
		}
		chunk = append(chunk, rec)
		if len(chunk) >= cfg.commitEvery {
			if err := commitChunk(); err != nil {
				return inserted, err
			}
		}
	}
	if err := commitChunk(); err != nil {
		return inserted, err
	}
	return inserted, nil
}

func flushCSVBatch(
	ctx context.Context,
	tx *ghala.WriteTx,
	quotedTable string,
	quotedCols []string,
	batch [][]string,
	cfg importCSVConfig,
) (int64, error) {
	var qb strings.Builder
	args := make([]any, 0, len(batch)*len(quotedCols))
	qb.WriteString("insert ")
	qb.WriteString(quotedTable)
	qb.WriteString(" [")
	paramIdx := 1
	for ri, row := range batch {
		if ri > 0 {
			qb.WriteString(", ")
		}
		qb.WriteString("{ ")
		for ci, col := range quotedCols {
			if ci > 0 {
				qb.WriteString(", ")
			}
			qb.WriteString(col)
			qb.WriteString(" = $")
			qb.WriteString(strconv.Itoa(paramIdx))
			if cfg.hasNullString && row[ci] == cfg.nullString {
				args = append(args, nil)
			} else {
				args = append(args, row[ci])
			}
			paramIdx++
		}
		qb.WriteString(" }")
	}
	qb.WriteByte(']')
	res, err := tx.Exec(ctx, qb.String(), args...)
	if err != nil {
		msg := err.Error()
		if errors.Is(err, ghala.ErrInvalidArgument) &&
			(strings.Contains(msg, "type mismatch") ||
				strings.Contains(msg, "cannot be coerced") ||
				strings.Contains(msg, "value type does not match schema")) {
			return 0, fmt.Errorf(
				"%w (CSV values are imported as text; use 'create table ... from_csv' for typed columns)",
				err,
			)
		}
		return 0, err
	}
	return res.RowsAffected, nil
}

func formatPRQLIdent(name string) (string, error) {
	if name == "" {
		return "", errors.New("identifier cannot be empty")
	}
	if strings.ContainsRune(name, '`') {
		return "", fmt.Errorf("identifier %q cannot contain backticks", name)
	}
	return "`" + name + "`", nil
}
