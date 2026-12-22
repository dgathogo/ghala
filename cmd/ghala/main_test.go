package main

import (
	"bytes"
	"encoding/csv"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"ghala.dev"
)

func TestCLI_VersionAndErrorHandling(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run([]string{"version"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("version exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "ghala") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"unknown-cmd"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("expected non-zero exit for unknown subcommand")
	}
	if code := run([]string{"query"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("expected non-zero exit when missing --db and query")
	}
}

func TestResolveCLIVersion(t *testing.T) {
	tests := []struct {
		name     string
		injected string
		readInfo func() (*debug.BuildInfo, bool)
		want     string
	}{
		{
			name:     "injected_tag",
			injected: "v1.0.0-rc.2",
			want:     "ghala v1.0.0-rc.2",
		},
		{
			name:     "injected_semver_no_v",
			injected: "1.0.0",
			want:     "ghala v1.0.0",
		},
		{
			name:     "injected_dev",
			injected: "dev",
			want:     "ghala dev",
		},
		{
			name:     "build_info_module_version",
			injected: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{Main: debug.Module{Version: "v1.0.0"}}, true
			},
			want: "ghala v1.0.0",
		},
		{
			name:     "build_info_vcs_clean",
			injected: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Main: debug.Module{Version: "(devel)"},
					Settings: []debug.BuildSetting{
						{Key: "vcs.revision", Value: "abcdef123456"},
						{Key: "vcs.modified", Value: "false"},
					},
				}, true
			},
			want: "ghala dev (abcdef1)",
		},
		{
			name:     "build_info_vcs_dirty",
			injected: "",
			readInfo: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{
					Main: debug.Module{Version: "(devel)"},
					Settings: []debug.BuildSetting{
						{Key: "vcs.revision", Value: "abcdef123456"},
						{Key: "vcs.modified", Value: "true"},
					},
				}, true
			},
			want: "ghala dev (abcdef1-dirty)",
		},
		{
			name:     "no_build_info",
			injected: "",
			readInfo: func() (*debug.BuildInfo, bool) { return nil, false },
			want:     "ghala dev",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveCLIVersion(tc.injected, tc.readInfo); got != tc.want {
				t.Fatalf("resolveCLIVersion(%q) = %q, want %q", tc.injected, got, tc.want)
			}
		})
	}
}

func TestCLI_BatchWorkflowAndStreamingFormats(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cli.ghala")
	keyFile := filepath.Join(dir, "cli.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(bytes.Repeat([]byte{0x42}, 32))), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	baseFlags := []string{"--db", dbPath, "--key-file", keyFile}

	// 1. exec creates schema & seeds diverse rows (including > 150 rows for multi-batch streaming).
	seed := `
		create table items {
			id = int primary_key,
			name = text not_null,
			val = float,
			raw = blob,
			j = json,
			active = bool
		};
		insert items [
			{ id = 1, name = "alpha", val = 1.5, raw = x"cafe", j = "{\"k\":1}", active = true },
			{ id = 2, name = "beta", val = null, raw = x"", j = null, active = false }
		];
	`
	var out, errBuf bytes.Buffer
	if code := run(
		append([]string{"exec"}, append(baseFlags, seed)...),
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("exec seed failed (%d): %s", code, errBuf.String())
	}

	rowsSlice := make([]string, 0, 158)
	for i := 3; i <= 160; i++ {
		rowsSlice = append(
			rowsSlice,
			`{ id = `+itoa(i)+`, name = "row-`+itoa(i)+`", val = 2.0, raw = x"01", active = true }`,
		)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		append([]string{"exec"}, baseFlags...),
		strings.NewReader("insert items [ "+strings.Join(rowsSlice, ", ")+" ];\n"),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("exec bulk stdin failed (%d): %s", code, errBuf.String())
	}

	// 2. query in all 4 formats: table, csv, json, jsonl.
	q := `from items | filter id <= 2 | sort id | select { id, name, val, active }`
	for _, fm := range []string{"table", "csv", "json", "jsonl"} {
		out.Reset()
		errBuf.Reset()
		args := append([]string{"query"}, append(baseFlags, "--format", fm, "--read-only", q)...)
		if code := run(args, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("query format=%s exit=%d stderr=%s", fm, code, errBuf.String())
		}
		switch fm {
		case "table":
			if !strings.Contains(out.String(), "alpha") || !strings.Contains(out.String(), "NULL") {
				t.Fatalf("table output missing expected text:\n%s", out.String())
			}
		case "csv":
			recs, err := csv.NewReader(strings.NewReader(out.String())).ReadAll()
			if err != nil || len(recs) != 3 || recs[0][0] != "id" || recs[1][1] != "alpha" {
				t.Fatalf("csv output mismatch recs=%v err=%v", recs, err)
			}
		case "json":
			var arr []map[string]any
			if err := json.Unmarshal(out.Bytes(), &arr); err != nil || len(arr) != 2 || arr[0]["name"] != "alpha" {
				t.Fatalf("json output mismatch err=%v body=%s", err, out.String())
			}
		case "jsonl":
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if len(lines) != 2 {
				t.Fatalf("jsonl line count = %d, want 2:\n%s", len(lines), out.String())
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(lines[1]), &obj); err != nil || obj["name"] != "beta" {
				t.Fatalf("jsonl line 2 mismatch err=%v line=%s", err, lines[1])
			}
		}
	}

	// Large > 100-row streaming table output.
	out.Reset()
	errBuf.Reset()
	tableQueryArgs := append(
		[]string{"query"},
		append(baseFlags, "--format", "table", `from items | sort id | select { id, name }`)...,
	)
	if code := run(
		tableQueryArgs,
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || !strings.Contains(out.String(), "row-160") {
		t.Fatalf("large table query code=%d err=%s", code, errBuf.String())
	}

	// 3. explain (--analyze), schema, stats, verify.
	out.Reset()
	errBuf.Reset()
	if code := run(
		append([]string{"explain"}, append(baseFlags, "--analyze", `from items | filter id == 1`)...),
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || strings.TrimSpace(out.String()) == "" {
		t.Fatalf("explain failed (%d): %s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	schemaArgs := append([]string{"schema"}, append(baseFlags, "--read-only")...)
	if code := run(schemaArgs, strings.NewReader(""), &out, &errBuf); code != 0 ||
		!strings.Contains(out.String(), "create table items") {
		t.Fatalf("schema failed (%d): %s out=%s", code, errBuf.String(), out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		append([]string{"stats"}, append(baseFlags, "--format", "json")...),
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || !strings.Contains(out.String(), "cache_hits") {
		t.Fatalf("stats failed (%d): %s out=%s", code, errBuf.String(), out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(append([]string{"verify"}, baseFlags...), strings.NewReader(""), &out, &errBuf); code != 0 ||
		!strings.Contains(out.String(), "verified") {
		t.Fatalf("verify failed (%d): %s out=%s", code, errBuf.String(), out.String())
	}

	// 4. backup & vacuum.
	bkpPath := filepath.Join(dir, "backup.ghala")
	out.Reset()
	errBuf.Reset()
	bkpArgs := append([]string{"backup"}, append(baseFlags, bkpPath)...)
	if code := run(bkpArgs, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("backup failed (%d): %s", code, errBuf.String())
	}
	verifyBkpArgs := []string{"verify", "--db", bkpPath, "--key-file", keyFile}
	if code := run(verifyBkpArgs, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("verify backup failed (%d): %s", code, errBuf.String())
	}
	if code := run(append([]string{"vacuum"}, baseFlags...), strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("vacuum failed (%d): %s", code, errBuf.String())
	}

	// 5. dump -> restore into fresh DB.
	out.Reset()
	errBuf.Reset()
	if code := run(append([]string{"dump"}, baseFlags...), strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("dump failed (%d): %s", code, errBuf.String())
	}
	dumpScript := out.String()

	restoredDB := filepath.Join(dir, "restored.ghala")
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"restore", "--db", restoredDB, "--key-file", keyFile},
		strings.NewReader(dumpScript),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("restore failed (%d): %s", code, errBuf.String())
	}

	// 6. import-csv.
	csvPath := filepath.Join(dir, "people.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,Alice\n2,Bob\n"), 0o600); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", restoredDB, "--key-file", keyFile, "--table", "people", csvPath},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("import-csv failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", restoredDB, "--key-file", keyFile, "--format", "json", `from people | sort id`},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || !strings.Contains(out.String(), "Alice") || !strings.Contains(out.String(), "Bob") {
		t.Fatalf("query imported people code=%d err=%s out=%s", code, errBuf.String(), out.String())
	}

	// 7. import-csv --no-header & adversarial values (newlines/quotes) + JSON verify.
	rawCSV := filepath.Join(dir, "raw.csv")
	if err := os.WriteFile(rawCSV, []byte("u1,\"hello, \"\"prql\"\"\"\nu2,\"line1\nline2\"\n"), 0o600); err != nil {
		t.Fatalf("write raw csv: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", restoredDB, "--key-file", keyFile, "--table", "raw_logs", "--no-header", rawCSV},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("import-csv --no-header failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", restoredDB, "--key-file", keyFile, "--format", "jsonl", `from raw_logs | sort col_1`},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || !strings.Contains(out.String(), "hello") {
		t.Fatalf("query raw_logs code=%d err=%s out=%s", code, errBuf.String(), out.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"verify", "--db", restoredDB, "--key-file", keyFile, "--format", "json"},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || !strings.Contains(out.String(), `"verified": true`) || !strings.Contains(out.String(), "\n  ") {
		t.Fatalf("verify json code=%d err=%s out=%s", code, errBuf.String(), out.String())
	}
}

func TestCLI_ReviewEdgeCases(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "edge.ghala")
	if code := run(
		[]string{
			"exec", "--db", dbPath,
			"--max-value-bytes", "65536",
			"--auto-checkpoint", "16",
			"--busy-timeout", "0s",
			"--plan-cache-size", "8",
			`create table items { id = int primary_key, x = float, name = text };
			 insert items [{ id = 1, x = 1.5, name = "日本語" }];`,
		},
		strings.NewReader(""),
		&bytes.Buffer{},
		&bytes.Buffer{},
	); code != 0 {
		t.Fatalf("exec with extended flags failed: %d", code)
	}

	// Verify non-finite floats format in JSON without aborting mid-stream.
	nanDB, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatalf("Open dbPath: %v", err)
	}
	if _, err := nanDB.Exec(
		t.Context(),
		`insert items [{ id = 2, x = $1, name = $2 }, { id = 3, x = $3, name = $4 }]`,
		math.NaN(), "nan", math.Inf(1), "inf",
	); err != nil {
		_ = nanDB.Close()
		t.Fatalf("insert NaN/Inf: %v", err)
	}
	_ = nanDB.Close()

	var out, errBuf bytes.Buffer
	// Duplicate column names and non-finite floats in JSON output.
	if code := run(
		[]string{"query", "--db", dbPath, "--format", "json", `from items | sort id | select { a = id, a = 2, x }`},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || !strings.Contains(out.String(), `"a":1`) || !strings.Contains(out.String(), `"NaN"`) {
		t.Fatalf("dup col / NaN json failed code=%d err=%s out=%s", code, errBuf.String(), out.String())
	}

	// Reject invalid formats and removed legacy flags.
	for _, args := range [][]string{
		{"exec", "--db", dbPath, "--format", "csv", `from items`},
		{"exec", "--db", dbPath, "--format", "table", `from items`},
		{"stats", "--db", dbPath, "--format", "xml"},
		{"stats", "--db", dbPath, "--format", "table"},
		{"verify", "--db", dbPath, "--format", "csv"},
		{"verify", "--db", dbPath, "--format", "table"},
		{"query", "--db", dbPath, "--cache-size", "-1", `from items`},
		{"query", "--db", dbPath, "--busy-timeout", "-1s", `from items`},
		{"query", "--db", dbPath, "--disable-auto-checkpoint", `from items`},
		{"query", "--db", dbPath, "--key-hex", strings.Repeat("aa", 32), `from items`},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(args, strings.NewReader(""), &out, &errBuf); code == 0 {
			t.Fatalf("expected non-zero exit for %v", args)
		}
	}
	// exec --format text & --format json (2-space indented).
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"exec", "--db", dbPath, "--format", "text", `insert items [{ id = 99, x = 1.0, name = "txt" }]`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "rows_affected=1") {
		t.Fatalf("exec --format text = (%d, out=%q, err=%s)", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"exec", "--db", dbPath, "--format", "json", `insert items [{ id = 100, x = 2.0, name = "js" }]`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), `"rows_affected": 1`) || !strings.Contains(out.String(), "\n  ") {
		t.Fatalf("exec --format json = (%d, out=%q, err=%s)", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", dbPath, "--auto-checkpoint", "0", `from items | take 1`},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("--auto-checkpoint=0 failed (%d): %s", code, errBuf.String())
	}

	// explain --analyze on input already prefixed with explain + word-boundary check.
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"explain", "--db", dbPath, "--analyze", `explain from items | filter id == 1`},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 || !strings.Contains(out.String(), "rows_out=") {
		t.Fatalf("explain --analyze failed code=%d err=%s out=%s", code, errBuf.String(), out.String())
	}

	// Backtick rejection and nil stdin guard in import-csv; restore from "-".
	badCSV := filepath.Join(dir, "bad.csv")
	if err := os.WriteFile(badCSV, []byte("`col\n1\n"), 0o600); err != nil {
		t.Fatalf("write bad csv: %v", err)
	}
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "t_bad", badCSV},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code == 0 {
		t.Fatal("expected error for backtick in CSV header")
	}
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "t_nil"},
		nil,
		&out,
		&errBuf,
	); code == 0 {
		t.Fatal("expected clean non-zero exit for nil stdin in import-csv")
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"dump", "--db", dbPath},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("dump failed: %s", errBuf.String())
	}
	restored := filepath.Join(dir, "restored2.ghala")
	dumpOut := out.String()
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"restore", "--db", restored, "-"},
		strings.NewReader(dumpOut),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("restore - failed (%d): %s", code, errBuf.String())
	}
}

func TestCLI_WorkMemValidation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli_workmem.ghala")
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{
			"exec", "--db", dbPath, "--work-mem", "9223372036854775807",
			`create table w { id = int primary_key }; insert w [{ id = 1 }, { id = 2 }];`,
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("exec --work-mem large cap failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", dbPath, "--work-mem", "0", `from w | take 1`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("query --work-mem 0 failed (%d): %s", code, errBuf.String())
	}
	for _, bad := range []string{"unlimited", "UNLIMITED", "-1", "bogus", ""} {
		out.Reset()
		errBuf.Reset()
		if code := run(
			[]string{"query", "--db", dbPath, "--work-mem", bad, `from w | take 1`},
			strings.NewReader(""), &out, &errBuf,
		); code == 0 {
			t.Fatalf("expected non-zero exit for --work-mem %q", bad)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestCLI_StatsTextAndJSONExpanded(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats_expanded.ghala")
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{
			"exec", "--db", dbPath,
			`create table s { id = int primary_key }; insert s [{ id = 1 }];`,
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("exec failed (%d): %s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "--db", dbPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("stats text failed (%d): %s", code, errBuf.String())
	}
	txt := out.String()
	for _, want := range []string{
		"oldest_reader_age=",
		"dirty_spills=",
		"checkpoints_completed=",
		"free_pages_pending=",
		"encrypted_page_writes=",
		"wal_frames_written=",
		"wal_frames_replayed=",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("stats text output missing %q:\n%s", want, txt)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"stats", "--db", dbPath, "--format", "json"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("stats json failed (%d): %s", code, errBuf.String())
	}
	js := out.String()
	for _, want := range []string{
		`"plan_cache_hits"`,
		`"plan_cache_misses"`,
		`"plan_cache_entries"`,
		`"kind"`,
		`"wal_frames_written"`,
		`"wal_frames_replayed"`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("stats json output missing %q:\n%s", want, js)
		}
	}
}

func TestCLI_StatsTablesTextJSONAndNoToast(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats_tables.ghala")
	var out, errBuf bytes.Buffer
	bigText := strings.Repeat("toast_data_", 600)
	if code := run(
		[]string{
			"exec", "--db", dbPath,
			fmt.Sprintf(
				`create table docs { id = int primary_key, tag = text not_null, body = text not_null }; `+
					`create index idx_tag on docs { tag }; `+
					`insert docs [{ id = 1, tag = "a", body = %q }];`,
				bigText,
			),
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("exec failed (%d): %s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "--db", dbPath, "--tables"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("stats --tables text failed (%d): %s", code, errBuf.String())
	}
	txt := out.String()
	for _, want := range []string{"docs", "idx_tag", "docs:toast", "table", "index", "toast", "root=-"} {
		if !strings.Contains(txt, want) {
			t.Errorf("stats --tables text missing %q:\n%s", want, txt)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"stats", "--db", dbPath, "--tables", "--format", "json"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("stats --tables json failed (%d): %s", code, errBuf.String())
	}
	js := out.String()
	for _, want := range []string{`"storage"`, `"object_name"`, `"has_tree_metrics"`, `"docs:toast"`} {
		if !strings.Contains(js, want) {
			t.Errorf("stats --tables json missing %q:\n%s", want, js)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"stats", "--db", dbPath, "--tables", "--include-toast=false", "--format", "json"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("stats --tables --include-toast=false failed (%d): %s", code, errBuf.String())
	}
	if strings.Contains(out.String(), `"docs:toast"`) {
		t.Fatalf("did not expect docs:toast when --include-toast=false:\n%s", out.String())
	}

	emptyDBPath := filepath.Join(t.TempDir(), "empty_tables.ghala")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"exec", "--db", emptyDBPath, ``}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("init empty db failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"stats", "--db", emptyDBPath, "--tables", "--format", "jsonl"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("empty stats --tables failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"storage":[]`) {
		t.Fatalf("expected empty storage array on --tables for empty DB, got:\n%s", out.String())
	}
}

func TestCLI_ExplainJSONAndText(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "explain.ghala")
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{
			"exec", "--db", dbPath,
			`create table items { id = int primary_key, name = text not_null }; insert items [{ id = 1, name = "a" }];`,
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("exec failed (%d): %s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"explain", "--db", dbPath, "--format", "json", "--analyze", `from items | filter id == 1`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("explain --format json --analyze failed (%d): %s", code, errBuf.String())
	}
	js := out.String()
	for _, want := range []string{
		`"analyze": true`,
		`"plan":`,
		`"compile_duration_ns":`,
		`"work_mem_limit_bytes":`,
		`"duration_ns":`,
		`"rows_out":`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("explain json output missing %q:\n%s", want, js)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"explain", "--db", dbPath, "--format", "jsonl", `from items`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("explain --format jsonl failed (%d): %s", code, errBuf.String())
	}
	jsonl := strings.TrimSpace(out.String())
	if strings.Contains(jsonl, "\n") ||
		!strings.Contains(jsonl, `"analyze":false`) ||
		strings.Contains(jsonl, `"stats":`) {
		t.Fatalf("unexpected explain jsonl output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"explain", "--db", dbPath, "--format", "text", `from items`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || strings.TrimSpace(out.String()) == "" {
		t.Fatalf("explain --format text failed (%d): out=%q err=%s", code, out.String(), errBuf.String())
	}

	// Inline `explain analyze` must continue working without requiring --analyze.
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"explain", "--db", dbPath, "--format", "json", `explain analyze from items | filter id == 1`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), `"analyze": true`) {
		t.Fatalf(
			"inline explain analyze without --analyze failed (%d): out=%q err=%s",
			code,
			out.String(),
			errBuf.String(),
		)
	}
}
