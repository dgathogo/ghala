package ghala_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"ghala.dev"
)

var generateCompat = flag.Bool("generate-compat", false, "regenerate committed Format v1 golden compat fixtures")

// compatTestKey is the deterministic 32-byte encryption key used to generate
// and verify testdata/compat/v1_encrypted.ghala.
var compatTestKey = []byte("ghala-v1-compat-fixture-key-0001")

type compatMeta struct {
	Author string `ghala:"author"`
	Rev    int64  `ghala:"rev"`
}

type compatDocRow struct {
	ID   int64      `ghala:"id"`
	Slug string     `ghala:"slug"`
	Kind int64      `ghala:"kind"`
	Meta compatMeta `ghala:"meta"`
}

func buildCompatFixture(t *testing.T, outPath string, key []byte) {
	t.Helper()
	ctx := t.Context()
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	_ = os.Remove(outPath)
	_ = os.Remove(outPath + "-wal")

	opts := []ghala.Option{ghala.WithDurability(ghala.DurabilityPowerLoss)}
	if len(key) > 0 {
		opts = append(opts, ghala.WithEncryption(key))
	}
	db, err := ghala.Open(outPath, opts...)
	if err != nil {
		t.Fatalf("ghala.Open(%s): %v", outPath, err)
	}

	const ddl = `
		create enum doc_kind { note = 1, guide = 2 }
		create type meta_info = { author = text, rev = int }
		create table docs {
			id = int primary_key,
			slug = text unique,
			kind = doc_kind not_null,
			meta = meta_info not_null,
			payload = json not_null,
			title = text not_null,
			body = text not_null,
			score = int not_null
		}
		create index idx_docs_score on docs { score }
	`
	if _, err := db.Exec(ctx, ddl); err != nil {
		_ = db.Close()
		t.Fatalf("DDL(%s): %v", outPath, err)
	}

	seeds := []struct {
		id      int64
		slug    string
		kind    string
		author  string
		rev     int64
		payload string
		title   string
		body    string
		score   int64
	}{
		{
			1, "mvcc-wal", "doc_kind.guide", "alice", 3,
			`{"tag":"storage","stable":true}`,
			"MVCC WAL architecture", "Deterministic crash recovery and checksum verification", 95,
		},
		{
			2, "btree-scan", "doc_kind.note", "bob", 1,
			`{"tag":"index","stable":true}`,
			"Secondary BTree index", "Ordered range scans with covering include columns", 80,
		},
		{
			3, "fts-wand", "doc_kind.guide", "carol", 2,
			`{"tag":"search","stable":true}`,
			"Block-Max WAND search", "Full-text BM25F scoring and trigram matching", 90,
		},
	}
	for _, s := range seeds {
		stmt := fmt.Sprintf(`insert docs [{
			id = $1, slug = $2, kind = %s,
			meta = { author = $3, rev = $4 },
			payload = $5, title = $6, body = $7, score = $8
		}]`, s.kind)
		if _, err := db.Exec(ctx, stmt,
			s.id, s.slug, s.author, s.rev, s.payload, s.title, s.body, s.score,
		); err != nil {
			_ = db.Close()
			t.Fatalf("insert %d: %v", s.id, err)
		}
	}

	if _, err := db.Exec(ctx, `create text index tidx_docs_words on docs { title, body } tokenizer:words`); err != nil {
		_ = db.Close()
		t.Fatalf("create words FTS index: %v", err)
	}
	if _, err := db.Exec(ctx, `create text index tidx_docs_tri on docs { title } tokenizer:trigram`); err != nil {
		_ = db.Close()
		t.Fatalf("create trigram FTS index: %v", err)
	}
	if _, err := db.Checkpoint(ctx, ghala.CheckpointRestart); err != nil {
		_ = db.Close()
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close(%s): %v", outPath, err)
	}
	// Remove empty WAL sidecar so only the single compacted Format v1 database file is committed.
	_ = os.Remove(outPath + "-wal")
}

func TestCompatFixtures(t *testing.T) {
	ctx := t.Context()
	plainPath := filepath.Join("testdata", "compat", "v1_plaintext.ghala")
	encPath := filepath.Join("testdata", "compat", "v1_encrypted.ghala")

	if *generateCompat {
		buildCompatFixture(t, plainPath, nil)
		buildCompatFixture(t, encPath, compatTestKey)
	}

	verifyFixture(t, ctx, plainPath, nil)
	verifyFixture(t, ctx, encPath, compatTestKey)

	// Encrypted fixture must reject missing or incorrect keys cleanly.
	if _, err := ghala.VerifyFile(ctx, encPath); !errors.Is(err, ghala.ErrInvalidKey) {
		t.Fatalf("VerifyFile(%s) without key = %v, want ErrInvalidKey", encPath, err)
	}
	badKey := append([]byte(nil), compatTestKey...)
	badKey[0] ^= 0xFF
	if _, err := ghala.VerifyFile(ctx, encPath, ghala.WithEncryption(badKey)); !errors.Is(err, ghala.ErrInvalidKey) {
		t.Fatalf("VerifyFile(%s) wrong key = %v, want ErrInvalidKey", encPath, err)
	}
}

func verifyFixture(t *testing.T, ctx context.Context, path string, key []byte) {
	t.Helper()

	var opts []ghala.Option
	if len(key) > 0 {
		opts = append(opts, ghala.WithEncryption(key))
	}
	rep, err := ghala.VerifyFile(ctx, path, opts...)
	if err != nil || rep.TotalPages == 0 || rep.VerifiedTables != 1 ||
		rep.VerifiedIndexes < 1 || rep.VerifiedTextIndexes < 2 {
		t.Fatalf("VerifyFile(%s): rep=%+v err=%v", path, rep, err)
	}

	roOpts := append([]ghala.Option{ghala.WithReadOnly(true)}, opts...)
	db, err := ghala.Open(path, roOpts...)
	if err != nil {
		t.Fatalf("Open read-only(%s): %v", path, err)
	}
	defer func() { _ = db.Close() }()

	// Point lookup + ScanStruct (enum + composite struct).
	rows, err := db.Query(ctx, `from docs | filter id == 1 | select { id, slug, kind, meta }`)
	if err != nil {
		t.Fatalf("Query(%s): %v", path, err)
	}
	var got []compatDocRow
	for rows.Next() {
		var row compatDocRow
		if err := rows.ScanStruct(&row); err != nil {
			_ = rows.Close()
			t.Fatalf("ScanStruct(%s): %v", path, err)
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("rows.Err(%s): %v", path, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if len(got) != 1 || got[0].ID != 1 || got[0].Slug != "mvcc-wal" ||
		got[0].Kind != 2 || got[0].Meta.Author != "alice" || got[0].Meta.Rev != 3 {
		t.Fatalf("unexpected row in %s: %+v", path, got)
	}

	// Secondary index range scan + JSON extract.
	var slug string
	if err := db.QueryRow(
		ctx,
		`from docs | filter score >= 85 && (json.get "$.tag" payload) == "search" | select { slug }`,
	).Scan(&slug); err != nil || slug != "fts-wand" {
		t.Fatalf("index/JSON query(%s) = (%q, %v), want fts-wand", path, slug, err)
	}

	// FTS words search Top-K.
	var ftsID int64
	if err := db.QueryRow(ctx, `from docs | search "recovery" | take 1 | select { id }`).Scan(&ftsID); err != nil ||
		ftsID != 1 {
		t.Fatalf("FTS search(%s) = (%d, %v), want id=1", path, ftsID, err)
	}

	// Trigram substring match (`~`).
	var triID int64
	if err := db.QueryRow(ctx, `from docs | filter title ~ "WAND" | select { id }`).Scan(&triID); err != nil ||
		triID != 3 {
		t.Fatalf("trigram search(%s) = (%d, %v), want id=3", path, triID, err)
	}
}
