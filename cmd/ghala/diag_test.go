package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ghala.dev"
	"ghala.dev/diag"
)

func TestCLI_SocketDiagnostics(t *testing.T) {
	ctx := t.Context()
	dbDir := t.TempDir()
	dbPath := filepath.Join(dbDir, "live.ghala")

	d, err := ghala.Open(dbPath, ghala.WithTrackReaderStacks(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table items { id = int primary_key, name = text not_null };
		insert items [{ id = 1, name = "alpha" }, { id = 2, name = "beta" }];
	`); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	sockDir, err := os.MkdirTemp("/tmp", "gdcli-*")
	if err != nil {
		sockDir, err = os.MkdirTemp("", "gdcli-*")
	}
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "diag.sock")

	srv, err := diag.StartUnix(ctx, d, sockPath)
	if err != nil {
		t.Fatalf("StartUnix: %v", err)
	}
	defer func() { _ = srv.Close() }()

	var out, errBuf bytes.Buffer

	// Direct --db opens fail with lock while writer holds LockExclusive; --socket succeeds.
	if code := run([]string{"stats", "--db", dbPath}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatalf("expected direct --db stats to fail while rw writer holds lock, out=%s", out.String())
	}

	// Reject combining --db and --socket (including empty --db/--socket), or DB-open flags with --socket.
	for _, badArgs := range [][]string{
		{"stats", "--db", dbPath, "--socket", sockPath},
		{"stats", "--db", "", "--socket", sockPath},
		{"stats", "--socket", "", "--db", dbPath},
		{"stats", "--socket", sockPath, "--read-only"},
		{"explain", "--db", dbPath, "--socket", sockPath, `from items`},
		{"explain", "--db", "", "--socket", sockPath, `from items`},
		{"explain", "--socket", "", "--db", dbPath, `from items`},
		{"explain", "--socket", sockPath, "--durability", "power-loss", `from items`},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(badArgs, strings.NewReader(""), &out, &errBuf); code == 0 {
			t.Fatalf("expected error for args %v, got code=0 out=%s", badArgs, out.String())
		}
	}

	// ghala stats --socket (text + --tables + --format json + --include-toast=false + jsonl)
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"stats", "--socket", sockPath, "--tables"},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("stats --socket --tables failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "plan_cache_hits=") || !strings.Contains(out.String(), "items") {
		t.Fatalf("unexpected stats --socket --tables text output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"stats", "--socket", sockPath, "--tables", "--include-toast=false", "--format", "json"},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("stats --socket json failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"storage"`) || !strings.Contains(out.String(), `"items"`) {
		t.Fatalf("unexpected stats --socket json output:\n%s", out.String())
	}

	// ghala explain --socket (text + --analyze + jsonl)
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"explain", "--socket", sockPath, "--analyze", `from items | filter id == 1`},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("explain --socket --analyze text failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "rows_out=1") {
		t.Fatalf("expected runtime analyze stats in text explain output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"explain", "--socket", sockPath, "--format", "jsonl", `from items`},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("explain --socket jsonl failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"analyze":false`) || strings.Contains(strings.TrimSpace(out.String()), "\n") {
		t.Fatalf("unexpected explain --socket jsonl output:\n%s", out.String())
	}
}

func TestDiagClient_RoundTripAndCLIOptionParity(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "rt.ghala")
	d, err := ghala.Open(
		dbPath,
		ghala.WithTrackReaderStacks(true),
		ghala.WithSlowQueryLog(0, 16),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(ctx, `
		create table items { id = int primary_key, name = text not_null };
		insert items [{ id = 1, name = "alpha" }];
	`); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	_, _ = d.Exec(ctx, `from items | select { missing_col }`)

	rtx, err := d.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	var gotName string
	if err := rtx.QueryRow(ctx, `from items | select { name }`).Scan(&gotName); err != nil {
		t.Fatalf("QueryRow: %v", err)
	}

	ts := httptest.NewServer(diag.NewHandler(d))
	defer ts.Close()

	tsURL, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	client := &diagClient{
		sockPath: "test-server",
		http: &http.Client{
			Transport: rewriteTransport{base: ts.Client().Transport, target: tsURL},
		},
	}

	st, err := client.Stats(ctx)
	if err != nil {
		t.Fatalf("client.Stats: %v", err)
	}
	wantSt := d.Stats()
	if st.PlanCacheEntries != wantSt.PlanCacheEntries ||
		st.Pager.ActiveReaders != wantSt.Pager.ActiveReaders ||
		st.Pager.WALFramesWritten != wantSt.Pager.WALFramesWritten ||
		st.Pager.BackgroundErrors != wantSt.Pager.BackgroundErrors ||
		len(st.Telemetry) != len(wantSt.Telemetry) {
		t.Fatalf("Stats round-trip mismatch: got=%+v want=%+v", st, wantSt)
	}

	readers, err := client.Readers(ctx)
	if err != nil {
		t.Fatalf("client.Readers: %v", err)
	}
	wantReaders := d.ActiveReaders()
	if len(readers) != len(wantReaders) || len(readers) == 0 ||
		readers[0].Stack == "" || readers[0].Stack != wantReaders[0].Stack {
		t.Fatalf("Readers round-trip mismatch: got=%+v want=%+v", readers, wantReaders)
	}

	slow, err := client.SlowQueries(ctx)
	if err != nil {
		t.Fatalf("client.SlowQueries: %v", err)
	}
	wantSlow := d.SlowQueries()
	if len(slow) != len(wantSlow) || len(slow) == 0 {
		t.Fatalf("SlowQueries round-trip mismatch: got=%+v want=%+v", slow, wantSlow)
	}
	var sawErrorCode bool
	for _, sq := range slow {
		if sq.ErrorCode != "" {
			sawErrorCode = true
		}
	}
	if !sawErrorCode {
		t.Fatalf("expected non-empty ErrorCode in slow queries round-trip: %+v", slow)
	}

	storage, err := client.Storage(ctx, true)
	if err != nil || len(storage) == 0 {
		t.Fatalf("client.Storage: (%+v, %v)", storage, err)
	}
	exp, err := client.Explain(ctx, `from items | select { id }`, true)
	if err != nil || !exp.Analyze || exp.Text == "" {
		t.Fatalf("client.Explain: (%+v, %v)", exp, err)
	}

	// Verify CLI new observability flags and explicit --read-only + --no-create rejection.
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{
			"query", "--db", filepath.Join(t.TempDir(), "cli.ghala"),
			"--track-reader-stacks", "--slow-query-threshold=0s", "--slow-query-capacity=8",
			`from information_schema.telemetry | take 1`,
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("query with observability flags failed (%d): %s", code, errBuf.String())
	}

	for _, badArgs := range [][]string{
		{"stats", "--socket", "/tmp/unused.sock", "--track-reader-stacks"},
		{"stats", "--socket", "/tmp/unused.sock", "--slow-query-threshold=10ms"},
		{"stats", "--socket", "/tmp/unused.sock", "--slow-query-capacity=8"},
		{"exec", "--db", dbPath, "--read-only", "--no-create", `from items`},
		{"stats", "--db", dbPath, "--read-only=true", "--no-create=true"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(badArgs, strings.NewReader(""), &out, &errBuf); code == 0 {
			t.Fatalf("expected failure for %v, got code=0 out=%s", badArgs, out.String())
		}
	}

	// stats JSON emits telemetry field consistently with diag.
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"stats", "--db", ":memory:", "--format", "json"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("stats :memory: json failed (%d): %s", code, errBuf.String())
	}
	var stMap map[string]any
	if err := json.Unmarshal(out.Bytes(), &stMap); err != nil {
		t.Fatalf("unmarshal stats json: %v", err)
	}
	if _, ok := stMap["telemetry"]; !ok {
		t.Fatalf("expected telemetry key in stats json output:\n%s", out.String())
	}
}

type rewriteTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}
