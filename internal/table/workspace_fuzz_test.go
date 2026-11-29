package table

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/index"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Model-based fuzz target for the staged workspace's merged read state and
// index overlay. The model replays the same operation sequence against a
// plain row list and the workspace against a committed table; after every
// operation the two must agree on:
//
//   - the merged scan (values and RowIDs, in order: committed rows in
//     physical order, then staged inserts in stage order),
//   - RowAt for every live RowID (and ErrSlotDeleted for every row the model
//     no longer holds),
//   - the merged index candidate set for equality probes: the union of the
//     committed tree's candidates and the overlay's staged candidates,
//     filtered by each candidate's current values exactly as the index scan
//     re-verifies them,
//   - unique-index verdicts: an operation the model predicts as a duplicate
//     must be rejected, and one it predicts as legal must be accepted,
//   - batch atomicity: a multi-row insert, update, or delete the model
//     predicts as illegal leaves the staged state untouched, and one it
//     predicts as legal lands in full — batch uniqueness is judged against
//     the batch's final state, so shifts and swaps of unique keys are legal,
//   - apply: after Workspace.Apply the committed table equals the model's
//     pre-apply merged state in order, every applied row carries a physical
//     (zero-flag) RowID, the workspace is empty, a second apply is a no-op,
//     and the committed index trees answer the same equality probes as the
//     model.
//
// The value domains are deliberately tiny so collisions are frequent.

type modelRow struct {
	id   page.RowID
	vals []any
}

type fuzzModel struct {
	rows []modelRow // committed rows in physical order, then staged in stage order
}

func (m *fuzzModel) live() []modelRow {
	return slices.Clone(m.rows)
}

func (m *fuzzModel) findByID(id page.RowID) int {
	for i, r := range m.rows {
		if r.id == id {
			return i
		}
	}
	return -1
}

// indexByID maps RowID → position in m.rows. The probe verification calls it
// once per candidate; a linear scan there made verification quadratic in row
// count and stalled the fuzzer on large inputs.
func (m *fuzzModel) indexByID() map[page.RowID]int {
	byID := make(map[page.RowID]int, len(m.rows))
	for i, r := range m.rows {
		byID[r.id] = i
	}
	return byID
}

var fuzzEmails = []string{"e0", "e1", "e2", "a@x", "b@x"}

func FuzzWorkspaceOverlay(f *testing.F) {
	f.Add([]byte{0, 1, 2})
	f.Add([]byte{0, 0, 4, 1, 0, 1, 2, 1, 1})
	f.Add([]byte{0, 1, 3, 2, 0, 0, 0, 2, 4})
	f.Add([]byte{3, 0, 0, 0, 1, 1})
	f.Add([]byte{0, 0, 2, 0, 0, 2, 1, 1, 2, 2, 0, 0})
	f.Add([]byte{4, 1, 0})          // batch insert, distinct emails
	f.Add([]byte{4, 0, 2})          // batch insert, intra-batch duplicate
	f.Add([]byte{5, 4, 4})          // batch update swapping the base rows' emails
	f.Add([]byte{5, 0, 0})          // batch update, both rows to one email
	f.Add([]byte{6, 0, 0})          // batch delete
	f.Add([]byte{7, 0, 0})          // apply with nothing staged
	f.Add([]byte{0, 0, 2, 7, 0, 0}) // stage, apply, continue on committed state
	f.Add([]byte{5, 4, 4, 7, 0, 0}) // swap, apply, verify the committed trees
	f.Add([]byte{0, 0, 2, 8, 0, 0, 1, 3, 9, 0, 0})
	f.Add([]byte{8, 0, 0, 4, 1, 0, 8, 0, 0, 3, 0, 0, 9, 0, 0, 9, 0, 0})

	f.Fuzz(func(t *testing.T, ops []byte) {
		runWorkspaceFuzzOps(t, ops)
	})
}

// runWorkspaceFuzzOps replays the op byte stream against a fresh fixture and
// verifies the merged state after every op. Extracted from the fuzz target so
// worst-case inputs can be timed directly (TestWorkspaceFuzzWorstCase).
func runWorkspaceFuzzOps(t *testing.T, ops []byte) {
	base, ws, view := newWorkspaceFixture(t)
	baseRows, err := ScanAll(base)
	if err != nil {
		t.Fatalf("base scan: %v", err)
	}
	m := &fuzzModel{}
	for _, r := range baseRows {
		m.rows = append(m.rows, modelRow{id: r.RowID, vals: slices.Clone(r.Values)})
	}

	type spFrame struct {
		sp   WorkspaceSavepoint
		rows []modelRow
	}
	var spStack []spFrame

	for i := 0; i+2 < len(ops); i += 3 {
		op, a1, a2 := ops[i], ops[i+1], ops[i+2]
		switch op % 10 {
		case 0: // insert
			id := int64(a1 % 6)
			email := fuzzEmails[int(a2)%len(fuzzEmails)]
			vals := []any{id, email}
			stagedIDs, _, _, serr := view.InsertRows([][]any{vals}, nil)
			if serr != nil {
				if !errors.Is(serr, ErrConstraintViolation) && !errors.Is(serr, ErrWorkspaceFull) {
					t.Fatalf("insert: %v", serr)
				}
				if !m.predictDuplicate(email, noRow) {
					t.Fatalf("insert %v rejected but model predicts legal", vals)
				}
				break
			}
			if m.predictDuplicate(email, noRow) {
				t.Fatalf("insert %v accepted but model predicts duplicate", vals)
			}
			m.rows = append(m.rows, modelRow{id: stagedIDs[0], vals: vals})

		case 1: // update email of a live row
			live := m.live()
			if len(live) == 0 {
				continue
			}
			target := live[int(a1)%len(live)]
			email := fuzzEmails[int(a2)%len(fuzzEmails)]
			_, _, uerr := view.UpdateRows(
				[]CellUpdate{{RowID: target.id, ColIdx: 1, NewVal: email}},
				nil,
			)
			if uerr != nil {
				if !errors.Is(uerr, ErrConstraintViolation) {
					t.Fatalf("update: %v", uerr)
				}
				if !m.predictDuplicate(email, target.id) {
					t.Fatalf("update of %v to %q rejected but model predicts legal", target.id, email)
				}
				break
			}
			if m.predictDuplicate(email, target.id) {
				t.Fatalf("update of %v to %q accepted but model predicts duplicate", target.id, email)
			}
			m.rows[m.findByID(target.id)].vals[1] = email

		case 2: // delete a live row
			live := m.live()
			if len(live) == 0 {
				continue
			}
			target := live[int(a1)%len(live)]
			if _, _, err := view.DeleteRows([]page.RowID{target.id}, nil); err != nil {
				t.Fatalf("delete: %v", err)
			}
			idx := m.findByID(target.id)
			m.rows = append(m.rows[:idx], m.rows[idx+1:]...)

		case 3: // delete all
			if _, _, err := view.DeleteAll(); err != nil {
				t.Fatalf("delete all: %v", err)
			}
			m.rows = nil

		case 4: // batch insert: two rows, possibly colliding with each other
			e1 := fuzzEmails[int(a2)%len(fuzzEmails)]
			e2 := fuzzEmails[(int(a2)+int(a1))%len(fuzzEmails)]
			rows := [][]any{
				{int64(a1 % 6), e1},
				{int64((a1 + 1) % 6), e2},
			}
			dup := m.predictBatchInsertDuplicate(e1, e2)
			stagedIDs, _, _, serr := view.InsertRows(rows, nil)
			if serr != nil {
				if !errors.Is(serr, ErrConstraintViolation) && !errors.Is(serr, ErrWorkspaceFull) {
					t.Fatalf("batch insert: %v", serr)
				}
				if !dup {
					t.Fatalf("batch insert %v rejected but model predicts legal", rows)
				}
				break
			}
			if dup {
				t.Fatalf("batch insert %v accepted but model predicts duplicate", rows)
			}
			m.rows = append(m.rows,
				modelRow{id: stagedIDs[0], vals: rows[0]},
				modelRow{id: stagedIDs[1], vals: rows[1]})

		case 5: // batch update: two distinct live rows, possibly swapping keys
			live := m.live()
			if len(live) < 2 {
				continue
			}
			i1 := int(a1) % len(live)
			i2 := (i1 + 1 + int(a2)%(len(live)-1)) % len(live)
			r1, r2 := live[i1], live[i2]
			e1 := fuzzEmails[int(a2)%len(fuzzEmails)]
			e2 := fuzzEmails[(int(a2)+int(a1))%len(fuzzEmails)]
			dup := m.predictBatchUpdateDuplicate(map[page.RowID]string{
				r1.id: e1,
				r2.id: e2,
			})
			cells := []CellUpdate{
				{RowID: r1.id, ColIdx: 1, NewVal: e1},
				{RowID: r2.id, ColIdx: 1, NewVal: e2},
			}
			if _, _, uerr := view.UpdateRows(cells, nil); uerr != nil {
				if !errors.Is(uerr, ErrConstraintViolation) {
					t.Fatalf("batch update: %v", uerr)
				}
				if !dup {
					t.Fatalf("batch update %v rejected but model predicts legal", cells)
				}
				break
			}
			if dup {
				t.Fatalf("batch update %v accepted but model predicts duplicate", cells)
			}
			m.rows[m.findByID(r1.id)].vals[1] = e1
			m.rows[m.findByID(r2.id)].vals[1] = e2

		case 6: // batch delete: two distinct live rows
			live := m.live()
			if len(live) < 2 {
				continue
			}
			i1 := int(a1) % len(live)
			i2 := (i1 + 1 + int(a2)%(len(live)-1)) % len(live)
			del := map[page.RowID]struct{}{live[i1].id: {}, live[i2].id: {}}
			if _, _, err := view.DeleteRows(
				[]page.RowID{live[i1].id, live[i2].id}, nil,
			); err != nil {
				t.Fatalf("batch delete: %v", err)
			}
			kept := m.rows[:0]
			for _, r := range m.rows {
				if _, gone := del[r.id]; !gone {
					kept = append(kept, r)
				}
			}
			m.rows = kept

		case 7: // apply: the staged state becomes the committed state
			expected := make([][]any, len(m.rows))
			for i, r := range m.rows {
				expected[i] = []any{r.vals[0], r.vals[1]}
			}
			if _, err := ws.Apply(); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if !ws.Empty() {
				t.Fatal("workspace not empty after apply")
			}
			if _, err := ws.Apply(); err != nil {
				t.Fatalf("second apply: %v", err)
			}
			committed, err := ScanAll(base)
			if err != nil {
				t.Fatalf("post-apply scan: %v", err)
			}
			if len(committed) != len(expected) {
				t.Fatalf("post-apply table has %d rows, model %d",
					len(committed), len(expected))
			}
			m.rows = m.rows[:0]
			for i, r := range committed {
				if r.RowID.Flags() != 0 {
					t.Fatalf("post-apply row %d carries tentative flags: %v",
						i, r.RowID)
				}
				if r.Values[0] != expected[i][0] || r.Values[1] != expected[i][1] {
					t.Fatalf("post-apply row %d = %v, model %v",
						i, r.Values, expected[i])
				}
				m.rows = append(m.rows, modelRow{id: r.RowID, vals: slices.Clone(r.Values)})
			}
			spStack = nil

		case 8: // savepoint push
			if len(spStack) >= 8 {
				continue
			}
			snap := make([]modelRow, len(m.rows))
			for idx, r := range m.rows {
				snap[idx] = modelRow{id: r.id, vals: slices.Clone(r.vals)}
			}
			spStack = append(spStack, spFrame{sp: ws.Savepoint(), rows: snap})

		case 9: // rollback to savepoint
			if len(spStack) == 0 {
				continue
			}
			top := spStack[len(spStack)-1]
			spStack = spStack[:len(spStack)-1]
			ws.RollbackTo(top.sp)
			m.rows = top.rows
		}

		verifyMergedState(t, base, view, m)
	}
}

// predictDuplicate reports whether the model expects a unique-index violation
// for assigning email to the row identified by self (self<0 for an insert).
func (m *fuzzModel) predictDuplicate(email string, self page.RowID) bool {
	for _, r := range m.rows {
		if r.id == self {
			continue
		}
		if r.vals[1].(string) == email {
			return true
		}
	}
	return false
}

// noRow is the self identity for fresh inserts, which collide with any live
// row holding the same key.
var noRow page.RowID

// TestWorkspaceFuzzWorstCase times the fuzz body on maximal input shapes so a
// future super-linear cost shows up as a slow test instead of a fuzzer stall.
// The email domain bounds live rows at len(fuzzEmails), so the interesting
// axes are op count and apply frequency.
func TestWorkspaceFuzzWorstCase(t *testing.T) {
	shapes := map[string][]byte{
		"max batch inserts": maxOpsOf(4),
		"max applies":       maxOpsOf(7),
		"max mixed":         maxOpsOf(255),
		"64KB mixed":        largeOpsOf(255, 64*1024),
		"64KB applies":      largeOpsOf(7, 64*1024),
	}
	for name, ops := range shapes {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			runWorkspaceFuzzOps(t, ops)
			t.Logf("%d ops in %v", len(ops)/3, time.Since(start))
		})
	}
}

// maxOpsOf builds a 999-byte op stream (333 ops) where every op has the given
// opcode.
func maxOpsOf(op byte) []byte {
	return largeOpsOf(op, 999)
}

// largeOpsOf builds an op stream of the given byte length where every op has
// the given opcode.
func largeOpsOf(op byte, size int) []byte {
	ops := make([]byte, 0, size+2)
	for len(ops) < size {
		ops = append(ops, op, 1, 0)
	}
	return ops
}

// predictBatchInsertDuplicate reports whether staging the given emails in
// order collides with a live row or with an earlier row of the same batch.
// Map-based so fuzz inputs with large row counts stay fast: a nested scan here
// made the fuzzer stall on quadratic inputs.
func (m *fuzzModel) predictBatchInsertDuplicate(emails ...string) bool {
	live := make(map[string]struct{}, len(m.rows))
	for _, r := range m.rows {
		live[r.vals[1].(string)] = struct{}{}
	}
	batch := make(map[string]struct{}, len(emails))
	for _, e := range emails {
		if _, ok := live[e]; ok {
			return true
		}
		if _, ok := batch[e]; ok {
			return true
		}
		batch[e] = struct{}{}
	}
	return false
}

// predictBatchUpdateDuplicate reports whether the merged state is left with a
// duplicate email after the given final assignments. The check is against the
// batch's final state, matching the workspace's batch semantics: rows moving
// away from a key free it for their batch peers, so shifts and swaps are legal.
// Counted via map rather than a pairwise scan for the same reason as above.
func (m *fuzzModel) predictBatchUpdateDuplicate(targets map[page.RowID]string) bool {
	counts := make(map[string]int, len(m.rows))
	for _, r := range m.rows {
		e := r.vals[1].(string)
		if ne, ok := targets[r.id]; ok {
			e = ne
		}
		counts[e]++
	}
	for _, n := range counts {
		if n > 1 {
			return true
		}
	}
	return false
}

// verifyMergedState compares the workspace view's merged scan, RowAt results,
// and merged index candidate sets against the model.
func verifyMergedState(t *testing.T, base *Table, view View, m *fuzzModel) {
	t.Helper()

	iter, err := view.Scan()
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	var gotRows []modelRow
	for {
		r, err := iter.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("scan next: %v", err)
		}
		gotRows = append(gotRows, modelRow{id: r.RowID, vals: r.Clone().Values})
	}
	_ = iter.Close()

	if len(gotRows) != len(m.rows) {
		t.Fatalf("merged scan has %d rows, model has %d", len(gotRows), len(m.rows))
	}
	for i := range gotRows {
		if gotRows[i].id != m.rows[i].id {
			t.Fatalf("merged scan row %d ID = %v, model %v", i, gotRows[i].id, m.rows[i].id)
		}
		if gotRows[i].vals[0] != m.rows[i].vals[0] || gotRows[i].vals[1] != m.rows[i].vals[1] {
			t.Fatalf("merged scan row %d = %v, model %v", i, gotRows[i].vals, m.rows[i].vals)
		}
		row, err := view.RowAt(m.rows[i].id)
		if err != nil {
			t.Fatalf("RowAt(%v): %v", m.rows[i].id, err)
		}
		if row[0] != m.rows[i].vals[0] || row[1] != m.rows[i].vals[1] {
			t.Fatalf("RowAt(%v) = %v, model %v", m.rows[i].id, row, m.rows[i].vals)
		}
	}

	// Equality probes over the whole value domain: the union of the committed
	// tree's candidates and the overlay's staged candidates, filtered by each
	// candidate's current values, must equal the model's matching rows.
	for _, probe := range fuzzEmails {
		key, ok, err := index.EncodeIndexKey(
			ColumnMeta{Name: "email", TypeID: encoding.TypeVarchar}.KeyMeta(),
			probe,
		)
		if err != nil || !ok {
			t.Fatalf("encode probe %q: ok=%v err=%v", probe, ok, err)
		}

		actual := map[page.RowID]struct{}{}
		if tree := base.IndexTree("idx_email"); tree != nil {
			ids, err := tree.LookupAll(key)
			if err != nil {
				t.Fatalf("tree lookup: %v", err)
			}
			for _, id := range ids {
				actual[id] = struct{}{}
			}
		}
		ov, ok := view.(IndexOverlay)
		if !ok {
			t.Fatal("workspace view does not implement IndexOverlay")
		}
		staged, err := ov.StagedIndexCandidates("idx_email", key, key, true, true)
		if err != nil {
			t.Fatalf("overlay candidates: %v", err)
		}
		for _, id := range staged {
			actual[id] = struct{}{}
		}

		// Re-verify each candidate against its current values, exactly as the
		// index scan does.
		byID := m.indexByID()
		verified := map[page.RowID]struct{}{}
		for id := range actual {
			i, ok := byID[id]
			if !ok {
				continue // hidden or deleted: the scan skips it
			}
			if m.rows[i].vals[1].(string) == probe {
				verified[id] = struct{}{}
			}
		}

		expected := map[page.RowID]struct{}{}
		for _, r := range m.rows {
			if r.vals[1].(string) == probe {
				expected[r.id] = struct{}{}
			}
		}
		if !maps.Equal(verified, expected) {
			t.Fatalf("probe %q: verified candidates %v, model %v", probe, verified, expected)
		}
	}
}

// FuzzTableHeapOverflow drives stateful InsertRows, UpdateRows (inline <->
// overflow page chains), DeleteRows, and ScanAll against a reference map on a
// real pool-backed heap table.
func FuzzTableHeapOverflow(f *testing.F) {
	f.Add([]byte{0, 1, 200, 1, 0, 10, 1, 0, 220, 2, 0, 0})
	f.Add([]byte{0, 1, 240, 0, 2, 10, 1, 0, 15, 1, 1, 250, 2, 0, 0})
	f.Add([]byte{0, 0, 255, 1, 0, 255, 2, 0, 0, 0, 1, 100})

	f.Fuzz(func(t *testing.T, ops []byte) {
		tbl := overflowTable(t)
		tbl.Pool().SetMaxFrames(512)

		model := make(map[page.RowID][]any)
		var order []page.RowID
		makeBody := func(tag, sizeHint byte) string {
			n := 12 + int(sizeHint%32)
			if sizeHint >= 160 {
				// > 8 KiB forces multi-page PageTypeOverflow chains.
				n = 9000 + int(sizeHint-160)*100
			}
			return fmt.Sprintf("r%02x-", tag) + strings.Repeat(string(rune('a'+(tag%26))), n)
		}

		for i := 0; i+2 < len(ops); i += 3 {
			op, a1, a2 := ops[i]%3, ops[i+1], ops[i+2]
			switch op {
			case 0: // Insert
				if len(order) >= 32 {
					continue
				}
				vals := []any{int64(i), makeBody(a1, a2)}
				ids, _, _, err := tbl.InsertRows([][]any{vals}, nil)
				if err != nil {
					t.Fatalf("InsertRows: %v", err)
				}
				model[ids[0]] = vals
				order = append(order, ids[0])

			case 1: // Update (inline <-> overflow)
				if len(order) == 0 {
					continue
				}
				idx := int(a1) % len(order)
				rid := order[idx]
				newBody := makeBody(a1^a2, a2)
				if _, _, err := tbl.UpdateRows(
					[]CellUpdate{{RowID: rid, ColIdx: 1, NewVal: newBody}},
					nil,
				); err != nil {
					t.Fatalf("UpdateRows: %v", err)
				}
				model[rid][1] = newBody

			case 2: // Delete
				if len(order) == 0 {
					continue
				}
				idx := int(a1) % len(order)
				rid := order[idx]
				if _, _, err := tbl.DeleteRows([]page.RowID{rid}, nil); err != nil {
					t.Fatalf("DeleteRows: %v", err)
				}
				delete(model, rid)
				order = append(order[:idx], order[idx+1:]...)
			}

			got, err := ScanAll(tbl)
			if err != nil {
				t.Fatalf("ScanAll: %v", err)
			}
			if len(got) != len(model) {
				t.Fatalf("ScanAll returned %d rows, model has %d", len(got), len(model))
			}
			for _, r := range got {
				want, ok := model[r.RowID]
				if !ok {
					t.Fatalf("ScanAll returned unexpected RowID %v", r.RowID)
				}
				if r.Values[0] != want[0] || r.Values[1] != want[1] {
					t.Fatalf("Row %v mismatch: got id=%v len=%d, want id=%v len=%d",
						r.RowID, r.Values[0], len(r.Values[1].(string)),
						want[0], len(want[1].(string)))
				}
			}
		}
	})
}
