package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLI_ImportCSVOptionsAndAtomicity(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "csv_opts.ghala")

	// 1. Atomic default (--commit-every 0): width error on row 3 rolls back everything (0 rows left).
	badCSV := filepath.Join(dir, "atomic_fail.csv")
	if err := os.WriteFile(badCSV, []byte("name,city\nalice,sf\nbob,nyc\nbad_width_only\n"), 0o600); err != nil {
		t.Fatalf("write badCSV: %v", err)
	}
	var out, errBuf bytes.Buffer
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "atomic_tbl", badCSV},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 {
		t.Fatal("expected width error on malformed row 3")
	}
	// Verify atomic_tbl was NOT created/committed at all.
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"schema", "--db", dbPath},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || strings.Contains(out.String(), "atomic_tbl") {
		t.Fatalf(
			"atomic failure leaked table/rows into schema: code=%d out=%q err=%s",
			code, out.String(), errBuf.String(),
		)
	}

	// 2. Opt-in chunked commits (--commit-every 2) across 5 rows, plus negative rejection.
	chunkCSV := filepath.Join(dir, "chunked.csv")
	if err := os.WriteFile(
		chunkCSV,
		[]byte("k\nr1\nr2\nr3\nr4\nr5\n"),
		0o600,
	); err != nil {
		t.Fatalf("write chunkCSV: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "chunk_tbl", "--commit-every", "2", chunkCSV},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "imported 5 rows") {
		t.Fatalf("chunked import failed (%d): out=%q err=%s", code, out.String(), errBuf.String())
	}
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "chunk_tbl", "--commit-every", "-1", chunkCSV},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 {
		t.Fatal("expected negative --commit-every error")
	}

	// 3. Custom delimiters (\t and ;) and invalid delimiter rejection.
	tsvPath := filepath.Join(dir, "data.tsv")
	if err := os.WriteFile(tsvPath, []byte("a\tb\n1\tx\n"), 0o600); err != nil {
		t.Fatalf("write tsv: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "tsv_tbl", "--delimiter", `\t`, tsvPath},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("tsv import failed (%d): %s", code, errBuf.String())
	}

	semiPath := filepath.Join(dir, "semi.csv")
	if err := os.WriteFile(semiPath, []byte("a;b\nhello;world\n"), 0o600); err != nil {
		t.Fatalf("write semi: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "semi_tbl", "--delimiter", ";", semiPath},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("semicolon import failed (%d): %s", code, errBuf.String())
	}
	for _, badDelim := range []string{"::", "\n", `"`} {
		out.Reset()
		errBuf.Reset()
		if code := run(
			[]string{"import-csv", "--db", dbPath, "--table", "bad_d", "--delimiter", badDelim, semiPath},
			strings.NewReader(""), &out, &errBuf,
		); code == 0 {
			t.Fatalf("expected error for invalid delimiter %q", badDelim)
		}
	}

	// 4. --null-string "NULL", --null-string "", and omitted --null-string (keeps "").
	nullCSV := filepath.Join(dir, "nulls.csv")
	if err := os.WriteFile(nullCSV, []byte("id,note\n1,NULL\n2,\n"), 0o600); err != nil {
		t.Fatalf("write nullCSV: %v", err)
	}
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "null_lit", "--null-string", "NULL", nullCSV},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("--null-string NULL failed: %s", errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", dbPath, `from null_lit | filter note == null | select { id }`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "1") || strings.Contains(out.String(), "2") {
		t.Fatalf("expected only id=1 NULL for --null-string=NULL, out=%q err=%s", out.String(), errBuf.String())
	}

	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "null_empty", "--null-string", "", nullCSV},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("--null-string \"\" failed: %s", errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", dbPath, `from null_empty | filter note == null | select { id }`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "2") || strings.Contains(out.String(), "1") {
		t.Fatalf("expected only id=2 NULL for --null-string=\"\", out=%q err=%s", out.String(), errBuf.String())
	}

	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "keep_empty", nullCSV},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("default omitted --null-string failed: %s", errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", dbPath, `from keep_empty | filter note == "" | select { id }`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "2") {
		t.Fatalf(
			"expected id=2 to keep empty string when --null-string omitted, out=%q err=%s",
			out.String(), errBuf.String(),
		)
	}

	// 5. --create=false works on existing text table and emits from_csv hint on typed int mismatch.
	if code := run(
		[]string{
			"exec", "--db", dbPath,
			`create table existing_txt { k = text }; create table typed_int { a = int, b = int };`,
		},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("create existing tables failed: %s", errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "existing_txt", "--create=false", chunkCSV},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 {
		t.Fatalf("--create=false into existing_txt failed: %s", errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "typed_int", "--create=false", tsvPath, "-"},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 {
		t.Fatalf("expected positional arg error")
	}
	noHdrOne := filepath.Join(dir, "nohdr_one.csv")
	if err := os.WriteFile(noHdrOne, []byte("ok\nbad,extra\n"), 0o600); err != nil {
		t.Fatalf("write nohdr_one.csv: %v", err)
	}
	if code := run(
		[]string{
			"import-csv", "--db", dbPath, "--table", "nohdr_chunk1",
			"--no-header", "--commit-every", "1", noHdrOne,
		},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 {
		t.Fatal("expected width error on row 2 in chunked no-header import")
	}
	out.Reset()
	errBuf.Reset()
	if code := run(
		[]string{"query", "--db", dbPath, `from nohdr_chunk1 | select { col_1 }`},
		strings.NewReader(""), &out, &errBuf,
	); code != 0 || !strings.Contains(out.String(), "ok") {
		t.Fatalf(
			"expected chunk 1 row \"ok\" committed before row 2 error: out=%q err=%s",
			out.String(), errBuf.String(),
		)
	}
	out.Reset()
	errBuf.Reset()
	commaNums := filepath.Join(dir, "nums.csv")
	if err := os.WriteFile(commaNums, []byte("a,b\n1,2\n"), 0o600); err != nil {
		t.Fatalf("write nums.csv: %v", err)
	}
	if code := run(
		[]string{"import-csv", "--db", dbPath, "--table", "typed_int", "--create=false", commaNums},
		strings.NewReader(""), &out, &errBuf,
	); code == 0 || !strings.Contains(errBuf.String(), "from_csv") {
		t.Fatalf("expected TypeMismatch from_csv hint, code=%d err=%s", code, errBuf.String())
	}
}
