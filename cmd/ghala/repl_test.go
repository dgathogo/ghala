package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"ghala.dev"
)

func TestREPL_SessionTransactionsDotCommandsAndInterrupt(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "repl.ghala")

	script := strings.Join([]string{
		".help",
		"create table notes {",
		"  id = int primary_key,",
		"  body = text not_null",
		"};",
		"let threshold = 1;",
		"begin;",
		"insert notes [{ id = 1, body = \"rolled-back\" }];",
		"rollback;",
		"begin;",
		"insert notes [{ id = 2, body = \"committed\" }];",
		"commit;",
		".tables",
		".schema",
		".mode json",
		"from notes | filter id >= threshold | sort id;",
		".mode table",
		".stats",
		".verify",
		".quit",
	}, "\n") + "\n"

	var out, errBuf bytes.Buffer
	code := run([]string{"repl", "--db", dbPath}, strings.NewReader(script), &out, &errBuf)
	if code != 0 {
		t.Fatalf("repl exited %d: stderr=%s\nout=%s", code, errBuf.String(), out.String())
	}
	stdout := out.String()
	for _, want := range []string{
		".help",
		"notes",
		"create table notes",
		`"body":"committed"`,
		"plan_cache_hits=",
		"verified:",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("repl stdout missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "rolled-back") {
		t.Fatalf("rolled-back row leaked into REPL query output:\n%s", stdout)
	}
}

func TestREPL_InterruptCancelsQueryWithoutExiting(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "intr.ghala")
	if code := run(
		[]string{"exec", "--db", dbPath, `create table t { id = int primary_key }; insert t [{ id = 1 }];`},
		strings.NewReader(""),
		&bytes.Buffer{},
		&bytes.Buffer{},
	); code != 0 {
		t.Fatalf("seed exec failed: %d", code)
	}

	intrCh := make(chan struct{}, 1)
	intrCh <- struct{}{} // Pre-signal interrupt for the next active query context.

	var out, errBuf bytes.Buffer
	err := runREPLLoopWithCancel(
		context.Background(),
		dbPath,
		nil,
		"table",
		strings.NewReader("from t;\nfrom t;\n.quit\n"),
		&out,
		&errBuf,
		intrCh,
		nil,
		false,
	)
	if err != nil {
		t.Fatalf("runREPLLoopWithOptions err = %v, stderr=%s", err, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "canceled") && !strings.Contains(errBuf.String(), "interrupted") {
		t.Fatalf("expected cancellation notice on stderr, got: %q", errBuf.String())
	}
	if !strings.Contains(out.String(), "1") {
		t.Fatalf("expected REPL to stay alive and execute subsequent query, stdout=%s", out.String())
	}
}

func TestREPL_RawAndTripleQuotedStrings(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "raw.ghala")
	script := strings.Join([]string{
		`create table t { id = int primary_key };`,
		`insert t [{ id = 1 }];`,
		`from t | select { p = r"C:\" };`,
		`.mode json`,
		`from t | select { q = """a"b""" };`,
		`.quit`,
	}, "\n") + "\n"

	var out, errBuf bytes.Buffer
	code := run([]string{"repl", "--db", dbPath}, strings.NewReader(script), &out, &errBuf)
	if code != 0 || errBuf.Len() > 0 {
		t.Fatalf("repl code=%d stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	if !strings.Contains(out.String(), "C:\\") || !strings.Contains(out.String(), `a\"b`) {
		t.Fatalf("unexpected REPL output:\n%s", out.String())
	}
	if strings.Contains(out.String(), "ghala> ") || strings.Contains(out.String(), "  ...> ") {
		t.Fatalf("non-TTY REPL should not emit prompts:\n%s", out.String())
	}
}

func TestREPL_InteractivePromptsTimerExplainExamplesAndLockHint(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "repl_ergo.ghala")

	// 1. Non-TTY .help, .examples, .explain, .explain analyze, .timer on/off (stderr only, JSON stdout clean).
	script := strings.Join([]string{
		`.help`,
		`.examples`,
		`create table t { id = int primary_key, name = text };`,
		`insert t [{ id = 1, name = "a" }];`,
		`.explain from t | filter id == 1`,
		`.explain analyze from t | filter id == 1`,
		`.explain`,
		`.timer`,
		`.timer bogus`,
		`.timer on`,
		`.mode json`,
		`from t | filter id == 1 | select { id, name };`,
		`.timer off`,
		`from t | select { id };`,
		`.quit`,
	}, "\n") + "\n"

	var out, errBuf bytes.Buffer
	code := run([]string{"repl", "--db", dbPath}, strings.NewReader(script), &out, &errBuf)
	if code != 0 {
		t.Fatalf("repl exited %d: stderr=%s\nout=%s", code, errBuf.String(), out.String())
	}
	stdout := out.String()
	stderr := errBuf.String()
	for _, want := range []string{".timer", ".explain", ".examples", "from ", "rows_out=", `"id":1`} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "Time:") {
		t.Fatalf(".timer must write to stderr, not stdout:\n%s", stdout)
	}
	if strings.Count(stderr, "Time:") != 1 {
		t.Fatalf("expected exactly 1 Time: line on stderr, got:\n%s", stderr)
	}
	if !strings.Contains(stderr, "usage: .explain") || !strings.Contains(stderr, "usage: .timer") {
		t.Fatalf("expected usage errors on stderr, got:\n%s", stderr)
	}

	// 2. Interactive TTY prompt rendering ("ghala> " + "  ...> " multiline continuation).
	var pOut, pErr bytes.Buffer
	err := runREPLLoopWithCancel(
		context.Background(),
		dbPath,
		nil,
		"table",
		strings.NewReader("from t\n| select { id };\n.quit\n"),
		&pOut,
		&pErr,
		nil,
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("interactive repl err = %v", err)
	}
	if !strings.Contains(pOut.String(), "ghala> ") || !strings.Contains(pOut.String(), "  ...> ") {
		t.Fatalf("interactive prompts missing in stdout:\n%q", pOut.String())
	}

	// 3. ErrLocked guidance when opening an exclusively locked DB in REPL.
	rw, oerr := ghala.Open(dbPath)
	if oerr != nil {
		t.Fatalf("ghala.Open lock holder: %v", oerr)
	}
	defer func() { _ = rw.Close() }()

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"repl", "--db", dbPath, "--busy-timeout", "20ms"},
		strings.NewReader(".quit\n"),
		&out,
		&errBuf,
	); code == 0 || !strings.Contains(errBuf.String(), "--read-only") {
		t.Fatalf("expected ErrLocked --read-only hint from repl, code=%d err=%s", code, errBuf.String())
	}
	_ = rw.Close()

	// 4. .explain rejects multi-statement injection, handles ANALYZE case-insensitively,
	//    and honors .mode jsonl.
	out.Reset()
	errBuf.Reset()
	secScript := strings.Join([]string{
		`.explain ANALYZE from t | filter id == 1`,
		`.explain from t; insert t [{ id = 99, name = "injected" }]`,
		`.mode jsonl`,
		`.explain from t`,
		`from t | select { id };`,
		`.quit`,
	}, "\n") + "\n"
	if code := run([]string{"repl", "--db", dbPath}, strings.NewReader(secScript), &out, &errBuf); code != 0 {
		t.Fatalf("repl script 4 exited %d: err=%s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "single statement") {
		t.Fatalf("expected multi-statement explain rejection on stderr, got:\n%s", errBuf.String())
	}
	if strings.Contains(out.String(), `{"id":99}`) || strings.Contains(out.String(), "injected") {
		t.Fatalf("multi-statement explain executed trailing insert:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "rows_out=") || !strings.Contains(out.String(), `{"plan":`) ||
		!strings.Contains(out.String(), `{"id":1}`) {
		t.Fatalf("unexpected REPL .explain output:\n%s", out.String())
	}
}
