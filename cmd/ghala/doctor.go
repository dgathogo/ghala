package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"ghala.dev"
)

type doctorVerifySection struct {
	Skipped  bool              `json:"skipped,omitempty"`
	Verified bool              `json:"verified"`
	Error    string            `json:"error,omitempty"`
	Report   *verifyReportJSON `json:"report,omitempty"`
}

type doctorLiveSection struct {
	Stats       *statsJSON           `json:"stats,omitempty"`
	Readers     []readerJSON         `json:"readers,omitempty"`
	SlowQueries []slowQueryJSON      `json:"slow_queries,omitempty"`
	Storage     *[]storageObjectJSON `json:"storage,omitzero"`
	Errors      []string             `json:"errors,omitempty"`
}

type doctorBundle struct {
	GhalaVersion   string                       `json:"ghala_version"`
	GeneratedAtUTC string                       `json:"generated_at_utc"`
	GoVersion      string                       `json:"go_version"`
	GOOS           string                       `json:"goos"`
	GOARCH         string                       `json:"goarch"`
	NumCPU         int                          `json:"num_cpu"`
	Redacted       bool                         `json:"redacted"`
	Healthy        bool                         `json:"healthy"`
	DBPath         string                       `json:"db_path,omitempty"`
	SocketPath     string                       `json:"socket_path,omitempty"`
	DBSaltRedacted bool                         `json:"db_salt_redacted,omitempty"`
	Header         *ghala.HeaderInspectReport   `json:"header,omitempty"`
	WAL            *ghala.WALInspectReport      `json:"wal,omitempty"`
	Freelist       *ghala.FreelistInspectReport `json:"freelist,omitempty"`
	Verify         *doctorVerifySection         `json:"verify,omitempty"`
	ReadOnlyStats  *statsJSON                   `json:"read_only_stats,omitempty"`
	Live           *doctorLiveSection           `json:"live,omitempty"`
	Errors         []string                     `json:"errors,omitempty"`
}

type doctorFlags struct {
	common         *commonFlags
	outPath        string
	noRedact       bool
	includeStorage bool
	includeToast   bool
	skipVerify     bool
}

func runDoctor(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	df := doctorFlags{
		common: &commonFlags{
			allowedFormats: []string{"json", "jsonl"},
			format:         "json",
		},
	}

	fs.StringVar(&df.common.dbPath, "db", "", "database file path")
	fs.StringVar(&df.common.socketPath, "socket", "", "Unix domain socket path for live diagnostics")
	fs.StringVar(&df.common.keyFile, "key-file", "", "path to encryption key file")
	fs.BoolVar(&df.common.keyStdin, "key-stdin", false, "read 64-hex-character encryption key line from stdin")
	fs.StringVar(&df.outPath, "out", "", "output file path (written with 0600 permissions; defaults to stdout)")
	fs.BoolVar(&df.noRedact, "no-redact", false, "disable path and DBSalt redaction (off by default)")
	fs.BoolVar(&df.includeStorage, "include-storage", true, "include per-table and index storage statistics")
	fs.BoolVar(&df.includeToast, "include-toast", false, "scan TOAST pointers when collecting storage statistics")
	fs.BoolVar(&df.skipVerify, "skip-verify", false, "skip full structural database verification")
	fs.StringVar(&df.common.format, "format", "json", "output format: json, jsonl")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateAllowedFormat(df.common.format, df.common.allowedFormats); err != nil {
		return err
	}
	if len(fs.Args()) > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	df.common.dbPath = strings.TrimSpace(df.common.dbPath)
	df.common.socketPath = strings.TrimSpace(df.common.socketPath)
	if setFlags["db"] && df.common.dbPath == "" {
		return errors.New("--db requires a non-empty file path")
	}
	if setFlags["socket"] && df.common.socketPath == "" {
		return errors.New("--socket requires a non-empty socket path")
	}
	df.outPath = strings.TrimSpace(df.outPath)
	if setFlags["out"] && df.outPath == "" {
		return errors.New("--out requires a non-empty file path")
	}
	if df.common.dbPath == "" && df.common.socketPath == "" {
		return errors.New("missing required --db or --socket flag")
	}
	if df.common.dbPath == ":memory:" {
		return errors.New("doctor requires a persistent database path or --socket")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var inspectOpts []ghala.InspectOption
	openOpts := []ghala.Option{
		ghala.WithReadOnly(true),
		ghala.WithAutoCheckpoint(0),
		ghala.WithBusyTimeout(0),
	}
	key, hasKey, err := resolveRawEncryptionKey(df.common, setFlags, stdin, false)
	if err != nil {
		return err
	}
	if hasKey {
		defer clear(key)
		inspectOpts = append(inspectOpts, ghala.WithInspectKey(key))
		openOpts = append(openOpts, ghala.WithEncryption(key))
	}

	bundle, berr := buildDoctorBundle(ctx, df, inspectOpts, openOpts)
	if berr != nil {
		return berr
	}

	rawJSON, err := marshalJSONValue(&bundle, df.common.format == "json")
	if err != nil {
		return err
	}
	rawJSON = append(rawJSON, '\n')

	if df.outPath != "" {
		return writeFileAtomic0600(df.outPath, rawJSON)
	}
	_, err = stdout.Write(rawJSON)
	return err
}

func writeFileAtomic0600(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".ghala-doctor-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func buildDoctorBundle(
	ctx context.Context,
	df doctorFlags,
	inspectOpts []ghala.InspectOption,
	openOpts []ghala.Option,
) (doctorBundle, error) {
	if err := ctx.Err(); err != nil {
		return doctorBundle{}, err
	}
	redacted := !df.noRedact
	scrubber := newDoctorPathScrubber(df.common.dbPath, df.common.socketPath)
	scrub := func(s string) string {
		if !redacted || s == "" {
			return s
		}
		return scrubber.Replace(s)
	}

	bundle := doctorBundle{
		GhalaVersion:   resolveCLIVersion(version, debug.ReadBuildInfo),
		GeneratedAtUTC: time.Now().UTC().Format(time.RFC3339),
		GoVersion:      runtime.Version(),
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		NumCPU:         runtime.NumCPU(),
		Redacted:       redacted,
		DBPath:         df.common.dbPath,
		SocketPath:     df.common.socketPath,
	}

	if df.common.dbPath != "" {
		if err := collectDoctorDBProbes(ctx, &bundle, df, inspectOpts, openOpts, scrub); err != nil {
			return doctorBundle{}, err
		}
	}
	if df.common.socketPath != "" {
		if err := collectDoctorSocketProbes(ctx, &bundle, df, redacted, scrub); err != nil {
			return doctorBundle{}, err
		}
	}

	if redacted {
		redactDoctorBundle(&bundle, scrub)
	}
	bundle.Healthy = computeDoctorHealth(&bundle)
	return bundle, nil
}

func collectDoctorDBProbes(
	ctx context.Context,
	bundle *doctorBundle,
	df doctorFlags,
	inspectOpts []ghala.InspectOption,
	openOpts []ghala.Option,
	scrub func(string) string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dbPath := df.common.dbPath

	hdr, err := ghala.InspectHeader(dbPath, inspectOpts...)
	if err != nil {
		bundle.Errors = append(bundle.Errors, "header: "+scrub(err.Error()))
	}
	if err == nil || hdr.FileSizeBytes > 0 || hdr.Superblock.Magic != "" {
		bundle.Header = &hdr
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	wal, err := ghala.InspectWAL(dbPath, inspectOpts...)
	if err != nil {
		bundle.Errors = append(bundle.Errors, "wal: "+scrub(err.Error()))
	} else {
		bundle.WAL = &wal
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	fl, err := ghala.InspectFreelist(dbPath, inspectOpts...)
	if err != nil {
		bundle.Errors = append(bundle.Errors, "freelist: "+scrub(err.Error()))
	} else {
		bundle.Freelist = &fl
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if df.skipVerify {
		bundle.Verify = &doctorVerifySection{Skipped: true}
	} else {
		vrep, verr := ghala.VerifyFile(ctx, dbPath, openOpts...)
		if err := ctx.Err(); err != nil {
			return err
		}
		sec := &doctorVerifySection{Verified: verr == nil}
		if verr != nil {
			msg := scrub(verr.Error())
			sec.Error = msg
			bundle.Errors = append(bundle.Errors, "verify: "+msg)
		}
		if verr == nil || vrep != (ghala.VerifyReport{}) {
			sec.Report = &verifyReportJSON{
				TotalPages:          vrep.TotalPages,
				FreePages:           vrep.FreePages,
				TablePages:          vrep.TablePages,
				IndexPages:          vrep.IndexPages,
				ToastPages:          vrep.ToastPages,
				SchemaPages:         vrep.SchemaPages,
				TextIndexPages:      vrep.TextIndexPages,
				VerifiedTables:      vrep.VerifiedTables,
				VerifiedIndexes:     vrep.VerifiedIndexes,
				VerifiedTextIndexes: vrep.VerifiedTextIndexes,
			}
		}
		bundle.Verify = sec
	}

	roDB, err := ghala.OpenWithContext(ctx, dbPath, openOpts...)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		bundle.Errors = append(bundle.Errors, "read_only_open: "+scrub(err.Error()))
		return nil
	}
	defer func() { _ = roDB.Close() }()

	var tableStats []ghala.StorageObjectStats
	showTables := false
	if df.includeStorage {
		ts, serr := roDB.StorageStats(ctx, ghala.WithIncludeToast(df.includeToast))
		if serr != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			bundle.Errors = append(bundle.Errors, "storage: "+scrub(serr.Error()))
		} else {
			tableStats = ts
			showTables = true
		}
	}
	stJSON := buildStatsJSON(roDB.Stats(), tableStats, showTables)
	bundle.ReadOnlyStats = &stJSON
	return nil
}

func collectDoctorSocketProbes(
	ctx context.Context,
	bundle *doctorBundle,
	df doctorFlags,
	redacted bool,
	scrub func(string) string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	client := newDiagClient(df.common.socketPath)
	defer client.Close()
	live := &doctorLiveSection{}

	st, err := client.Stats(ctx)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		msg := "live stats: " + scrub(err.Error())
		live.Errors = append(live.Errors, msg)
		bundle.Errors = append(bundle.Errors, msg)
	} else {
		stJSON := buildStatsJSON(st, nil, false)
		live.Stats = &stJSON
	}

	readers, err := client.Readers(ctx)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		msg := "live readers: " + scrub(err.Error())
		live.Errors = append(live.Errors, msg)
		bundle.Errors = append(bundle.Errors, msg)
	} else {
		out := make([]readerJSON, len(readers))
		for i, r := range readers {
			stack := r.Stack
			if redacted {
				stack = redactStackPaths(stack)
			}
			out[i] = readerJSON{
				ReaderID:                 r.ReaderID,
				SnapshotLSN:              r.SnapshotLSN,
				AgeNs:                    r.Age.Nanoseconds(),
				BlockingCheckpointStage1: r.BlockingCheckpointStage1,
				BlockingWALReset:         r.BlockingWALReset,
				Stack:                    stack,
			}
		}
		live.Readers = out
	}

	slow, err := client.SlowQueries(ctx)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		msg := "live slow_queries: " + scrub(err.Error())
		live.Errors = append(live.Errors, msg)
		bundle.Errors = append(bundle.Errors, msg)
	} else {
		out := make([]slowQueryJSON, len(slow))
		for i, sq := range slow {
			out[i] = slowQueryJSON{
				TimestampUTC:     sq.TimestampUTC.UTC().Format(time.RFC3339Nano),
				ActiveDurationNs: sq.ActiveDuration.Nanoseconds(),
				TotalLifetimeNs:  sq.TotalLifetime.Nanoseconds(),
				StmtKind:         sq.StmtKind,
				PlanCacheHit:     sq.PlanCacheHit,
				Rows:             sq.Rows,
				PagesRead:        sq.PagesRead,
				PeakWorkMemBytes: sq.PeakWorkMemBytes,
				ErrorCode:        sq.ErrorCode,
				Query:            sq.Query,
			}
		}
		live.SlowQueries = out
	}

	if df.includeStorage {
		storage, err := client.Storage(ctx, df.includeToast)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			msg := "live storage: " + scrub(err.Error())
			live.Errors = append(live.Errors, msg)
			bundle.Errors = append(bundle.Errors, msg)
		} else {
			dto := buildStorageObjectsJSON(storage)
			live.Storage = &dto
		}
	}

	bundle.Live = live
	return nil
}

func redactDoctorBundle(bundle *doctorBundle, scrub func(string) string) {
	if bundle.DBPath != "" {
		bundle.DBPath = "<redacted>"
	}
	if bundle.SocketPath != "" {
		bundle.SocketPath = "<redacted>"
	}
	if bundle.Header != nil {
		bundle.Header.Superblock.DBSalt = 0
		bundle.DBSaltRedacted = true
		bundle.Header.Superblock.Error = scrub(bundle.Header.Superblock.Error)
		for i := range bundle.Header.Superblock.Slots {
			bundle.Header.Superblock.Slots[i].Error = scrub(bundle.Header.Superblock.Slots[i].Error)
		}
	}
	if bundle.WAL != nil {
		bundle.WAL.KeylessWarning = scrub(bundle.WAL.KeylessWarning)
		for i := range bundle.WAL.HeaderSlots {
			bundle.WAL.HeaderSlots[i].Error = scrub(bundle.WAL.HeaderSlots[i].Error)
		}
		for i, e := range bundle.WAL.Errors {
			bundle.WAL.Errors[i] = scrub(e)
		}
	}
	if bundle.Freelist != nil {
		for i, iss := range bundle.Freelist.Issues {
			bundle.Freelist.Issues[i] = scrub(iss)
		}
	}
}

func computeDoctorHealth(bundle *doctorBundle) bool {
	if len(bundle.Errors) > 0 {
		return false
	}
	if bundle.Header != nil {
		sb := bundle.Header.Superblock
		if !sb.MagicValid || !sb.PrefixCRCValid || sb.Error != "" {
			return false
		}
	}
	if bundle.WAL != nil && bundle.WAL.Exists {
		if bundle.WAL.TornTailOffset > 0 || len(bundle.WAL.Errors) > 0 || bundle.WAL.StaleGeneration {
			return false
		}
	}
	if bundle.Freelist != nil {
		if !bundle.Freelist.MatchesMetaTotal || len(bundle.Freelist.Issues) > 0 {
			return false
		}
	}
	if bundle.Verify != nil && !bundle.Verify.Skipped && !bundle.Verify.Verified {
		return false
	}
	return true
}

func newDoctorPathScrubber(dbPath, socketPath string) *strings.Replacer {
	seen := make(map[string]struct{})
	var candidates []string
	addPathVariants := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		variants := []string{p, p + "-wal", p + ".vacuum-tmp", filepath.Clean(p)}
		if abs, err := filepath.Abs(p); err == nil {
			variants = append(variants, abs, abs+"-wal", abs+".vacuum-tmp", filepath.Dir(abs))
		}
		for _, v := range variants {
			if len(v) <= 1 || v == "." || v == ".." {
				continue
			}
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				candidates = append(candidates, v)
			}
		}
	}
	addPathVariants(dbPath)
	addPathVariants(socketPath)

	slices.SortFunc(candidates, func(a, b string) int {
		if len(a) != len(b) {
			return cmp.Compare(len(b), len(a))
		}
		return cmp.Compare(a, b)
	})
	pairs := make([]string, 0, len(candidates)*2)
	for _, c := range candidates {
		pairs = append(pairs, c, "<redacted>")
	}
	return strings.NewReplacer(pairs...)
}

func redactStackPaths(stack string) string {
	if stack == "" {
		return ""
	}
	lines := strings.Split(stack, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		isWin := len(trimmed) >= 3 &&
			((trimmed[0] >= 'a' && trimmed[0] <= 'z') || (trimmed[0] >= 'A' && trimmed[0] <= 'Z')) &&
			trimmed[1] == ':' &&
			(trimmed[2] == '\\' || trimmed[2] == '/')
		if strings.HasPrefix(trimmed, "/") || isWin {
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			base := trimmed
			if isWin {
				if idx := strings.LastIndexAny(trimmed, `\/`); idx >= 0 {
					base = trimmed[idx+1:]
				}
			} else {
				base = filepath.Base(trimmed)
			}
			lines[i] = indent + "<redacted>/" + base
		}
	}
	return strings.Join(lines, "\n")
}
