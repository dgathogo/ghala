package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"ghala.dev"
)

func TestImportCSV_HugeCommitEveryAndPartialCommitErrorAndTrim(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "csv.ghala")

	// Huge --commit-every must not panic/OOM and trims --table name.
	csvData := "id,val\n1,a\n2,b\n3,c\n"
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "  people  ", "--commit-every", "1000000000"},
		strings.NewReader(csvData),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("import-csv huge commit-every exited %d: err=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "imported 3 rows into people") {
		t.Fatalf("unexpected stdout: %q", out.String())
	}

	// Mid-import failure in chunked mode reports how many rows were already committed.
	d, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `create table uniq { id = text primary_key, v = text };`); err != nil {
		_ = d.Close()
		t.Fatal(err)
	}
	_ = d.Close()

	dupCSV := "id,v\n10,a\n11,b\n10,dup\n"
	out.Reset()
	errBuf.Reset()
	code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "uniq", "--create=false", "--commit-every", "2"},
		strings.NewReader(dupCSV),
		&out,
		&errBuf,
	)
	if code == 0 {
		t.Fatal("expected non-zero exit on duplicate PK in chunk 2")
	}
	if !strings.Contains(errBuf.String(), "committed 2 rows before error") {
		t.Fatalf("expected partial commit count on stderr, got: %q", errBuf.String())
	}
}

func TestDoctor_Atomic0600CancelScrubberAndWinStack(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.ghala")
	d, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	// Pre-existing 0644 file overwritten atomically with 0600.
	outPath := filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(outPath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{"doctor", "--db", dbPath, "--out", outPath},
		strings.NewReader(""),
		&out,
		&errBuf,
	); code != 0 {
		t.Fatalf("doctor exited %d: err=%s", code, errBuf.String())
	}
	fi, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("doctor --out mode = %o, want 0600", fi.Mode().Perm())
	}

	// Whitespace-only --out rejected.
	if err := runDoctor(
		t.Context(),
		[]string{"--db", dbPath, "--out", "   "},
		strings.NewReader(""),
		&out,
		&errBuf,
	); err == nil {
		t.Fatal("expected error for whitespace-only --out")
	}

	// Canceled ctx returns context.Canceled without creating --out.
	cancelOut := filepath.Join(dir, "should-not-exist.json")
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runDoctor(
		cctx,
		[]string{"--db", dbPath, "--out", cancelOut},
		strings.NewReader(""),
		&out,
		&errBuf,
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled runDoctor = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(cancelOut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled runDoctor must not write --out, stat err=%v", err)
	}

	// Path scrubber must not mangle common words like "database" or "socket".
	scrubber := newDoctorPathScrubber("data/app.ghala", "sock/diag.sock")
	if got := scrubber.Replace("database socket error"); got != "database socket error" {
		t.Fatalf("scrubber mangled words: %q", got)
	}

	// Windows-style stack path redaction strips backslash directories without matching plain "a: detail".
	gotWin := redactStackPaths(`  C:\Users\alice\proj\app.go:42 +0x10`)
	if gotWin != "  <redacted>/app.go:42 +0x10" {
		t.Fatalf("redactStackPaths(win) = %q, want %q", gotWin, "  <redacted>/app.go:42 +0x10")
	}
	if gotPlain := redactStackPaths("a: detail"); gotPlain != "a: detail" {
		t.Fatalf("redactStackPaths(non-path) = %q, want unchanged", gotPlain)
	}
}

func TestInspect_PartialHeaderCancelAndOpenCLIInputFileEmpty(t *testing.T) {
	if _, err := openCLIInputFile(""); err == nil {
		t.Fatal("expected error for empty input file path")
	}
	if _, err := openCLIInputFile("   "); err == nil {
		t.Fatal("expected error for whitespace input file path")
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bad.ghala")
	// Write a full 8 KiB file with invalid magic so inspect.Header returns partial FileSizeBytes > 0 alongside err.
	if err := os.WriteFile(dbPath, bytes.Repeat([]byte{0xFF}, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	err := runInspect(t.Context(), []string{"header", "--db", dbPath}, strings.NewReader(""), &out, &errBuf)
	if err == nil {
		t.Fatal("expected error for invalid magic header")
	}
	if !strings.Contains(out.String(), "file_size_bytes=8192") {
		t.Fatalf("expected partial inspect.Header output before error, stdout=%q", out.String())
	}

	// Verify report printed with verified=false reports verify_failed / "verified":false.
	var vText, vJSON bytes.Buffer
	rep := ghala.VerifyReport{TotalPages: 5}
	if err := printVerifyReport(rep, false, "text", &vText); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(vText.String(), "verify_failed:") {
		t.Fatalf("failed verify text output = %q, want verify_failed: prefix", vText.String())
	}
	if err := printVerifyReport(rep, false, "json", &vJSON); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(vJSON.String(), `"verified": false`) &&
		!strings.Contains(vJSON.String(), `"verified":false`) {
		t.Fatalf("failed verify json output = %q, want verified=false", vJSON.String())
	}

	// Healthy brand-new DB (MetaSeq == 1) must not emit spurious slot=1 warning.
	freshPath := filepath.Join(dir, "fresh.ghala")
	freshDB, err := ghala.Open(freshPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = freshDB.Close()
	out.Reset()
	if err := runInspect(
		t.Context(),
		[]string{"header", "--db", freshPath},
		strings.NewReader(""),
		&out,
		&errBuf,
	); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "slot=1 valid=false") {
		t.Fatalf("fresh healthy DB emitted spurious slot=1 warning: %q", out.String())
	}

	// Canceled context fails upfront.
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runInspect(
		cctx,
		[]string{"header", "--db", dbPath},
		strings.NewReader(""),
		&out,
		&errBuf,
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled runInspect = %v, want context.Canceled", err)
	}
}

func TestDiagClient_BlocksRedirectsAndSanitizesError(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "gdc-*")
	if err != nil {
		dir, err = os.MkdirTemp("", "gdc-*")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "srv.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusFound)
	})
	mux.HandleFunc("/readers", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"bad\u001b[2J` + strings.Repeat("x", 600) + `"}`))
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: diagRequestTimeout}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	client := newDiagClient(sockPath)
	defer client.Close()
	if _, err := client.Stats(t.Context()); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected blocked redirect error, got %v", err)
	}
	_, err = client.Readers(t.Context())
	if err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	if strings.ContainsRune(err.Error(), '\x1b') {
		t.Fatalf("diagClient leaked raw ESC byte: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "...") {
		t.Fatalf("expected truncated diagClient error, got %q", err.Error())
	}
	// UTF-8 rune-safe truncation in sanitizeDiagError.
	mb := strings.Repeat("a", maxDiagErrorBytes-1) + "é" + "tail"
	sanitized := sanitizeDiagError(mb)
	if !utf8.ValidString(sanitized) {
		t.Fatalf("sanitizeDiagError produced invalid UTF-8: %q", sanitized)
	}
}
