package table

import (
	"reflect"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/index"
)

// TestSessionSet_BindSharesOneSessionPerTable pins the sharing invariant: every
// bind of one committed table returns the same bound view and holds one read
// lock, so a self-join's scan and index probe share it rather than each taking
// their own.
func TestSessionSet_BindSharesOneSessionPerTable(t *testing.T) {
	tbl := newProjectedTable(t)
	set := NewSessionSet()
	defer set.Close()

	first := set.Bind(tbl)
	second := set.Bind(tbl)
	if first != second {
		t.Fatal("binding one table twice returned different views")
	}
	if got := len(set.sessions); got != 1 {
		t.Fatalf("sessions = %d, want 1 (one read lock for one table)", got)
	}
}

// TestSessionSet_WorkspaceViewsShareOneSession pins that two ViewFor instances
// of one workspace table — distinct *workspaceView values over one
// *tableWorkspace — share a session, so a self-join inside a transaction binds
// one lock, not two.
func TestSessionSet_WorkspaceViewsShareOneSession(t *testing.T) {
	base, ws, _ := newWorkspaceFixture(t)
	set := NewSessionSet()
	defer set.Close()

	first := set.Bind(ws.ViewFor("t", base))
	second := set.Bind(ws.ViewFor("t", base))
	if first != second {
		t.Fatal("two workspace views of one table did not share a session")
	}
	if got := len(set.sessions); got != 1 {
		t.Fatalf("sessions = %d, want 1 (one base read lock)", got)
	}
}

// TestSessionSet_TwoTablesTwoSessions pins that distinct tables keep distinct
// sessions: sharing is per table, not global.
func TestSessionSet_TwoTablesTwoSessions(t *testing.T) {
	a := newProjectedTable(t)
	b := newProjectedTable(t)
	set := NewSessionSet()
	defer set.Close()

	if set.Bind(a) == set.Bind(b) {
		t.Fatal("two distinct tables shared one session")
	}
	if got := len(set.sessions); got != 2 {
		t.Fatalf("sessions = %d, want 2", got)
	}
}

// TestSessionSet_CloseReleasesAndResets pins that Close drops every session and
// re-arms the set, so a cached plan reusing the set binds fresh locks on the
// next execution.
func TestSessionSet_CloseReleasesAndResets(t *testing.T) {
	tbl := newProjectedTable(t)
	set := NewSessionSet()

	before := set.Bind(tbl)
	set.Close()
	if len(set.sessions) != 0 || len(set.byView) != 0 {
		t.Fatalf("Close left state behind: %d sessions, %d views", len(set.sessions), len(set.byView))
	}
	// Close is idempotent.
	set.Close()

	after := set.Bind(tbl)
	if after == before {
		t.Fatal("Bind after Close returned the stale bound view")
	}
	set.Close()
}

// TestSessionSet_BoundViewReadsMatchOriginal pins the bound view as a faithful
// lock-free stand-in: its scan, point read, and row count agree with the
// original view's.
func TestSessionSet_BoundViewReadsMatchOriginal(t *testing.T) {
	tbl := newProjectedTable(t)
	ids := scanRowIDs(t, tbl)

	set := NewSessionSet()
	defer set.Close()
	bound := set.Bind(tbl)

	if bound.RowCount() != tbl.RowCount() {
		t.Fatalf("RowCount = %d, want %d", bound.RowCount(), tbl.RowCount())
	}
	for _, id := range ids {
		want, err := tbl.RowAt(id)
		if err != nil {
			t.Fatalf("RowAt: %v", err)
		}
		got, err := bound.RowAt(id)
		if err != nil {
			t.Fatalf("bound RowAt: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("bound RowAt = %v, want %v", got, want)
		}
		wantP, err := tbl.RowAtProjected(id, []bool{false, true, false})
		if err != nil {
			t.Fatalf("RowAtProjected: %v", err)
		}
		gotP, err := bound.RowAtProjectedInto(nil, id, []bool{false, true, false})
		if err != nil {
			t.Fatalf("bound RowAtProjectedInto: %v", err)
		}
		if !reflect.DeepEqual(gotP, wantP) {
			t.Fatalf("bound RowAtProjectedInto = %v, want %v", gotP, wantP)
		}
	}

	iter, err := bound.Scan()
	if err != nil {
		t.Fatalf("bound Scan: %v", err)
	}
	if got := drainProjected(t, iter); len(got) != len(ids) {
		t.Fatalf("bound Scan yielded %d rows, want %d", len(got), len(ids))
	}
}

// TestSessionSet_BoundReadDoesNotRelock pins the T1.2 property directly: a read
// through a session-bound view takes no table read lock, so it cannot re-enter
// the lock the session already holds. With a writer queued behind the session's
// read lock, a second read lock would block forever; the bound read completes.
func TestSessionSet_BoundReadDoesNotRelock(t *testing.T) {
	tbl := newProjectedTable(t)
	ids := scanRowIDs(t, tbl)

	set := NewSessionSet()
	bound := set.Bind(tbl) // holds tbl.mu's read lock
	defer set.Close()

	// Queue a writer behind the session's read lock. It must not acquire the
	// lock while the session holds it, which also confirms it is now queued: any
	// further RLock blocks behind it.
	started := make(chan struct{})
	acquired := make(chan struct{})
	go func() {
		close(started)
		tbl.mu.Lock()
		close(acquired)
		tbl.mu.Unlock()
	}()
	<-started
	select {
	case <-acquired:
		t.Fatal("writer acquired the table lock while the session held it")
	case <-time.After(20 * time.Millisecond):
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := bound.RowAtProjectedInto(nil, ids[0], nil); err != nil {
			t.Errorf("bound read: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session-bound read blocked behind a queued writer: it re-entered the read lock")
	}
}

// TestSessionSet_BoundWorkspaceImplementsIndexOverlay pins R1.2: binding a
// workspace view preserves table.IndexOverlay (so staged inserts and patched
// rows remain visible through the session-bound view), while binding a
// committed *Table does not expose IndexOverlay.
func TestSessionSet_BoundWorkspaceImplementsIndexOverlay(t *testing.T) {
	base, ws, _ := newWorkspaceFixture(t)
	v := ws.ViewFor("t", base)
	if _, _, _, err := v.InsertRows([][]any{{int64(99), "staged@example.com"}}, nil); err != nil {
		t.Fatalf("stage insert: %v", err)
	}

	set := NewSessionSet()
	defer set.Close()

	if _, isOverlay := set.Bind(base).(IndexOverlay); isOverlay {
		t.Fatal("session-bound committed *Table must not implement IndexOverlay")
	}

	bound := set.Bind(v)
	ov, isOverlay := bound.(IndexOverlay)
	if !isOverlay {
		t.Fatal("session-bound workspaceView does not implement IndexOverlay")
	}

	key, ok, err := index.EncodeIndexKey(base.ColumnMeta()[1].KeyMeta(), "staged@example.com")
	if err != nil || !ok {
		t.Fatalf("encode key: ok=%v err=%v", ok, err)
	}
	ids, err := ov.StagedIndexCandidates("idx_email", key, key, true, true)
	if err != nil {
		t.Fatalf("StagedIndexCandidates: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("StagedIndexCandidates returned %d rows, want 1", len(ids))
	}
}

// TestSessionSet_BoundWorkspaceOverlayDoesNotRelock pins that building the
// staged overlay for patched committed rows through a session-bound workspace
// view does not re-enter the base table's read lock.
func TestSessionSet_BoundWorkspaceOverlayDoesNotRelock(t *testing.T) {
	base, ws, _ := newWorkspaceFixture(t)
	committedIDs := scanRowIDs(t, base)
	v := ws.ViewFor("t", base)
	update := []CellUpdate{{RowID: committedIDs[0], ColIdx: 1, NewVal: "patched@example.com"}}
	if _, _, err := v.UpdateRows(update, nil); err != nil {
		t.Fatalf("stage update: %v", err)
	}

	set := NewSessionSet()
	bound := set.Bind(v) // holds base.mu's read lock
	defer set.Close()

	ov, ok := bound.(IndexOverlay)
	if !ok {
		t.Fatal("session-bound workspaceView does not implement IndexOverlay")
	}

	started := make(chan struct{})
	acquired := make(chan struct{})
	go func() {
		close(started)
		base.mu.Lock()
		close(acquired)
		base.mu.Unlock()
	}()
	<-started
	select {
	case <-acquired:
		t.Fatal("writer acquired the table lock while the session held it")
	case <-time.After(20 * time.Millisecond):
	}

	key, encOK, err := index.EncodeIndexKey(base.ColumnMeta()[1].KeyMeta(), "patched@example.com")
	if err != nil || !encOK {
		t.Fatalf("encode key: ok=%v err=%v", encOK, err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		ids, err := ov.StagedIndexCandidates("idx_email", key, key, true, true)
		if err != nil {
			t.Errorf("StagedIndexCandidates: %v", err)
			return
		}
		if len(ids) != 1 || ids[0] != committedIDs[0] {
			t.Errorf("StagedIndexCandidates = %v, want [%v]", ids, committedIDs[0])
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StagedIndexCandidates blocked behind a queued writer: it re-entered the read lock")
	}
}
