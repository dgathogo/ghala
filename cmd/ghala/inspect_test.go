package main

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ghala.dev"
)

func TestCLI_InspectSubcommands(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cli_inspect.ghala")
	var out, errBuf bytes.Buffer

	if code := run(
		[]string{
			"exec", "--db", dbPath,
			`create table docs { id = int primary_key, body = text not_null }; insert docs [{ id = 1, body = "abc" }];`,
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("exec failed (%d): %s", code, errBuf.String())
	}

	// 1. header text & json
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"inspect", "header", "--db", dbPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("inspect header failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "magic=GHALA01") || !strings.Contains(out.String(), "db_salt=") {
		t.Fatalf("unexpected header text:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"inspect", "header", "--db", dbPath, "--format", "json"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("inspect header json failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"magic": "GHALA01"`) {
		t.Fatalf("unexpected header json:\n%s", out.String())
	}

	// 2. wal & freelist & page
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"inspect", "wal", "--db", dbPath, "--format", "jsonl"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("inspect wal failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"exists":true`) || !strings.Contains(out.String(), `"committed_tx_count"`) {
		t.Fatalf("unexpected wal jsonl:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"inspect", "freelist", "--db", dbPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("inspect freelist failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "matches_meta_total=true") {
		t.Fatalf("unexpected freelist text:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"inspect", "page", "--db", dbPath, "--id", "1"},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("inspect page 1 failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "page_id=1") || !strings.Contains(out.String(), "crc_valid=true") {
		t.Fatalf("unexpected page 1 text:\n%s", out.String())
	}

	// --id 0 rejected cleanly
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"inspect", "page", "--db", dbPath, "--id", "0"},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 || !strings.Contains(errBuf.String(), "inspect header") {
		t.Fatalf("expected page 0 rejection pointing to inspect header, code=%d err=%s", code, errBuf.String())
	}

	// Encrypted DB with --key-file and without key + ErrLocked guidance.
	encPath := filepath.Join(dir, "enc.ghala")
	key := bytes.Repeat([]byte{0x42}, 32)
	keyFile := filepath.Join(dir, "inspect.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(key)), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"exec", "--db", encPath, "--key-file", keyFile, `create table t { id = int primary_key }`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("enc exec failed (%d): %s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"inspect", "wal", "--db", encPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("enc keyless wal inspect failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "warning=") {
		t.Fatalf("expected keyless warning in WAL text output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"inspect", "freelist", "--db", encPath, "--key-file", keyFile},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("enc keyed freelist inspect failed (%d): %s", code, errBuf.String())
	}

	// Active writer ErrLocked guidance.
	openDB, err := ghala.Open(dbPath)
	if err != nil {
		t.Fatalf("Open lock: %v", err)
	}
	defer func() { _ = openDB.Close() }()

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"inspect", "header", "--db", dbPath}, strings.NewReader(""), &out, &errBuf); code == 0 ||
		!strings.Contains(strings.ToLower(errBuf.String()), "lock") {
		t.Fatalf("expected lock guidance error, code=%d err=%s", code, errBuf.String())
	}

	for _, helpArg := range []string{"help", "-h", "--help"} {
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"inspect", helpArg}, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("inspect %s exit=%d want 0 (stderr=%s)", helpArg, code, errBuf.String())
		}
		if !strings.Contains(out.String(), "header") || !strings.Contains(out.String(), "freelist") {
			t.Fatalf("inspect %s missing usage text:\n%s", helpArg, out.String())
		}
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"inspect", "bogus", "--help"}, strings.NewReader(""), &out, &errBuf); code == 0 ||
		strings.Contains(errBuf.String(), "Usage of inspect bogus") {
		t.Fatalf("inspect bogus --help unexpected code=%d err=%s", code, errBuf.String())
	}
}
