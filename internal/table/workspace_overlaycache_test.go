package table

import "testing"

// TestWorkspaceOverlay_CachedAndInvalidated pins T1.3: StagedIndexCandidates
// builds its per-index overlay once and reuses it across probes, and any
// staging change drops it so the next probe reflects the new state.
func TestWorkspaceOverlay_CachedAndInvalidated(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)

	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	key := emailKeyOf(t, view, "c@x")
	if got := overlayCandidates(t, view, "idx_email", key, key, true, true); len(got) != 1 {
		t.Fatalf("first probe = %v, want one candidate", got)
	}

	wsv := view.(*workspaceView)
	if wsv.tw.stagedOverlay == nil {
		t.Fatal("overlay not cached after a probe")
	}

	// A staging change invalidates the overlay.
	if _, _, _, err := view.InsertRows([][]any{{int64(4), "d@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	if wsv.tw.stagedOverlay != nil {
		t.Fatal("overlay cache not invalidated by staging")
	}

	// The next probe rebuilds and sees the new row.
	dKey := emailKeyOf(t, view, "d@x")
	if got := overlayCandidates(t, view, "idx_email", dKey, dKey, true, true); len(got) != 1 {
		t.Fatalf("probe after staging = %v, want one candidate", got)
	}
}

// TestWorkspaceOverlay_InvalidatedByRollback pins that a savepoint rollback
// drops the overlay so a stale (rolled-back) key is never proposed.
func TestWorkspaceOverlay_InvalidatedByRollback(t *testing.T) {
	_, ws, view := newWorkspaceFixture(t)

	sp := ws.Savepoint()
	if _, _, _, err := view.InsertRows([][]any{{int64(3), "c@x"}}, nil); err != nil {
		t.Fatalf("staged insert: %v", err)
	}
	key := emailKeyOf(t, view, "c@x")
	if got := overlayCandidates(t, view, "idx_email", key, key, true, true); len(got) != 1 {
		t.Fatalf("probe before rollback = %v, want one candidate", got)
	}

	ws.RollbackTo(sp)

	if got := overlayCandidates(t, view, "idx_email", key, key, true, true); len(got) != 0 {
		t.Fatalf("probe after rollback = %v, want none", got)
	}
}

// TestWorkspaceOverlay_UnknownIndex pins that an unknown index yields no
// candidates.
func TestWorkspaceOverlay_UnknownIndex(t *testing.T) {
	_, _, view := newWorkspaceFixture(t)
	if got := overlayCandidates(t, view, "no_such_index", nil, nil, false, false); len(got) != 0 {
		t.Fatalf("unknown index candidates = %v, want none", got)
	}
}
