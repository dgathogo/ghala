package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"ghala.dev"
	"ghala.dev/diag"
)

func TestCLI_DoctorBundlesAndRedaction(t *testing.T) {
	ctx := t.Context()

	t.Run("invalid_args", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		for _, args := range [][]string{
			{"doctor"},
			{"doctor", "--db", ":memory:"},
			{"doctor", "--db", "   "},
			{"doctor", "--db", "   ", "--socket", "/tmp/unused.sock"},
			{"doctor", "--socket", "   "},
			{"doctor", "--db", "x.ghala", "--format", "text"},
		} {
			out.Reset()
			errBuf.Reset()
			if code := run(args, strings.NewReader(""), &out, &errBuf); code == 0 {
				t.Fatalf("expected error for %v, got code=0 out=%s", args, out.String())
			}
		}
	})

	t.Run("plaintext_healthy_redacted_noreadact_and_out_file", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "healthy.ghala")
		var out, errBuf bytes.Buffer
		if code := run(
			[]string{
				"exec", "--db", dbPath,
				`create table notes { id = int primary_key, secret = text not_null };` +
					`insert notes [{ id = 1, secret = "top-secret-row-data" }];`,
			},
			strings.NewReader(""), &out, &errBuf,
		); code != 0 {
			t.Fatalf("exec failed (%d): %s", code, errBuf.String())
		}

		// Default (redacted) output to stdout.
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"doctor", "--db", dbPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("doctor default failed (%d): %s", code, errBuf.String())
		}
		rawRedacted := out.String()
		if strings.Contains(rawRedacted, dir) || strings.Contains(rawRedacted, "top-secret-row-data") {
			t.Fatalf("redacted doctor output leaked path or row data:\n%s", rawRedacted)
		}

		var rep struct {
			Redacted       bool   `json:"redacted"`
			Healthy        bool   `json:"healthy"`
			DBPath         string `json:"db_path"`
			DBSaltRedacted bool   `json:"db_salt_redacted"`
			Header         *struct {
				Superblock struct {
					DBSalt uint64 `json:"db_salt"`
				} `json:"superblock"`
			} `json:"header"`
			Verify *struct {
				Verified bool `json:"verified"`
				Report   *struct {
					TotalPages  uint32 `json:"total_pages"`
					SchemaPages int    `json:"schema_pages"`
				} `json:"report"`
			} `json:"verify"`
		}
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal doctor JSON: %v\n%s", err, rawRedacted)
		}
		if !rep.Redacted || !rep.Healthy || rep.DBPath != "<redacted>" || !rep.DBSaltRedacted ||
			rep.Header == nil || rep.Header.Superblock.DBSalt != 0 ||
			rep.Verify == nil || !rep.Verify.Verified || rep.Verify.Report == nil || rep.Verify.Report.TotalPages == 0 {
			t.Fatalf("unexpected redacted healthy doctor bundle: %+v\nraw=%s", rep, rawRedacted)
		}

		// --no-redact preserves dbPath & db_salt, and --out tightens pre-existing 0644 perms to 0600.
		outPath := filepath.Join(dir, "bundle.json")
		if err := os.WriteFile(outPath, []byte("stale"), 0o644); err != nil {
			t.Fatalf("precreate out file: %v", err)
		}
		out.Reset()
		errBuf.Reset()
		if code := run(
			[]string{"doctor", "--db", dbPath, "--no-redact", "--out", outPath, "--format", "jsonl"},
			strings.NewReader(""), &out, &errBuf,
		); code != 0 {
			t.Fatalf("doctor --no-redact --out failed (%d): %s", code, errBuf.String())
		}
		fi, err := os.Stat(outPath)
		if err != nil {
			t.Fatalf("Stat bundle: %v", err)
		}
		if fi.Size() == 0 {
			t.Fatalf("expected non-empty bundle file at %s", outPath)
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Fatalf("bundle file perm = %o, want 0600", fi.Mode().Perm())
		}
		fileBytes, _ := os.ReadFile(outPath)
		if strings.Contains(string(fileBytes), "\n") && !strings.HasSuffix(string(fileBytes), "\n") {
			t.Fatalf("expected single-line jsonl bundle")
		}
		var unredacted struct {
			Redacted       bool   `json:"redacted"`
			DBPath         string `json:"db_path"`
			DBSaltRedacted bool   `json:"db_salt_redacted"`
			Header         *struct {
				Superblock struct {
					DBSalt uint64 `json:"db_salt"`
				} `json:"superblock"`
			} `json:"header"`
		}
		if err := json.Unmarshal(fileBytes, &unredacted); err != nil {
			t.Fatalf("unmarshal unredacted bundle: %v", err)
		}
		if unredacted.Redacted || unredacted.DBPath != dbPath || unredacted.DBSaltRedacted ||
			unredacted.Header == nil || unredacted.Header.Superblock.DBSalt == 0 {
			t.Fatalf("unexpected --no-redact bundle: %+v", unredacted)
		}
	})

	t.Run("encrypted_keyless_and_with_key_file", func(t *testing.T) {
		dir := t.TempDir()
		encPath := filepath.Join(dir, "enc.ghala")
		key := bytes.Repeat([]byte{0x7a}, 32)
		keyHex := hex.EncodeToString(key)
		keyFile := filepath.Join(dir, "enc.key")
		if err := os.WriteFile(keyFile, []byte(keyHex+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile key: %v", err)
		}

		var out, errBuf bytes.Buffer
		if code := run(
			[]string{
				"exec", "--db", encPath, "--key-file", keyFile,
				`create table vault { id = int primary_key, payload = text not_null };` +
					`insert vault [{ id = 1, payload = "encrypted-secret-value" }];`,
			},
			strings.NewReader(""), &out, &errBuf,
		); code != 0 {
			t.Fatalf("enc exec failed (%d): %s", code, errBuf.String())
		}

		// Keyless doctor continues past verify errors: emits header & WAL without crashing and records the error.
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"doctor", "--db", encPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("keyless doctor failed (%d): %s", code, errBuf.String())
		}
		keylessStr := out.String()
		for _, forbidden := range []string{"kdf_salt", "key_verifier", "encrypted-secret-value", keyHex} {
			if strings.Contains(strings.ToLower(keylessStr), forbidden) {
				t.Fatalf("keyless doctor leaked %q:\n%s", forbidden, keylessStr)
			}
		}
		if !strings.Contains(keylessStr, `"healthy": false`) || !strings.Contains(keylessStr, `"header":`) {
			t.Fatalf("expected healthy:false + header section in keyless bundle:\n%s", keylessStr)
		}

		// Wrong key doctor preserves partial Page 0 header prefix alongside ErrInvalidKey.
		wrongKeyFile := filepath.Join(t.TempDir(), "wrong.key")
		if err := os.WriteFile(
			wrongKeyFile,
			[]byte(hex.EncodeToString(bytes.Repeat([]byte{0x99}, 32))),
			0o600,
		); err != nil {
			t.Fatalf("write wrong key file: %v", err)
		}
		out.Reset()
		errBuf.Reset()
		if code := run(
			[]string{"doctor", "--db", encPath, "--key-file", wrongKeyFile},
			strings.NewReader(""), &out, &errBuf,
		); code != 0 {
			t.Fatalf("wrong-key doctor failed (%d): %s", code, errBuf.String())
		}
		if !strings.Contains(out.String(), `"magic_valid": true`) ||
			!strings.Contains(out.String(), `"healthy": false`) {
			t.Fatalf("expected partial Page 0 header preserved on wrong key:\n%s", out.String())
		}

		// Keyed doctor succeeds without leaking secrets or rows.
		out.Reset()
		errBuf.Reset()
		if code := run(
			[]string{"doctor", "--db", encPath, "--key-file", keyFile},
			strings.NewReader(""), &out, &errBuf,
		); code != 0 {
			t.Fatalf("keyed doctor failed (%d): %s", code, errBuf.String())
		}
		keyedStr := out.String()
		for _, forbidden := range []string{"kdf_salt", "key_verifier", "encrypted-secret-value", keyHex} {
			if strings.Contains(strings.ToLower(keyedStr), forbidden) {
				t.Fatalf("keyed doctor leaked %q:\n%s", forbidden, keyedStr)
			}
		}
		if !strings.Contains(keyedStr, `"healthy": true`) || !strings.Contains(keyedStr, `"verified": true`) {
			t.Fatalf("expected healthy:true + verified:true in keyed bundle:\n%s", keyedStr)
		}
	})

	t.Run("corrupt_db_preserves_partial_verify_report", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "corrupt.ghala")
		d, err := ghala.Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := d.Exec(ctx, `create table t1 { id = int primary_key }; insert t1 [{ id = 1 }];`); err != nil {
			_ = d.Close()
			t.Fatalf("Exec: %v", err)
		}
		st, _ := d.StorageStats(ctx)
		var root uint32
		for _, s := range st {
			if s.TableName == "t1" && s.Kind == "table" {
				root = s.RootPageID
			}
		}
		_, _ = d.Checkpoint(ctx, ghala.CheckpointRestart)
		_ = d.Close()

		f, _ := os.OpenFile(dbPath, os.O_RDWR, 0)
		var b [1]byte
		_, _ = f.ReadAt(b[:], int64(root)*8192+50)
		b[0] ^= 0xff
		_, _ = f.WriteAt(b[:], int64(root)*8192+50)
		_ = f.Close()

		var out, errBuf bytes.Buffer
		if code := run([]string{"doctor", "--db", dbPath}, strings.NewReader(""), &out, &errBuf); code != 0 {
			t.Fatalf("corrupt doctor failed (%d): %s", code, errBuf.String())
		}
		var rep struct {
			Healthy bool `json:"healthy"`
			Verify  *struct {
				Verified bool   `json:"verified"`
				Error    string `json:"error"`
				Report   *struct {
					TotalPages  uint32 `json:"total_pages"`
					SchemaPages int    `json:"schema_pages"`
				} `json:"report"`
			} `json:"verify"`
		}
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal corrupt bundle: %v\n%s", err, out.String())
		}
		if rep.Healthy || rep.Verify == nil || rep.Verify.Verified || rep.Verify.Error == "" ||
			rep.Verify.Report == nil || rep.Verify.Report.SchemaPages == 0 {
			t.Fatalf("expected partial verify report on corrupt DB, got %+v\n%s", rep, out.String())
		}
	})

	t.Run("locked_db_with_live_socket_graceful_degradation", func(t *testing.T) {
		dbDir := t.TempDir()
		dbPath := filepath.Join(dbDir, "locked.ghala")
		d, err := ghala.Open(
			dbPath,
			ghala.WithTrackReaderStacks(true),
			ghala.WithSlowQueryLog(0, 8),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = d.Close() }()

		if _, err := d.Exec(ctx, `
			create table s { id = int primary_key, secret = text not_null };
			insert s [{ id = 1, secret = "live-secret-val" }];
		`); err != nil {
			t.Fatalf("Exec: %v", err)
		}
		rtx, err := d.BeginRead(ctx)
		if err != nil {
			t.Fatalf("BeginRead: %v", err)
		}
		defer func() { _ = rtx.Close() }()

		var got string
		_ = rtx.QueryRow(ctx, `from s | filter secret == "live-secret-val" | select { secret }`).Scan(&got)

		sockDir, err := os.MkdirTemp("/tmp", "gdoc-*")
		if err != nil {
			sockDir, err = os.MkdirTemp("", "gdoc-*")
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
		if code := run(
			[]string{"doctor", "--db", dbPath, "--socket", sockPath},
			strings.NewReader(""), &out, &errBuf,
		); code != 0 {
			t.Fatalf("doctor --db + --socket failed (%d): %s", code, errBuf.String())
		}

		js := out.String()
		if strings.Contains(js, dbDir) || strings.Contains(js, sockDir) ||
			strings.Contains(js, "live-secret-val") || strings.Contains(js, "cmd/ghala/doctor_test.go") {
			t.Fatalf("redacted --db + --socket doctor leaked path or secret literal:\n%s", js)
		}

		var rep struct {
			DBPath     string   `json:"db_path"`
			SocketPath string   `json:"socket_path"`
			Errors     []string `json:"errors"`
			Live       *struct {
				Readers []struct {
					ReaderID uint64 `json:"reader_id"`
					Stack    string `json:"stack"`
				} `json:"readers"`
				SlowQueries []struct {
					Query string `json:"query"`
				} `json:"slow_queries"`
				Storage []struct {
					ObjectName string `json:"object_name"`
				} `json:"storage"`
			} `json:"live"`
		}
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal live doctor bundle: %v\n%s", err, js)
		}
		if rep.DBPath != "<redacted>" || rep.SocketPath != "<redacted>" ||
			rep.Live == nil || len(rep.Live.Readers) == 0 ||
			len(rep.Live.SlowQueries) == 0 || len(rep.Live.Storage) == 0 || len(rep.Errors) == 0 {
			t.Fatalf("unexpected live+locked doctor bundle: %+v\n%s", rep, js)
		}
	})
}
