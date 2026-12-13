package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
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
	err := runREPLLoop(
		context.Background(),
		dbPath,
		nil,
		"table",
		strings.NewReader("from t;\nfrom t;\n.quit\n"),
		&out,
		&errBuf,
		intrCh,
	)
	if err != nil {
		t.Fatalf("runREPLLoop err = %v, stderr=%s", err, errBuf.String())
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
}
