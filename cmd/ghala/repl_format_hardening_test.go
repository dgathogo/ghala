package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"ghala.dev"
)

func TestREPL_ExplainFStringGuardCommentAndSingleStmt(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "repl_sec.ghala")
	d, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `create table t { id = int primary_key }; insert t [{ id = 1 }];`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	var out, errBuf bytes.Buffer
	script := strings.Join([]string{
		`.explain from t | select { s = f"{ "\"" }" }; insert t [{ id = 99 }]`,
		`.explain from t | select { s = f"{ "a;b" }" }`,
		`.explain # comment only`,
		`.explain EXPLAIN from t`,
		`.quit`,
	}, "\n") + "\n"
	if code := run([]string{"repl", "--db", dbPath}, strings.NewReader(script), &out, &errBuf); code != 0 {
		t.Fatalf("repl exited %d: err=%s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "single statement") {
		t.Fatalf("expected f-string injection rejected, stderr=%q", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "usage: .explain") {
		t.Fatalf("expected comment-only .explain rejection, stderr=%q", errBuf.String())
	}
	if !strings.Contains(out.String(), "Scan") && !strings.Contains(out.String(), "scan") {
		t.Fatalf("expected explain output for valid f-string and uppercase EXPLAIN, stdout=%q", out.String())
	}

	// Verify injected row 99 was NOT inserted.
	d, err = ghala.Open(dbPath, ghala.WithReadOnly(true))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var cnt int64
	if err := d.QueryRow(ctx, `from t | aggregate { n = count id }`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("row count = %d, want 1 (f-string injection bypassed .explain!)", cnt)
	}
}

func TestREPL_PendingCapLinearQuoteRunsDotCancelAndSignals(t *testing.T) {
	// shutdownSignals includes os.Interrupt and syscall.SIGTERM.
	sigs := shutdownSignals()
	var hasInt, hasTerm bool
	for _, s := range sigs {
		if s == os.Interrupt {
			hasInt = true
		}
		if s == syscall.SIGTERM {
			hasTerm = true
		}
	}
	if !hasInt || (runtime.GOOS != "windows" && !hasTerm) {
		t.Fatalf("shutdownSignals() = %v, want os.Interrupt and syscall.SIGTERM", sigs)
	}

	// Linear quote-run scanning completes rapidly on 50,001 quotes.
	var ls replLineScanner
	hostile := strings.Repeat(`"`, 50001) + "a" + strings.Repeat(`"`, 50000)
	start := time.Now()
	_ = ls.feedLine(hostile)
	if dur := time.Since(start); dur > 500*time.Millisecond {
		t.Fatalf("feedLine on 100KB quote run took %s (expected linear time)", dur)
	}

	// Trailing backslash escapes the implicit newline, not the closing quote on the next line.
	var escScan replLineScanner
	if escScan.feedLine(`from t | select { s = "a\`) {
		t.Fatal("expected incomplete string on line 1")
	}
	if !escScan.feedLine(`";`) {
		t.Fatal("expected trailing backslash not to escape closing quote on line 2")
	}

	// Pending buffer cap rejects statements exceeding 1 MiB.
	dbPath := filepath.Join(t.TempDir(), "cap.ghala")
	bigLine := strings.Repeat("a", 600*1024)
	var out, errBuf bytes.Buffer
	err := runREPLLoopWithCancel(
		context.Background(),
		dbPath,
		nil,
		"table",
		strings.NewReader(bigLine+"\n"+bigLine+"\n.quit\n"),
		&out,
		&errBuf,
		nil,
		nil,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errBuf.String(), "exceeds maximum size") {
		t.Fatalf("expected pending cap error, stderr=%q", errBuf.String())
	}

	// Pre-signaled interrupt cancels a cancellable dot-command (.tables) without exiting.
	intrCh := make(chan struct{}, 1)
	intrCh <- struct{}{}
	out.Reset()
	errBuf.Reset()
	err = runREPLLoopWithCancel(
		context.Background(),
		dbPath,
		nil,
		"table",
		strings.NewReader(".tables\n.help\n.quit\n"),
		&out,
		&errBuf,
		intrCh,
		nil,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errBuf.String(), "canceled") {
		t.Fatalf("expected dot-command cancellation notice, stderr=%q", errBuf.String())
	}
	if !strings.Contains(out.String(), "REPL commands:") {
		t.Fatalf("expected REPL to continue after dot-command cancel, stdout=%q", out.String())
	}

	// Pre-canceled ctx exits runREPLLoopWithCancel immediately.
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runREPLLoopWithCancel(
		cctx, dbPath, nil, "table", strings.NewReader(".help\n"), &out, &errBuf, nil, nil, false,
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled REPL = %v, want context.Canceled", err)
	}
}

func TestFormat_TableSanitizationJSONNewlineAndNestedStructFields(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "fmt.ghala")
	d, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	const schema = `
create type Meta = { doc = json, uid = uuid };
create table items { id = int primary_key, label = text, meta = Meta };
insert items [{
  id = 1,
  label = "a\x1b[2J\nb\tc",
  meta = { doc = "{\"k\":1}", uid = "550e8400-e29b-41d4-a716-446655440000" }
}];`
	if _, err := d.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}

	// Table format escapes control chars / ANSI escape sequence.
	rows, err := d.Query(ctx, `from items | select { id, label, meta }`)
	if err != nil {
		t.Fatal(err)
	}
	var tblOut bytes.Buffer
	if err := writeRows(rows, "table", &tblOut); err != nil {
		_ = rows.Close()
		t.Fatal(err)
	}
	_ = rows.Close()
	if strings.ContainsRune(tblOut.String(), '\x1b') {
		t.Fatalf("table output leaked raw ESC byte: %q", tblOut.String())
	}
	if !strings.Contains(tblOut.String(), `\x1b[2J\nb\tc`) {
		t.Fatalf("expected escaped control chars in table output, got: %q", tblOut.String())
	}

	// JSON format: single trailing newline and nested json/uuid NOT base64-encoded.
	for _, fm := range []string{"json", "jsonl", "csv", "table"} {
		r, err := d.Query(ctx, `from items | select { id, meta }`)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := writeRows(r, fm, &buf); err != nil {
			_ = r.Close()
			t.Fatal(err)
		}
		_ = r.Close()
		s := buf.String()
		if !strings.Contains(s, "550e8400-e29b-41d4-a716-446655440000") {
			t.Fatalf("format %s missing formatted nested uuid (got base64?): %s", fm, s)
		}
		wantJSON := `"k":1`
		if fm == "csv" {
			wantJSON = `""k"":1`
		}
		if !strings.Contains(s, wantJSON) {
			t.Fatalf("format %s missing formatted nested json (want %q): %s", fm, wantJSON, s)
		}
		if fm == "json" && (!strings.HasSuffix(s, "\n") || strings.HasSuffix(s, "\n\n")) {
			t.Fatalf("json format must emit exactly one trailing newline: %q", s)
		}
	}
	if got := sanitizeTableCell("h\x1b[1m\u0085x"); got != `h\x1b[1m\x85x` {
		t.Fatalf("sanitizeTableCell C1/ESC = %q", got)
	}
}

func TestREPLLineScanner_SingleQuoteDoesNotHang(t *testing.T) {
	for _, line := range []string{
		`from t | filter name == 'abc';`,
		`'unterminated;`,
	} {
		var sc replLineScanner
		if !sc.feedLine(line) {
			t.Fatalf("feedLine(%q) = false, want true (statement terminated)", line)
		}
		if sc.quote != 0 {
			t.Fatalf("feedLine(%q) left quote=%q open", line, sc.quote)
		}
	}
}
