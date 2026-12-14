package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ghala.dev"
)

func TestCLI_HardeningSignalsKeysAndReadOnlyDefaults(t *testing.T) {
	dir := t.TempDir()

	// 1. Pre-canceled context cancels non-REPL subcommands cleanly.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	memDB := filepath.Join(dir, "sig.ghala")
	for _, tc := range []struct {
		sub  string
		args []string
	}{
		{"exec", []string{"--db", memDB, `create table t { id = int primary_key }`}},
		{"query", []string{"--db", memDB, `from t`}},
		{"stats", []string{"--db", memDB}},
		{"dump", []string{"--db", memDB}},
	} {
		var out, errBuf bytes.Buffer
		err := dispatchSubcommand(canceledCtx, tc.sub, tc.args, strings.NewReader(""), &out, &errBuf)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("dispatchSubcommand(%s) with canceled ctx = %v, want context.Canceled", tc.sub, err)
		}
	}

	// 2. Encryption key sources: raw 32B --key-file (leading space + trailing LF),
	//    hex --key-file with newline, --key-stdin, and rejection of legacy --key-hex / GHALA_KEY_HEX.
	rawKey := bytes.Repeat([]byte{0x4b}, 32)
	rawKey[0] = 0x20  // leading ASCII space
	rawKey[31] = 0x0a // trailing LF
	rawKeyHex := hex.EncodeToString(rawKey)

	rawKeyFile := filepath.Join(dir, "raw.key")
	if err := os.WriteFile(rawKeyFile, rawKey, 0o600); err != nil {
		t.Fatalf("write raw key file: %v", err)
	}
	encDB := filepath.Join(dir, "enc.ghala")
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{
			"exec", "--db", encDB, "--key-file", rawKeyFile,
			`create table secrets { id = int primary_key, v = text }; insert secrets [{ id = 7, v = "ok" }];`,
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("create encrypted db failed (%d): %s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", encDB, "--key-file", rawKeyFile, `from secrets | select { id, v }`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "ok") {
		t.Fatalf("query --key-file raw 32B = (%d, out=%q, err=%s)", code, out.String(), errBuf.String())
	}

	hexKeyFile := filepath.Join(dir, "hex.key")
	if err := os.WriteFile(hexKeyFile, []byte(rawKeyHex+"\n"), 0o600); err != nil {
		t.Fatalf("write hex key file: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"verify", "--db", encDB, "--key-file", hexKeyFile},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("verify --key-file hex+LF = (%d, err=%s)", code, errBuf.String())
	}

	badKeyFile := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(badKeyFile, bytes.Repeat([]byte("a"), 33), 0o600); err != nil {
		t.Fatalf("write bad key file: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", encDB, "--key-file", badKeyFile, `from secrets`},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 {
		t.Fatal("expected non-zero exit for invalid 33-byte key file")
	}

	bigKeyFile := filepath.Join(dir, "big.key")
	if err := os.WriteFile(bigKeyFile, bytes.Repeat([]byte("a"), 4097), 0o600); err != nil {
		t.Fatalf("write oversized key file: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", encDB, "--key-file", bigKeyFile, `from secrets`},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 {
		t.Fatal("expected non-zero exit for oversized key file")
	}

	// GHALA_KEY_HEX environment variable must NOT supply keys anymore.
	t.Run("env_key_ignored_and_stdin_keys", func(t *testing.T) {
		t.Setenv("GHALA_KEY_HEX", rawKeyHex)
		var eOut, eErr bytes.Buffer
		if code := run(
			[]string{"query", "--db", encDB, `from secrets | select { v }`},
			strings.NewReader(""), &eOut, &eErr,
		); code == 0 {
			t.Fatal("expected keyless query to fail even when GHALA_KEY_HEX is set")
		}
		// --key-file succeeds cleanly without conflicting with GHALA_KEY_HEX.
		if code := run(
			[]string{"query", "--db", encDB, "--key-file", rawKeyFile, `from secrets | select { v }`},
			strings.NewReader(""), &eOut, &eErr,
		); code != 0 || !strings.Contains(eOut.String(), "ok") {
			t.Fatalf("query --key-file failed (%d): %s", code, eErr.String())
		}
	})

	t.Setenv("GHALA_KEY_HEX", "")
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", encDB, "--key-stdin", `from secrets | select { id }`},
		strings.NewReader(rawKeyHex+"\n"), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "7") {
		t.Fatalf("query --key-stdin = (%d, out=%q, err=%s)", code, out.String(), errBuf.String())
	}

	// import-csv with explicit file argument can pair cleanly with --key-stdin.
	csvPath := filepath.Join(dir, "more.csv")
	if err := os.WriteFile(csvPath, []byte("name\nalice\n"), 0o600); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", encDB, "--key-stdin", "--table", "csv_people", csvPath},
		strings.NewReader(rawKeyHex+"\n"), &out, &errBuf,
	); code != 0 {
		t.Fatalf("import-csv file + --key-stdin = (%d, err=%s)", code, errBuf.String())
	}

	// Conflict, removed-flag, & stdin-collision errors.
	for _, badArgs := range [][]string{
		{"query", "--db", encDB, "--key-hex", rawKeyHex, `from secrets`},
		{"query", "--db", encDB, "--key-file", rawKeyFile, "--key-stdin", `from secrets`},
		{"query", "--db", encDB, "--key-stdin"},
		{"exec", "--db", encDB, "--key-stdin"},
		{"explain", "--db", encDB, "--key-stdin"},
		{"restore", "--db", encDB, "--key-stdin"},
		{"restore", "--db", encDB, "--key-stdin", "-"},
		{"import-csv", "--db", encDB, "--table", "t", "--key-stdin"},
		{"import-csv", "--db", encDB, "--table", "t", "--key-stdin", "-"},
		{"repl", "--db", encDB, "--key-stdin"},
		{"query", "--db", encDB, "--key-file", "", `from secrets`},
		{"query", "--db", encDB, "--disable-auto-checkpoint", `from secrets`},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(badArgs, strings.NewReader(rawKeyHex+"\n"), &out, &errBuf); code == 0 {
			t.Fatalf("expected non-zero exit for %v", badArgs)
		}
	}
	for _, badStdin := range []string{"", strings.Repeat("a", 4097) + "\n"} {
		out.Reset()
		errBuf.Reset()
		if code := run(
			[]string{"query", "--db", encDB, "--key-stdin", `from secrets`},
			strings.NewReader(badStdin), &out, &errBuf,
		); code == 0 {
			t.Fatalf("expected non-zero exit for invalid --key-stdin len=%d", len(badStdin))
		}
	}

	// 3. Read-only defaults on stats, explain, schema, dump:
	//    share LockShared concurrently with an open read-only DB (and accept --no-create),
	//    while --read-only=false tries LockExclusive and fails with ErrLocked.
	sharedDB := filepath.Join(dir, "shared_ro.ghala")
	seedRW, err := ghala.Open(sharedDB)
	if err != nil {
		t.Fatalf("Open shared_ro.ghala: %v", err)
	}
	if _, err := seedRW.Exec(
		context.Background(),
		`create table items { id = int primary_key, name = text }; insert items [{ id = 1, name = "a" }];`,
	); err != nil {
		_ = seedRW.Close()
		t.Fatalf("seed shared_ro.ghala: %v", err)
	}
	_ = seedRW.Close()

	roHolder, err := ghala.Open(sharedDB, ghala.WithReadOnly(true))
	if err != nil {
		t.Fatalf("Open roHolder: %v", err)
	}
	defer func() { _ = roHolder.Close() }()

	for _, cmdArgs := range [][]string{
		{"stats", "--db", sharedDB},
		{"stats", "--db", sharedDB, "--no-create"},
		{"explain", "--db", sharedDB, `from items | select { id }`},
		{"schema", "--db", sharedDB},
		{"dump", "--db", sharedDB},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(cmdArgs, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("read-only inspection command %v failed under LockShared (%d): %s", cmdArgs, code, errBuf.String())
		}
	}

	for _, rwArgs := range [][]string{
		{"stats", "--db", sharedDB, "--read-only=false", "--busy-timeout", "50ms"},
		{"dump", "--db", sharedDB, "--read-only=false", "--busy-timeout", "50ms"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(rwArgs, strings.NewReader(""), &out, &errBuf); code == 0 {
			t.Fatalf("expected LockExclusive conflict for %v under active LockShared", rwArgs)
		}
	}

	for _, memArgs := range [][]string{
		{"stats", "--db", ":memory:"},
		{"explain", "--db", ":memory:", `from information_schema.tables`},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(memArgs, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("inspection command on :memory: %v failed (%d): %s", memArgs, code, errBuf.String())
		}
	}
	for _, badMem := range [][]string{
		{"stats", "--db", ":memory:", "--read-only=true"},
		{"stats", "--db", ":memory:", "--no-create"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(badMem, strings.NewReader(""), &out, &errBuf); code == 0 {
			t.Fatalf("expected explicit :memory: flag rejection for %v", badMem)
		}
	}

	// 4. --busy-timeout help text clarity and removal of legacy flags.
	out.Reset()
	errBuf.Reset()
	_ = run([]string{"query", "--help"}, strings.NewReader(""), &out, &errBuf)
	helpText := errBuf.String() + out.String()
	if !strings.Contains(helpText, "default 5s; explicit 0 disables wait") {
		t.Fatalf("help missing accurate busy-timeout default description: %s", helpText)
	}
	if strings.Contains(helpText, "--key-hex") || strings.Contains(helpText, "--disable-auto-checkpoint") {
		t.Fatalf("help should not advertise removed flags: %s", helpText)
	}
}
