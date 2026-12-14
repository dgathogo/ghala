package db_test

import (
	"fmt"
	"strings"
	"testing"

	"ghala.dev/internal/db"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
)

func TestStorageStats_ObjectsNullsMVCCWriteTxAndMinPool(t *testing.T) {
	ctx := t.Context()
	e, err := db.Open(ctx, "storage.db", db.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: int64(pager.MinCacheFrames) * int64(page.PageSize),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `
		create table docs {
			id = int primary_key,
			tag = text not_null,
			body = text not_null
		};
		create index idx_docs_tag on docs { tag };
		create text index ft_docs_body on docs { body } tokenizer:words;
	`); err != nil {
		t.Fatalf("DDL: %v", err)
	}

	largeBody := strings.Repeat("ghala_toast_payload_", 400)
	for i := range 30 {
		body := fmt.Sprintf("short doc %d", i)
		if i%10 == 0 {
			body = largeBody + fmt.Sprintf("_%d", i)
		}
		if _, err := e.Exec(
			ctx,
			`insert docs [{ id = $1, tag = $2, body = $3 }]`,
			i+1,
			fmt.Sprintf("tag_%d", i%5),
			body,
		); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	// 1. Direct StorageStats API with IncludeToast=true vs false.
	fullStats, err := e.StorageStats(ctx, db.StorageStatsOptions{IncludeToast: true})
	if err != nil {
		t.Fatalf("StorageStats(IncludeToast=true): %v", err)
	}
	kindSeen := make(map[string]db.StorageObjectStats)
	for _, st := range fullStats {
		kindSeen[st.Kind] = st
	}
	for _, k := range []string{"table", "index", "fts", "toast"} {
		if _, ok := kindSeen[k]; !ok {
			t.Fatalf("missing kind %q in StorageStats: %+v", k, fullStats)
		}
	}
	if kindSeen["table"].TreeHeight < 1 || kindSeen["table"].ApproxFillPct <= 0 {
		t.Fatalf("invalid table stats: %+v", kindSeen["table"])
	}
	if kindSeen["toast"].RootPageID != 0 || kindSeen["toast"].HasTreeMetrics || kindSeen["toast"].PageCount == 0 {
		t.Fatalf("invalid toast stats: %+v", kindSeen["toast"])
	}
	if kindSeen["fts"].HasTreeMetrics || kindSeen["fts"].RootPageID == 0 {
		t.Fatalf("invalid fts stats: %+v", kindSeen["fts"])
	}

	// 2. Virtual table information_schema.storage SQL NULL semantics.
	r, err := e.Query(ctx, `from information_schema.storage | sort { table_name, kind, object_name }`)
	if err != nil {
		t.Fatalf("query information_schema.storage: %v", err)
	}
	defer func() { _ = r.Close() }()

	sawToastNulls := false
	sawFTSNulls := false
	for r.Next() {
		row, rerr := r.Row()
		if rerr != nil {
			t.Fatalf("Row: %v", rerr)
		}
		kind := row[2].Text()
		switch kind {
		case "toast":
			sawToastNulls = true
			if !row[3].IsNull() || !row[5].IsNull() || !row[6].IsNull() || !row[7].IsNull() || !row[8].IsNull() {
				t.Fatalf("expected NULL root_page_id/leaf/interior/height/fill on toast row, got %+v", row)
			}
		case "fts":
			sawFTSNulls = true
			if row[3].IsNull() || !row[5].IsNull() || !row[6].IsNull() || !row[7].IsNull() || !row[8].IsNull() {
				t.Fatalf("expected non-NULL root_page_id & NULL tree metrics on fts row, got %+v", row)
			}
		}
	}
	if !sawToastNulls || !sawFTSNulls {
		t.Fatalf("missing toast=%v fts=%v rows in information_schema.storage", sawToastNulls, sawFTSNulls)
	}

	// 3. MVCC isolation inside ReadTx + uncommitted table inside WriteTx.
	rtx, err := e.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	if _, err := e.Exec(ctx, `create table committed_later { id = int primary_key }`); err != nil {
		_ = rtx.Close()
		t.Fatalf("create committed_later: %v", err)
	}
	rr, err := rtx.Query(ctx, `from information_schema.storage | filter table_name == "committed_later"`)
	if err != nil {
		_ = rtx.Close()
		t.Fatalf("rtx query storage: %v", err)
	}
	if rr.Next() {
		_ = rr.Close()
		_ = rtx.Close()
		t.Fatal("ReadTx MVCC snapshot must not see committed_later")
	}
	_ = rr.Close()
	_ = rtx.Close()

	wtx, err := e.BeginWrite(ctx)
	if err != nil {
		t.Fatalf("BeginWrite: %v", err)
	}
	if _, err := wtx.Exec(ctx, `create table uncommitted_tbl { id = int primary_key }`); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("create uncommitted_tbl: %v", err)
	}
	wr, err := wtx.Query(ctx, `from information_schema.storage | filter table_name == "uncommitted_tbl"`)
	if err != nil {
		_ = wtx.Rollback()
		t.Fatalf("wtx query storage: %v", err)
	}
	if !wr.Next() {
		_ = wr.Close()
		_ = wtx.Rollback()
		t.Fatal("WriteTx must see uncommitted_tbl in information_schema.storage")
	}
	_ = wr.Close()
	_ = wtx.Rollback()
}

func TestStorageStats_FTSCountPagesReadsManifestOnly(t *testing.T) {
	ctx := t.Context()
	e, err := db.Open(ctx, "storage_fts.db", db.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: int64(pager.MinCacheFrames) * int64(page.PageSize),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = e.Close() }()

	if _, err := e.Exec(ctx, `
		create table docs {
			id = int primary_key,
			body = text not_null
		};
		create text index ft_docs_body on docs { body } tokenizer:words;
	`); err != nil {
		t.Fatalf("DDL: %v", err)
	}

	// Flush 15 separate FTS segments so FTS has far more segment pages than table pages.
	for i := range 15 {
		body := fmt.Sprintf("term_%d payload", i)
		if _, err := e.Exec(ctx, `insert docs [{ id = $1, body = $2 }]`, i+1, body); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	before := e.Stats().Pager
	stats, err := e.StorageStats(ctx, db.StorageStatsOptions{IncludeToast: false})
	if err != nil {
		t.Fatalf("StorageStats: %v", err)
	}
	after := e.Stats().Pager

	var ftsStat db.StorageObjectStats
	var found bool
	for _, st := range stats {
		if st.Kind == "fts" {
			ftsStat = st
			found = true
		}
	}
	if !found || ftsStat.PageCount < 6 {
		t.Fatalf("unexpected FTS StorageStats: found=%v stat=%+v", found, ftsStat)
	}

	reads := (after.CacheHits - before.CacheHits) + (after.CacheMisses - before.CacheMisses)
	// Reading 1 table leaf + 1 manifest page (instead of Verify reading all segment pages)
	// stays strictly below ftsStat.PageCount.
	if reads >= uint64(ftsStat.PageCount) {
		t.Fatalf(
			"StorageStats triggered %d buffer-pool page reads >= FTS PageCount (%d); expected manifest-only count",
			reads,
			ftsStat.PageCount,
		)
	}
}
