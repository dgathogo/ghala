package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"ghala.dev"
)

const importCSVMaxRows = 100

// version is injected at build time via -ldflags "-X main.version=..."
var version = ""

var (
	queryFormats  = []string{"table", "csv", "json", "jsonl"}
	recordFormats = []string{"text", "json", "jsonl"}
)

type commonFlags struct {
	dbPath             string
	socketPath         string
	keyFile            string
	keyStdin           bool
	readOnly           bool
	defaultReadOnly    bool
	noCreate           bool
	durability         string
	busyTimeout        time.Duration
	cacheSize          int64
	workMem            string
	maxWALSize         int64
	maxValueBytes      int64
	autoCheckpoint     int64
	reservedBytes      int
	planCacheSize      int
	trackReaderStacks  bool
	slowQueryThreshold time.Duration
	slowQueryCapacity  int
	format             string
	allowedFormats     []string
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
		return runInspect(ctx, args, stdin, stdout, stderr)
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
	fs.Int64Var(&cf.autoCheckpoint, "auto-checkpoint", 0, "WAL page threshold triggering auto-checkpoint (0 disables)")
	fs.IntVar(&cf.reservedBytes, "reserved-bytes", 0, "per-page reserved byte count")
	fs.IntVar(&cf.planCacheSize, "plan-cache-size", 0, "compiled query plan cache capacity (0 disables)")
	fs.BoolVar(&cf.trackReaderStacks, "track-reader-stacks", false, "capture caller stacks on ReadTx creation")
	fs.DurationVar(&cf.slowQueryThreshold, "slow-query-threshold", 0, "minimum duration for slow-query capture")
	fs.IntVar(&cf.slowQueryCapacity, "slow-query-capacity", 0, "slow-query ring buffer capacity (0 disables)")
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
		"reserved-bytes",
		"plan-cache-size",
		"track-reader-stacks",
		"slow-query-threshold",
		"slow-query-capacity",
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
		cf.socketPath = strings.TrimSpace(cf.socketPath)
		return nil, fs.Args(), nil
	}
	cf.dbPath = strings.TrimSpace(cf.dbPath)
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
	if setFlags["read-only"] && setFlags["no-create"] && readOnly && cf.noCreate {
		return nil, nil, fmt.Errorf("%w: --read-only and --no-create cannot both be set", ghala.ErrInvalidArgument)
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
	sources := 0
	for _, set := range []bool{setFlags["key-file"], cf.keyStdin} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return nil, false, errors.New("specify at most one encryption key source (--key-file or --key-stdin)")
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
	parsed, err := ghala.ParseDurabilityMode(mode)
	if err != nil {
		return nil, err
	}
	return ghala.WithDurability(parsed), nil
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
		opts = append(opts, ghala.WithAutoCheckpoint(uint32(cf.autoCheckpoint)))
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
	if setFlags["track-reader-stacks"] {
		opts = append(opts, ghala.WithTrackReaderStacks(cf.trackReaderStacks))
	}
	if setFlags["slow-query-threshold"] || setFlags["slow-query-capacity"] {
		if cf.slowQueryThreshold < 0 {
			return nil, fmt.Errorf("negative --slow-query-threshold %v", cf.slowQueryThreshold)
		}
		if cf.slowQueryCapacity < 0 {
			return nil, fmt.Errorf("negative --slow-query-capacity %d", cf.slowQueryCapacity)
		}
		opts = append(opts, ghala.WithSlowQueryLog(cf.slowQueryThreshold, cf.slowQueryCapacity))
	}
	return opts, nil
}

func openDB(ctx context.Context, path string, opts []ghala.Option) (*ghala.DB, error) {
	return ghala.OpenWithContext(ctx, path, opts...)
}
