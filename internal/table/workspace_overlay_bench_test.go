package table

import (
	"fmt"
	"testing"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/storage"
)

// benchStagedOverlay builds a workspace with n staged rows and an index, and
// returns the overlay view plus the encoded key of one of the rows.
func benchStagedOverlay(b *testing.B, n int) (IndexOverlay, []byte) {
	b.Helper()
	tbl := NewTableWithMeta(
		[]string{"id", "email"},
		[]ColumnMeta{
			{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true},
			{Name: "email", TypeID: encoding.TypeVarchar},
		},
	)
	tbl.SetRootPageID(10)
	pool, err := buffer.NewPool(storage.NewMemIO(), 64)
	if err != nil {
		b.Fatalf("NewPool: %v", err)
	}
	tbl.SetPool(pool)
	next := uint32(11)
	tbl.SetHeapAllocator(func() (uint32, error) { id := next; next++; return id, nil })
	tbl.RegisterIndex(IndexMeta{Name: "idx_email", Columns: []string{"email"}}, nil)

	ws := NewWorkspace(nil)
	view := ws.ViewFor("t", tbl)
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i + 1), fmt.Sprintf("u%06d@x", i)}
	}
	if _, _, _, err := view.InsertRows(rows, nil); err != nil {
		b.Fatalf("staged insert: %v", err)
	}

	key, ok, err := index.EncodeIndexKey(
		ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(),
		"u000500@x",
	)
	if err != nil || !ok {
		b.Fatalf("encode key: ok=%v err=%v", ok, err)
	}
	return view.(IndexOverlay), key
}

// BenchmarkWorkspaceOverlay_StagedCandidates measures a probe against a large
// staged set once the overlay is cached: the per-probe cost is the exact-key
// lookup, independent of the staged row count.
func BenchmarkWorkspaceOverlay_StagedCandidates(b *testing.B) {
	ov, key := benchStagedOverlay(b, 2000)
	if _, err := ov.StagedIndexCandidates("idx_email", key, key, true, true); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ov.StagedIndexCandidates("idx_email", key, key, true, true); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWorkspaceOverlay_StagedCandidatesRebuild forces the overlay to be
// rebuilt on every probe, reproducing the pre-cache cost (re-encode and
// range-test every staged row per probe) for comparison.
func BenchmarkWorkspaceOverlay_StagedCandidatesRebuild(b *testing.B) {
	ov, key := benchStagedOverlay(b, 2000)
	w := ov.(*workspaceView)
	b.ReportAllocs()
	for b.Loop() {
		w.tw.invalidateOverlay()
		if _, err := ov.StagedIndexCandidates("idx_email", key, key, true, true); err != nil {
			b.Fatal(err)
		}
	}
}
