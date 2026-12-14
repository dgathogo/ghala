package ghala_test

import (
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ghala.dev"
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

	// Active rw writer holds exclusive lock: offline InspectHeader must return ErrLocked.
	if _, lerr := ghala.InspectHeader(plainPath); !errors.Is(lerr, ghala.ErrLocked) {
		_ = d.Close()
		t.Fatalf("expected ghala.ErrLocked, got %v", lerr)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	hRep, err := ghala.InspectHeader(plainPath)
	if err != nil {
		t.Fatalf("InspectHeader: %v", err)
	}
	if !hRep.Superblock.MagicValid || !hRep.Superblock.PrefixCRCValid || hRep.Superblock.ActiveMeta == nil {
		t.Fatalf("unexpected HeaderInspectReport: %+v", hRep)
	}

	wRep, err := ghala.InspectWAL(plainPath)
	if err != nil {
		t.Fatalf("InspectWAL: %v", err)
	}
	if !wRep.Exists || wRep.CommittedTxCount == 0 {
		t.Fatalf("expected committed tx in WAL: %+v", wRep)
	}

	if _, perr := ghala.InspectPage(plainPath, 0); !errors.Is(perr, ghala.ErrInvalidArgument) ||
		!strings.Contains(perr.Error(), "inspect header") {
		t.Fatalf("expected ErrInvalidArgument pointing to inspect header, got %v", perr)
	}

	pRep, err := ghala.InspectPage(plainPath, 1)
	if err != nil {
		t.Fatalf("InspectPage(1): %v", err)
	}
	if !pRep.Page.CRCValid || pRep.Page.KindName == "" {
		t.Fatalf("unexpected PageInspectReport: %+v", pRep)
	}

	fRep, err := ghala.InspectFreelist(plainPath)
	if err != nil {
		t.Fatalf("InspectFreelist: %v", err)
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

	keylessHdr, err := ghala.InspectHeader(encPath)
	if err != nil {
		t.Fatalf("InspectHeader enc keyless: %v", err)
	}
	if !keylessHdr.Superblock.Encrypted || keylessHdr.Superblock.Decrypted {
		t.Fatalf("expected keyless encrypted header, got %+v", keylessHdr)
	}
	if _, ferr := ghala.InspectFreelist(encPath); !errors.Is(ferr, ghala.ErrInvalidKey) {
		t.Fatalf("expected ErrInvalidKey on keyless InspectFreelist, got %v", ferr)
	}

	keyedHdr, err := ghala.InspectHeader(encPath, ghala.WithInspectKey(key))
	if err != nil {
		t.Fatalf("InspectHeader enc with key: %v", err)
	}
	hb, err := json.Marshal(keyedHdr)
	if err != nil {
		t.Fatalf("json.Marshal(HeaderInspectReport): %v", err)
	}
	js := string(hb)
	if strings.Contains(strings.ToLower(js), "kdf_salt") || strings.Contains(strings.ToLower(js), "key_verifier") {
		t.Fatalf("secret field leaked in HeaderInspectReport JSON:\n%s", js)
	}
	if !strings.Contains(js, `"db_salt"`) || !strings.Contains(js, `"decrypted":true`) {
		t.Fatalf("expected db_salt and decrypted in JSON:\n%s", js)
	}

	// Verify BaseOnly and RawBase options work as expected.
	if _, err := ghala.InspectPage(encPath, 1, ghala.WithInspectKey(key), ghala.WithInspectBaseOnly(true)); err != nil {
		t.Fatalf("InspectPage BaseOnly: %v", err)
	}
	_ = os.WriteFile(encPath+".vacuum-tmp", make([]byte, 4096), 0o600) // tiny < 8192 file ignored safely
	if _, err := ghala.InspectHeader(encPath, ghala.WithInspectKey(key), ghala.WithInspectRawBase(true)); err != nil {
		t.Fatalf("InspectHeader RawBase: %v", err)
	}

	// Reusing a single WithInspectKey option across multiple calls must keep key intact.
	reusableKeyOpt := ghala.WithInspectKey(key)
	if _, err := ghala.InspectHeader(encPath, reusableKeyOpt); err != nil {
		t.Fatalf("first reuse InspectHeader: %v", err)
	}
	if _, err := ghala.InspectFreelist(encPath, reusableKeyOpt); err != nil {
		t.Fatalf("second reuse InspectFreelist: %v", err)
	}

	// Invalid paths must return ErrInvalidArgument, not ErrCorrupt.
	for _, badPath := range []string{"", ":memory:"} {
		if _, err := ghala.InspectHeader(badPath); !errors.Is(err, ghala.ErrInvalidArgument) {
			t.Fatalf("InspectHeader(%q) err = %v, want ErrInvalidArgument", badPath, err)
		}
	}
}
