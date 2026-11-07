package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
)

// Contract: a checkpoint must never reclaim a page a live table still
// references. Regression: a multi-page heap's non-root pages were re-derived as
// orphans at reopen and then zeroed by the next checkpoint, losing their rows.
func TestOrphanSweep_DoesNotZeroLiveChainPages(t *testing.T) {
	withoutSync(t)
	dbPath := filepath.Join(t.TempDir(), "orphan_chain.zdb")
	ctx := context.Background()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(ctx, `create table big { id = int primary_key, tag = text }`); err != nil {
		t.Fatalf("create: %v", err)
	}
	const n = 500
	for i := 1; i <= n; i++ {
		q := fmt.Sprintf(`insert big [ { id: %d, tag: "tag-%04d" } ]`, i, i)
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	big, err := db.provider.GetPhysical("big")
	if err != nil {
		t.Fatalf("physical: %v", err)
	}
	big.ReadLock()
	ids := big.HeapPageIDs()
	big.ReadUnlock()
	if len(ids) < 2 {
		t.Skipf("need a multi-page heap, got %d page(s)", len(ids))
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = db2.Close() }()

	// A live page must never be re-derived as an orphan.
	orphanSet := make(map[uint32]struct{})
	for _, o := range db2.orphans.Snapshot() {
		orphanSet[o] = struct{}{}
	}
	for _, id := range ids {
		if _, bad := orphanSet[uint32(id)]; bad {
			t.Errorf("live heap page %d was re-derived as an orphan", id)
		}
	}

	// A checkpoint must leave the live pages intact on disk.
	if _, err := db2.Exec(ctx, `checkpoint`); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	for _, id := range ids {
		off := int(id) * page.PageSize
		sp, err := page.WrapSlottedPage(data[off : off+page.PageSize])
		if err != nil {
			t.Fatalf("wrap page %d: %v", id, err)
		}
		if sp.SlotCount() == 0 {
			t.Errorf("live heap page %d was zeroed by the orphan sweep", id)
		}
	}
}
