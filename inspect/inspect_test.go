package inspect_test

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ghala.dev"
	"ghala.dev/inspect"
)

func TestInspect_PublicAPIs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	plainPath := filepath.Join(dir, "plain.ghala")

	d, err := ghala.Open(plainPath)
	if err != nil {
		t.Fatalf("Open plain: %v", err)
	}
	if _, err := d.Exec(ctx, `
		create table docs { id = int primary_key, body = text not_null };
		insert docs [{ id = 1, body = "hello" }];
	`); err != nil {
		_ = d.Close()
		t.Fatalf("Exec: %v", err)
	}

	// Active rw writer holds exclusive lock: offline Header must return ErrLocked.
	if _, lerr := inspect.Header(plainPath); !errors.Is(lerr, ghala.ErrLocked) {
		_ = d.Close()
		t.Fatalf("expected ghala.ErrLocked, got %v", lerr)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	hRep, err := inspect.Header(plainPath)
	if err != nil {
		t.Fatalf("Header: %v", err)
	}
	if !hRep.Superblock.MagicValid || !hRep.Superblock.PrefixCRCValid || hRep.Superblock.ActiveMeta == nil {
		t.Fatalf("unexpected HeaderReport: %+v", hRep)
	}

	wRep, err := inspect.WAL(plainPath)
	if err != nil {
		t.Fatalf("WAL: %v", err)
	}
	if !wRep.Exists || wRep.CommittedTxCount == 0 {
		t.Fatalf("expected committed tx in WAL: %+v", wRep)
	}

	if _, perr := inspect.Page(plainPath, 0); !errors.Is(perr, ghala.ErrInvalidArgument) ||
		!strings.Contains(perr.Error(), "inspect header") {
		t.Fatalf("expected ErrInvalidArgument pointing to inspect header, got %v", perr)
	}

	pRep, err := inspect.Page(plainPath, 1)
	if err != nil {
		t.Fatalf("Page(1): %v", err)
	}
	if !pRep.Page.CRCValid || pRep.Page.KindName == "" {
		t.Fatalf("unexpected PageReport: %+v", pRep)
	}

	fRep, err := inspect.Freelist(plainPath)
	if err != nil {
		t.Fatalf("Freelist: %v", err)
	}
	if !fRep.MatchesMetaTotal {
		t.Fatalf("expected MatchesMetaTotal=true, got %+v", fRep)
	}

	// Encrypted DB: keyless inspect header/page vs keyed inspect freelist + JSON marshaling check.
	encPath := filepath.Join(dir, "enc.ghala")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	ed, err := ghala.Open(encPath, ghala.WithEncryption(key))
	if err != nil {
		t.Fatalf("Open enc: %v", err)
	}
	if _, err := ed.Exec(ctx, `create table t { id = int primary_key }`); err != nil {
		_ = ed.Close()
		t.Fatalf("enc create: %v", err)
	}
	if _, err := ed.Checkpoint(ctx, ghala.CheckpointRestart); err != nil {
		_ = ed.Close()
		t.Fatalf("CheckpointRestart: %v", err)
	}
	if err := ed.Close(); err != nil {
		t.Fatalf("enc Close: %v", err)
	}

	keylessHdr, err := inspect.Header(encPath)
	if err != nil {
		t.Fatalf("Header enc keyless: %v", err)
	}
	if !keylessHdr.Superblock.Encrypted || keylessHdr.Superblock.Decrypted {
		t.Fatalf("expected keyless encrypted header, got %+v", keylessHdr)
	}
	if _, ferr := inspect.Freelist(encPath); !errors.Is(ferr, ghala.ErrInvalidKey) {
		t.Fatalf("expected ErrInvalidKey on keyless Freelist, got %v", ferr)
	}

	keyedHdr, err := inspect.Header(encPath, inspect.WithKey(key))
	if err != nil {
		t.Fatalf("Header enc with key: %v", err)
	}
	hb, err := json.Marshal(keyedHdr)
	if err != nil {
		t.Fatalf("json.Marshal(HeaderReport): %v", err)
	}
	js := string(hb)
	if strings.Contains(strings.ToLower(js), "kdf_salt") || strings.Contains(strings.ToLower(js), "key_verifier") {
		t.Fatalf("secret field leaked in HeaderReport JSON:\n%s", js)
	}
	if !strings.Contains(js, `"db_salt"`) || !strings.Contains(js, `"decrypted":true`) {
		t.Fatalf("expected db_salt and decrypted in JSON:\n%s", js)
	}

	// Verify BaseOnly and RawBase options work as expected.
	if _, err := inspect.Page(encPath, 1, inspect.WithKey(key), inspect.WithBaseOnly(true)); err != nil {
		t.Fatalf("Page BaseOnly: %v", err)
	}
	_ = os.WriteFile(encPath+".vacuum-tmp", make([]byte, 4096), 0o600) // tiny < 8192 file ignored safely
	if _, err := inspect.Header(encPath, inspect.WithKey(key), inspect.WithRawBase(true)); err != nil {
		t.Fatalf("Header RawBase: %v", err)
	}

	// Reusing a single WithKey option across multiple calls must keep key intact.
	reusableKeyOpt := inspect.WithKey(key)
	if _, err := inspect.Header(encPath, reusableKeyOpt); err != nil {
		t.Fatalf("first reuse Header: %v", err)
	}
	if _, err := inspect.Freelist(encPath, reusableKeyOpt); err != nil {
		t.Fatalf("second reuse Freelist: %v", err)
	}

	// Invalid paths must return ErrInvalidArgument, not ErrCorrupt.
	for _, badPath := range []string{"", ":memory:"} {
		if _, err := inspect.Header(badPath); !errors.Is(err, ghala.ErrInvalidArgument) {
			t.Fatalf("Header(%q) err = %v, want ErrInvalidArgument", badPath, err)
		}
	}
}

func TestHeaderActiveSlotAndFreelistTrunks(t *testing.T) {
	ctx := t.Context()
	missing := filepath.Join(t.TempDir(), "does-not-exist.db")
	rep, err := inspect.Header(missing)
	if err == nil {
		t.Fatal("expected error for missing DB")
	}
	if rep.Superblock.ActiveSlot != -1 {
		t.Fatalf("pre-decode ActiveSlot = %d, want -1", rep.Superblock.ActiveSlot)
	}

	path := filepath.Join(t.TempDir(), "free.db")
	d, err := ghala.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `create table big { id = int primary_key, payload = text };`); err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("p", 3500)
	for i := range 30 {
		q := fmt.Sprintf(`insert big [ { id = %d, payload = "%s" } ];`, i, payload)
		if _, err := d.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(ctx, `from big | delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Checkpoint(ctx, ghala.CheckpointRestart); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	fl, err := inspect.Freelist(path)
	if err != nil {
		t.Fatalf("Freelist: %v", err)
	}
	if len(fl.Trunks) == 0 {
		t.Fatalf("expected at least one freelist trunk after deleting rows, got %+v", fl)
	}
}
