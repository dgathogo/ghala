// Package buffer fuzz target: an operation-sequence model check over the pool.
//
// The fuzzer drives random sequences of pool operations against an in-memory
// storage backend and maintains a reference model of the pool's residency and
// pin state. After every operation the pool state must agree with the model.
// Contracts:
//   - Every operation returns a result or a sentinel error — never a panic.
//   - ResidentCount always equals the model's resident set; per-page pin
//     counts always match the model.
//   - NewPage's allocator is monotonic and never reissues an ID.
//   - The durability tripwire is exact: a refused flush leaves the frame dirty
//     with its LSN unchanged; a successful FlushAll leaves every frame clean.
//   - FlushAllDurable never returns ErrWALNotDurable — refusals are skipped,
//     not propagated.
//   - DeletePage drops residency when unpinned and returns ErrPagePinned while
//     pins remain; a later fetch of a deleted ID re-reads storage.
package buffer

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/dgathogo/zenithdb/internal/page"
	"github.com/dgathogo/zenithdb/internal/storage"
	"github.com/dgathogo/zenithdb/internal/storage/iotest"
)

// fuzzPoolState is the reference model mirrored against the pool after every
// operation. Dirty/LSN state is asserted through the live *Frame references
// the model holds (frames are shared objects, not copies), which sidesteps the
// pool's nondeterministic map iteration order inside FlushAll.
type fuzzPoolState struct {
	capacity int                // pool capacity
	resident map[page.ID]int    // page ID -> outstanding pins
	frames   map[page.ID]*Frame // page ID -> live frame reference
	nextPage page.ID            // expected next NewPage allocation
}

func newFuzzPoolState(capacity int) *fuzzPoolState {
	return &fuzzPoolState{
		capacity: capacity,
		resident: make(map[page.ID]int),
		frames:   make(map[page.ID]*Frame),
	}
}

// sentinelPoolErr reports whether err is an acceptable outcome for a pool
// operation under fuzzed conditions.
func sentinelPoolErr(err error) bool {
	return err == nil ||
		errors.Is(err, ErrPageNotInPool) ||
		errors.Is(err, ErrNoVictim) ||
		errors.Is(err, ErrWALNotDurable) ||
		errors.Is(err, ErrPageResident) ||
		errors.Is(err, ErrPagePinned) ||
		errors.Is(err, ErrNotPinned) ||
		errors.Is(err, storage.ErrShortRead)
}

// reconcile drops model entries for pages the pool evicted since the last
// operation. A fetch-miss eviction is invisible to the caller, so residency is
// re-verified through PinCount; evicted pages leave the model entirely.
func (s *fuzzPoolState) reconcile(t *testing.T, p *Pool) {
	t.Helper()
	for id := range s.resident {
		if _, err := p.PinCount(id); errors.Is(err, ErrPageNotInPool) {
			delete(s.resident, id)
			delete(s.frames, id)
		}
	}
}

// check reconciles then verifies: eviction is legal during any operation that
// calls acquireFrame (FetchPage miss, NewPage, NewPageWithID), so the model
// drops pages the pool no longer holds before comparing counts.
func (s *fuzzPoolState) check(t *testing.T, p *Pool, label string) {
	t.Helper()
	s.reconcile(t, p)
	gotCap := p.Capacity()
	if gotCap < 3 || gotCap > 6 {
		t.Fatalf("%s: capacity = %d outside [3, 6]", label, gotCap)
	}
	s.capacity = gotCap
	if got := p.ResidentCount(); got != len(s.resident) {
		t.Fatalf("%s: resident count = %d, want %d", label, got, len(s.resident))
	}
	for id, wantPins := range s.resident {
		got, err := p.PinCount(id)
		if err != nil {
			t.Fatalf("%s: page %d in model but PinCount failed: %v", label, id, err)
		}
		if got != wantPins {
			t.Fatalf("%s: page %d pins = %d, want %d", label, id, got, wantPins)
		}
	}
}

// FuzzPoolOpSequence decodes the input as a stream of 3-byte operation groups
// and replays them against a fresh 3-frame pool. Small capacity + 16 possible
// page IDs forces constant eviction pressure, pin exhaustion, and WAL-gated
// write-backs in every run.
//
// Operation encoding (b0 = op selector, b1 = page/id byte, b2 = flags):
//   - b0&7: 0 Fetch, 1 Unpin, 2 FlushPage, 3 NewPage, 4 NewPageWithID,
//     5 DeletePage, 6 FlushAll, 7 FlushAllDurable
//   - b1: page ID = b1 % 16
//   - b2 bits 0-1: LSN stamped on Unpin-dirty / NewPage (0, 5, 10, 15)
//   - b2 bits 2-3: durable LSN provider level (disabled, 5, 10, unbounded)
func FuzzPoolOpSequence(f *testing.F) {
	// Scripted seeds: each exercises one documented pool behavior end to end.
	seeds := [][]byte{
		// NewPage, fetch hit (pins 2), unpin twice clean.
		{0x03, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00},
		// NewPage (LSN 10, durable=5), unpin dirty, FlushAll refuses, then
		// durable=10 lets it through.
		{0x03, 0x00, 0x06, 0x01, 0x00, 0x06, 0x06, 0x00, 0x04, 0x06, 0x00, 0x08},
		// Fill the 3-frame pool with pinned pages, then force ErrNoVictim.
		{0x03, 0x00, 0x00, 0x03, 0x01, 0x00, 0x03, 0x02, 0x00, 0x00, 0x0A, 0x00},
		// NewPage, unpin dirty, delete while tracked, refetch (ErrShortRead:
		// the dirty page was never written to storage).
		{0x03, 0x00, 0x00, 0x01, 0x00, 0x01, 0x05, 0x00, 0x00, 0x00, 0x00, 0x00},
		// NewPageWithID collision: same ID twice, second must be ErrPageResident.
		{0x04, 0x07, 0x00, 0x04, 0x07, 0x00},
		// FlushAllDurable with an unstamped dirty frame: refusal skipped, no error.
		{0x03, 0x00, 0x00, 0x07, 0x00, 0x04},
	}
	for _, s := range seeds {
		f.Add(s)
	}
	// Empty input: the model check runs against a fresh pool.
	f.Add([]byte(nil))

	f.Fuzz(func(t *testing.T, ops []byte) {
		fio := iotest.NewFaultIO()
		p, err := NewPool(fio, 3)
		if err != nil {
			t.Fatalf("new pool: %v", err)
		}
		p.SetMaxFrames(6)

		st := newFuzzPoolState(3)
		var durable atomic.Uint64
		durable.Store(0xFFFF_FFFF)

		for i := 0; i+3 <= len(ops); i += 3 {
			op := ops[i] % 9
			id := page.ID(ops[i+1] % 16)
			lsnChoice := uint64(ops[i+2]&0x03) * 5
			durableLevel := (ops[i+2] >> 2) & 0x03

			// The durable level is re-armed every op so sequences can move the
			// tripwire mid-run (disabled / 5 / 10 / effectively-unbounded).
			switch durableLevel {
			case 0:
				p.SetDurableLSNProvider(nil)
			case 1:
				durable.Store(5)
				p.SetDurableLSNProvider(func() uint64 { return durable.Load() })
			case 2:
				durable.Store(10)
				p.SetDurableLSNProvider(func() uint64 { return durable.Load() })
			default:
				durable.Store(0xFFFF_FFFF)
				p.SetDurableLSNProvider(func() uint64 { return durable.Load() })
			}

			switch op {
			case 0: // FetchPage
				st.reconcile(t, p)
				fr, ferr := p.FetchPage(id)
				if !sentinelPoolErr(ferr) {
					t.Fatalf("FetchPage(%d) unexpected error: %v", id, ferr)
				}
				switch {
				case ferr == nil:
					if pins, was := st.resident[id]; was {
						st.resident[id] = pins + 1
					} else {
						st.resident[id] = 1
						st.frames[id] = fr
						if fr.IsDirty() || fr.LSN() != 0 {
							t.Fatalf("FetchPage(%d) returned a dirty or stamped frame from storage", id)
						}
					}
				case errors.Is(ferr, ErrWALNotDurable):
					// A refused eviction leaves its dirty unpinned victim resident.
					victim := false
					for q, pins := range st.resident {
						if pins == 0 && st.frames[q].IsDirty() {
							victim = true
							break
						}
					}
					if !victim {
						t.Fatal("FetchPage WAL refusal without a dirty unpinned resident victim")
					}
				default: // ErrNoVictim, ErrShortRead: state unchanged
				}

			case 1: // UnpinPage
				st.reconcile(t, p)
				dirty := ops[i+2]&0x01 != 0
				uerr := p.UnpinPage(id, dirty)
				if !sentinelPoolErr(uerr) {
					t.Fatalf("UnpinPage(%d) unexpected error: %v", id, uerr)
				}
				if uerr == nil {
					st.resident[id]--
					fr := st.frames[id]
					if dirty {
						fr.SetLSN(lsnChoice)
						if !fr.IsDirty() {
							t.Fatalf("UnpinPage(%d, dirty) left the frame clean", id)
						}
					}
				}

			case 2: // FlushPage
				st.reconcile(t, p)
				flushErr := p.FlushPage(id)
				if !sentinelPoolErr(flushErr) {
					t.Fatalf("FlushPage(%d) unexpected error: %v", id, flushErr)
				}
				fr := st.frames[id]
				switch {
				case flushErr == nil && fr != nil:
					if fr.IsDirty() {
						t.Fatalf("FlushPage(%d) succeeded but the frame is still dirty", id)
					}
				case errors.Is(flushErr, ErrWALNotDurable):
					if fr == nil || !fr.IsDirty() {
						t.Fatalf("FlushPage(%d) refused but the frame is not dirty", id)
					}
				}

			case 3: // NewPage
				st.reconcile(t, p)
				// The pool skips resident IDs (claimed via NewPageWithID) so a
				// reissue cannot orphan a frame; mirror that in the model.
				expected := st.nextPage
				for _, ok := st.resident[expected]; ok; _, ok = st.resident[expected] {
					expected++
				}
				nid, nfr, nerr := p.NewPage()
				if !sentinelPoolErr(nerr) {
					t.Fatalf("NewPage unexpected error: %v", nerr)
				}
				if nerr == nil {
					if nid != expected {
						t.Fatalf("NewPage id = %d, want %d (allocator regressed)", nid, expected)
					}
					st.nextPage = nid + 1
					st.resident[nid] = 1
					st.frames[nid] = nfr
					if !nfr.IsDirty() || nfr.PinCount() != 1 {
						t.Fatalf("NewPage frame not pinned-dirty: pins=%d dirty=%v", nfr.PinCount(), nfr.IsDirty())
					}
					nfr.SetLSN(lsnChoice)
				}

			case 4: // NewPageWithID
				st.reconcile(t, p)
				// Mirror the pool's ordering: the allocator advances past the
				// claimed ID after the resident check but before acquireFrame, so
				// the advance persists even when acquireFrame fails.
				if _, ok := st.resident[id]; !ok && id >= st.nextPage {
					st.nextPage = id + 1
				}
				nfr, werr := p.NewPageWithID(id)
				if !sentinelPoolErr(werr) {
					t.Fatalf("NewPageWithID(%d) unexpected error: %v", id, werr)
				}
				if werr == nil {
					if _, ok := st.resident[id]; ok {
						t.Fatalf("NewPageWithID(%d) succeeded on a resident page", id)
					}
					st.resident[id] = 1
					st.frames[id] = nfr
					nfr.SetLSN(lsnChoice)
				} else if errors.Is(werr, ErrPageResident) {
					if _, ok := st.resident[id]; !ok {
						t.Fatalf("NewPageWithID(%d) ErrPageResident but model says absent", id)
					}
				}

			case 5: // DeletePage
				st.reconcile(t, p)
				derr := p.DeletePage(id)
				if !sentinelPoolErr(derr) {
					t.Fatalf("DeletePage(%d) unexpected error: %v", id, derr)
				}
				switch {
				case derr == nil:
					if pins, ok := st.resident[id]; !ok {
						t.Fatalf("DeletePage(%d) succeeded but model says absent", id)
					} else if pins != 0 {
						t.Fatalf("DeletePage(%d) succeeded while model has %d pins", id, pins)
					}
					delete(st.resident, id)
					delete(st.frames, id)
				case errors.Is(derr, ErrPagePinned):
					if pins := st.resident[id]; pins == 0 {
						t.Fatalf("DeletePage(%d) returned ErrPagePinned with 0 model pins", id)
					}
				}

			case 6: // FlushAll
				st.reconcile(t, p)
				aerr := p.FlushAll()
				if !sentinelPoolErr(aerr) {
					t.Fatalf("FlushAll unexpected error: %v", aerr)
				}
				if aerr == nil {
					// No refusals occurred, so every dirty frame was written.
					for q, fr := range st.frames {
						if fr.IsDirty() {
							t.Fatalf("FlushAll succeeded but page %d is still dirty", q)
						}
					}
				}

			case 7: // FlushAllDurable
				st.reconcile(t, p)
				aerr := p.FlushAllDurable()
				if !sentinelPoolErr(aerr) {
					t.Fatalf("FlushAllDurable unexpected error: %v", aerr)
				}
				if errors.Is(aerr, ErrWALNotDurable) {
					t.Fatal("FlushAllDurable propagated a tripwire refusal; refusals must be skipped")
				}
				// Every frame still dirty after the sweep must be one the
				// tripwire was entitled to refuse (LSN 0 or beyond durable).
				dl := uint64(0xFFFF_FFFF)
				if p.durableLSN != nil {
					dl = p.durableLSN()
				}
				for q, fr := range st.frames {
					if fr.IsDirty() {
						if lsn := fr.LSN(); lsn != 0 && lsn <= dl {
							t.Fatalf("FlushAllDurable left page %d (lsn %d <= durable %d) dirty", q, lsn, dl)
						}
					}
				}

			case 8: // Shrink excess clean unpinned frames back toward base capacity
				reclaimed := p.Shrink()
				if reclaimed < 0 {
					t.Fatalf("Shrink returned negative count %d", reclaimed)
				}
			}

			st.check(t, p, fmt.Sprintf("after op %d (kind %d, id %d)", i/3, op, id))
		}
	})
}
