package table

import (
	"sync"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// SessionSet gives one query a single read lock per table, shared by every
// operator that reads that table. A query that both scans a table and probes
// its index — a self-join — then holds the table's read lock once, instead of
// re-entering it per probe: the index probe takes no lock of its own, so the
// re-entrancy the join plan records (T1.2) is removed rather than tolerated,
// and no operator locks per row.
//
// A set is bound into the operator tree at plan build and re-armed on every
// execution. Bind acquires a view's read lock on first use and returns a
// lock-free view; Close releases every session's read lock. The engine drives
// the lifecycle in lockstep with the read gate: it closes the set when the
// plan's stream is exhausted or the plan is closed.
type SessionSet struct {
	mu       sync.Mutex
	byView   map[any]View
	sessions []*session
}

// session owns one view's read lock for the query's lifetime.
type session struct {
	release func()
	once    sync.Once
}

func (s *session) close() {
	if s != nil && s.release != nil {
		s.once.Do(s.release)
	}
}

// NewSessionSet returns an empty set.
func NewSessionSet() *SessionSet {
	return &SessionSet{byView: make(map[any]View)}
}

// Bind returns a view whose reads take no lock, because the set holds that
// view's read lock for the query's lifetime. Binding the same table twice
// returns the same bound view, so the scan and the index probe of a self-join
// share one lock. A nil view, or a view the set cannot bind (anything but a
// committed *Table or a workspace view over one), is returned unchanged and
// keeps its own locking.
func (s *SessionSet) Bind(v View) View {
	if s == nil || v == nil {
		return v
	}
	key := sessionKey(v)
	if key == nil {
		return v
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if bound, ok := s.byView[key]; ok {
		return bound
	}
	reader, release := newSessionReader(v)
	if reader == nil {
		return v
	}
	s.sessions = append(s.sessions, &session{release: release})
	sv := &sessionView{View: v, reader: reader}
	var bound View = sv
	if wr, ok := reader.(*workspaceReader); ok {
		bound = &sessionOverlayView{sessionView: sv, wr: wr}
	}
	s.byView[key] = bound
	return bound
}

// OpenCount returns the number of read locks the set currently holds, one per
// bound table. It is a diagnostic: a query that scans and probes one table
// (a self-join) holds one, so a plan that reads N distinct tables holds N while
// its stream is open and zero once the set is closed.
func (s *SessionSet) OpenCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// Close releases every session's read lock and resets the set for the next
// execution. It is idempotent, so a caller may Close on exhaustion and again on
// Close.
func (s *SessionSet) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	sessions := s.sessions
	s.sessions = nil
	s.byView = make(map[any]View)
	s.mu.Unlock()
	for _, sess := range sessions {
		sess.close()
	}
}

// sessionKey returns the identity two views of one table share, so a self-join
// binds both sides once. A committed view's identity is its *Table; a workspace
// view's is its per-table workspace, because Workspace.ViewFor hands back a
// fresh *workspaceView per call but the *tableWorkspace is stable.
func sessionKey(v View) any {
	switch t := v.(type) {
	case *Table:
		return t
	case *workspaceView:
		return t.tw
	}
	return nil
}

// viewReader serves one view's reads with no locking, because the set holds the
// view's read lock.
type viewReader interface {
	scan(project []bool) (RowIterator, error)
	scanFiltered(project []bool, filter *encoding.RawFilterSpec) (RowIterator, error)
	rowAtProjectedInto(dst []any, overflowBuf []byte, id page.RowID, project []bool) ([]any, []byte, error)
	rowAtProjectedIntoBorrowedJSONB(dst []any, overflowBuf []byte, id page.RowID, project []bool) ([]any, []byte, error)
	rowAtProjectedFilteredInto(
		dst []any,
		overflowBuf []byte,
		id page.RowID,
		project []bool,
		filter *encoding.RawFilterSpec,
	) ([]any, bool, []byte, error)
	rowCount() int
	indexTree(name string) *index.Tree
	distinctKeys(name string) (int, bool)
	countRange(name string, lo, hi []byte, inclLo, inclHi bool) (int, bool)
}

// newSessionReader acquires v's read lock and returns a reader that assumes the
// lock is held, plus the release to hand back to the session. A view the set
// cannot bind returns (nil, nil).
func newSessionReader(v View) (viewReader, func()) {
	switch t := v.(type) {
	case *Table:
		t.ReadLock()
		return &tableReader{t}, t.ReadUnlock
	case *workspaceView:
		base, release := newSessionReader(t.tw.base)
		if base == nil {
			return nil, nil
		}
		return &workspaceReader{w: t, base: base}, release
	}
	return nil, nil
}

// sessionView is a View whose reads take no lock of their own, because its read
// session holds the underlying view's read lock. Write methods are promoted
// from the embedded View and keep their own locking; the read path never calls
// them.
type sessionView struct {
	View
	reader viewReader
}

func (s *sessionView) Scan() (RowIterator, error) { return s.reader.scan(nil) }

func (s *sessionView) ScanProjected(project []bool) (RowIterator, error) {
	return s.reader.scan(project)
}

func (s *sessionView) ScanProjectedFiltered(project []bool, filter *encoding.RawFilterSpec) (RowIterator, error) {
	return s.reader.scanFiltered(project, filter)
}

func (s *sessionView) RowAt(id page.RowID) ([]any, error) {
	row, _, err := s.reader.rowAtProjectedInto(nil, nil, id, nil)
	return row, err
}

func (s *sessionView) RowAtProjected(id page.RowID, project []bool) ([]any, error) {
	row, _, err := s.reader.rowAtProjectedInto(nil, nil, id, project)
	return row, err
}

func (s *sessionView) RowAtProjectedInto(dst []any, id page.RowID, project []bool) ([]any, error) {
	row, _, err := s.reader.rowAtProjectedInto(dst, nil, id, project)
	return row, err
}

func (s *sessionView) RowAtProjectedIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	return s.reader.rowAtProjectedInto(dst, overflowBuf, id, project)
}

func (s *sessionView) RowAtProjectedIntoBufBorrowedJSONB(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	return s.reader.rowAtProjectedIntoBorrowedJSONB(dst, overflowBuf, id, project)
}

func (s *sessionView) RowAtProjectedFilteredIntoBuf(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	filter *encoding.RawFilterSpec,
) ([]any, bool, []byte, error) {
	return s.reader.rowAtProjectedFilteredInto(dst, overflowBuf, id, project, filter)
}

func (s *sessionView) RowCount() int { return s.reader.rowCount() }

func (s *sessionView) IndexTree(name string) *index.Tree { return s.reader.indexTree(name) }

func (s *sessionView) DistinctKeys(name string) (int, bool) { return s.reader.distinctKeys(name) }

func (s *sessionView) CountRange(name string, lo, hi []byte, inclLo, inclHi bool) (int, bool) {
	return s.reader.countRange(name, lo, hi, inclLo, inclHi)
}

// sessionOverlayView wraps a session-bound workspace view so it continues to
// implement IndexOverlay and reads patched committed rows through the session's
// lock-free workspaceReader rather than re-entering the base table's read lock.
type sessionOverlayView struct {
	*sessionView
	wr *workspaceReader
}

func (s *sessionOverlayView) StagedIndexCandidates(
	indexName string,
	low, high []byte,
	lowIncl, highIncl bool,
) ([]page.RowID, error) {
	return stagedIndexCandidatesWith(s.wr.w.tw, indexName, low, high, lowIncl, highIncl, s.wr.rowAt)
}

func (s *sessionOverlayView) StagedTextCandidates(indexName, column, needle string) ([]page.RowID, error) {
	return stagedTextCandidatesWith(s.wr.w.tw, indexName, column, needle, s.wr.rowAt)
}

// tableReader reads a committed table with its read lock already held.
type tableReader struct {
	t *Table
}

func (r *tableReader) scan(project []bool) (RowIterator, error) {
	return r.scanFiltered(project, nil)
}

func (r *tableReader) scanFiltered(project []bool, filter *encoding.RawFilterSpec) (RowIterator, error) {
	if r.t.virtual {
		return &sliceIterator{rows: r.t.virtualRows}, nil
	}
	if !projectable(project, r.t.columnMeta) {
		project = nil
	}
	cur, err := r.t.newCursorReadLocked(project)
	if err != nil {
		return nil, err
	}
	cur.rawFilter = filter
	return cur, nil
}

func (r *tableReader) rowAtProjectedInto(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	if !projectable(project, r.t.columnMeta) {
		project = nil
	}
	return r.t.rowAtProjectedLockedIntoBuf(dst, overflowBuf, id, project, false)
}

func (r *tableReader) rowAtProjectedIntoBorrowedJSONB(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	if !projectable(project, r.t.columnMeta) {
		project = nil
	}
	return r.t.rowAtProjectedLockedIntoBuf(dst, overflowBuf, id, project, true)
}

func (r *tableReader) rowAtProjectedFilteredInto(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	filter *encoding.RawFilterSpec,
) ([]any, bool, []byte, error) {
	if !projectable(project, r.t.columnMeta) {
		project = nil
	}
	return r.t.rowAtProjectedFilteredLockedIntoBuf(dst, overflowBuf, id, project, false, filter)
}

func (r *tableReader) rowCount() int { return r.t.rowCountLocked() }

func (r *tableReader) indexTree(name string) *index.Tree { return r.t.indexTrees[name] }

func (r *tableReader) distinctKeys(name string) (int, bool) {
	tree := r.t.indexTrees[name]
	if tree == nil {
		return 0, false
	}
	return tree.DistinctKeys()
}

func (r *tableReader) countRange(name string, lo, hi []byte, inclLo, inclHi bool) (int, bool) {
	tree := r.t.indexTrees[name]
	if tree == nil {
		return 0, false
	}
	n, err := tree.CountRange(lo, hi, inclLo, inclHi)
	if err != nil {
		return 0, false
	}
	return n, true
}

// workspaceReader reads a workspace view with the base table's read lock already
// held: it mirrors workspaceView's read methods, but decodes committed rows
// through the base reader rather than re-locking the base table.
type workspaceReader struct {
	w    *workspaceView
	base viewReader
}

func (r *workspaceReader) scan(project []bool) (RowIterator, error) {
	tw := r.w.tw
	if !projectable(project, tw.base.ColumnMeta()) {
		project = nil
	}
	base, err := r.base.scan(project)
	if err != nil {
		return nil, err
	}
	return &mergedIterator{
		base:    base,
		tw:      tw,
		meta:    tw.base.ColumnMeta(),
		project: project,
	}, nil
}

func (r *workspaceReader) scanFiltered(project []bool, _ *encoding.RawFilterSpec) (RowIterator, error) {
	return r.scan(project)
}

func (r *workspaceReader) rowAtProjectedInto(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	return workspaceRowAtProjectedInto(
		r.w.tw, dst, overflowBuf, id, project,
		r.base.rowAtProjectedInto, r.base.rowAtProjectedIntoBorrowedJSONB, false,
	)
}

func (r *workspaceReader) rowAtProjectedIntoBorrowedJSONB(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
) ([]any, []byte, error) {
	return workspaceRowAtProjectedInto(
		r.w.tw, dst, overflowBuf, id, project,
		r.base.rowAtProjectedInto, r.base.rowAtProjectedIntoBorrowedJSONB, true,
	)
}

func (r *workspaceReader) rowAtProjectedFilteredInto(
	dst []any,
	overflowBuf []byte,
	id page.RowID,
	project []bool,
	filter *encoding.RawFilterSpec,
) ([]any, bool, []byte, error) {
	return workspaceRowAtProjectedFilteredInto(
		r.w.tw, dst, overflowBuf, id, project, filter,
		r.base.rowAtProjectedFilteredInto, r.base.rowAtProjectedInto,
	)
}

// rowAt decodes the merged row at the given RowID in full, matching
// workspaceView.RowAt but with the base read through the session.
func (r *workspaceReader) rowAt(id page.RowID) ([]any, error) {
	tw := r.w.tw
	if id.Flags() != 0 {
		s, ok := tw.tentative[id]
		if !ok || s.dead {
			return nil, page.ErrSlotDeleted
		}
		return append([]any(nil), s.vals...), nil
	}
	if tw.hidden(id) {
		return nil, page.ErrSlotDeleted
	}
	row, _, err := r.base.rowAtProjectedInto(nil, nil, id, nil)
	if err != nil {
		return nil, err
	}
	if cells, ok := tw.patches[id]; ok {
		row = applyCellUpdates(tw.base.ColumnMeta(), row, cells)
	}
	return row, nil
}

func (r *workspaceReader) rowCount() int {
	tw := r.w.tw
	if tw.deleteAll {
		return tw.liveStaged
	}
	return r.base.rowCount() - len(tw.deleted) + tw.liveStaged
}

func (r *workspaceReader) indexTree(name string) *index.Tree { return r.w.tw.base.IndexTree(name) }

func (r *workspaceReader) distinctKeys(name string) (int, bool) {
	tree := r.w.tw.base.IndexTree(name)
	if tree == nil {
		return 0, false
	}
	return tree.DistinctKeys()
}

func (r *workspaceReader) countRange(name string, lo, hi []byte, inclLo, inclHi bool) (int, bool) {
	tree := r.w.tw.base.IndexTree(name)
	if tree == nil {
		return 0, false
	}
	n, err := tree.CountRange(lo, hi, inclLo, inclHi)
	if err != nil {
		return 0, false
	}
	return n, true
}
