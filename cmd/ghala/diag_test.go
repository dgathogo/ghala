package main

import (
	"bytes"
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
