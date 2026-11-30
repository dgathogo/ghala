package table

import (
	"errors"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/buffer"
	"github.com/dgathogo/zenithdb/internal/page"
)

// ErrNoPageAllocator indicates a heap insert needed an overflow page but the
// table has no page allocator configured.
var ErrNoPageAllocator = errors.New("zenithdb: no page allocator configured for heap overflow")

// ErrNoPool indicates a heap operation was attempted on a table with no buffer
// pool configured.
var ErrNoPool = errors.New("zenithdb: no buffer pool configured for table heap")

// SetPool installs the buffer pool that backs this table's heap pages. Every
// table must have a pool before its heap is used.
func (t *Table) SetPool(pool *buffer.Pool) {
	t.pool = pool
}

// Pool returns the buffer pool backing this table's heap pages.
func (t *Table) Pool() *buffer.Pool {
	return t.pool
}

// HeapPageCount returns the number of pages in the heap chain.
func (t *Table) HeapPageCount() int {
	return len(t.heapPageIDs)
}

// SetHeapAllocator injects the overflow-page allocator for file-backed tables.
func (t *Table) SetHeapAllocator(alloc func() (uint32, error)) {
	t.heapAlloc = alloc
}

// ensureRoot makes the root heap page available in the pool and records it as
// the first page of the chain. An existing root page (written by DDL or a prior
// session) is loaded; a missing one is created and initialized.
func (t *Table) ensureRoot() error {
	if len(t.heapPageIDs) > 0 {
		return nil
	}
	if t.pool == nil {
		return ErrNoPool
	}
	id := page.ID(t.rootPageID)
	freeBytes := uint16(page.MaxRowSize)
	if f, err := t.pool.FetchPage(id); err == nil {
		if sp, werr := page.WrapSlottedPage(f.Data()); werr == nil {
			freeBytes = sp.TotalFreeSpace()
		}
	} else {
		f, nerr := t.pool.NewPageWithID(id)
		if nerr != nil {
			return nerr
		}
		sp, ierr := page.InitSlottedPage(f.Data(), page.PageTypeHeap)
		if ierr != nil {
			_ = t.pool.UnpinPage(id, false)
			return ierr
		}
		freeBytes = sp.TotalFreeSpace()
	}
	t.heapPageIDs = []page.ID{id}
	t.heapFreeBytes = []uint16{freeBytes}
	return t.pool.UnpinPage(id, true)
}

func (t *Table) recordPageFreeSpace(pid page.ID, freeBytes uint16, rewind bool) {
	if len(t.heapFreeBytes) < len(t.heapPageIDs) {
		grown := make([]uint16, len(t.heapPageIDs))
		copy(grown, t.heapFreeBytes)
		for i := len(t.heapFreeBytes); i < len(grown); i++ {
			grown[i] = uint16(page.MaxRowSize)
		}
		t.heapFreeBytes = grown
	}
	for i, hid := range t.heapPageIDs {
		if hid == pid {
			prev := t.heapFreeBytes[i]
			t.heapFreeBytes[i] = freeBytes
			if rewind && freeBytes > prev && i < t.insertPageIdx {
				t.insertPageIdx = i
			}
			return
		}
	}
}

func (t *Table) findCandidateHeapPage(fromIdx int, need uint16) int {
	for i := fromIdx; i < len(t.heapPageIDs); i++ {
		if i >= len(t.heapFreeBytes) || t.heapFreeBytes[i] >= need {
			return i
		}
	}
	return len(t.heapPageIDs)
}

// AppendPayloads appends serialized payloads to the heap chain, overflow-
// allocating a new page through the chain's allocator when the last page is
// full. It returns the physical RowID of each appended payload (for index
// maintenance) and the IDs of touched pages (for WAL framing). A page whose
// next-page pointer was rewired to reach a fresh overflow page counts as
// touched: its image changed even though no payload landed on it, and a missing
// frame would make replay restore a chain truncated before the overflow.
func (t *Table) AppendPayloads(payloads [][]byte) ([]page.RowID, []page.ID, error) {
	t.rowCountValid.Store(false)
	if t.pool == nil {
		return nil, nil, ErrNoPool
	}
	if err := t.ensureRoot(); err != nil {
		return nil, nil, err
	}

	rowIDs := make([]page.RowID, 0, len(payloads))
	touched := make([]page.ID, 0, len(payloads))
	seen := make(map[page.ID]bool, len(payloads))
	mark := func(id page.ID) {
		if !seen[id] {
			seen[id] = true
			touched = append(touched, id)
		}
	}

	idx := min(max(t.insertPageIdx, 0), len(t.heapPageIDs)-1)
	curID := t.heapPageIDs[idx]
	f, err := t.pool.FetchPage(curID)
	if err != nil {
		return nil, touched, err
	}
	for _, payload := range payloads {
		// A payload too large for a slot is split into an overflow chain; the
		// chain's pages are framed alongside the heap pages that reference them.
		slotPayload, overflowPages, serr := t.storePayload(payload)
		if serr != nil {
			_ = t.pool.UnpinPage(curID, seen[curID])
			return nil, touched, serr
		}
		for _, oid := range overflowPages {
			mark(oid)
		}
		var slot uint16
		for {
			sp, err := page.WrapSlottedPage(f.Data())
			if err != nil {
				_ = t.pool.UnpinPage(curID, seen[curID])
				return nil, touched, err
			}
			slot, err = sp.Insert(slotPayload)
			if err == nil {
				t.recordPageFreeSpace(curID, sp.TotalFreeSpace(), false)
				break
			}
			if !errors.Is(err, page.ErrPageFull) {
				_ = t.pool.UnpinPage(curID, seen[curID])
				return nil, touched, err
			}
			t.recordPageFreeSpace(curID, sp.TotalFreeSpace(), false)
			nextIdx := t.findCandidateHeapPage(idx+1, uint16(len(slotPayload)))
			if nextIdx < len(t.heapPageIDs) {
				if uerr := t.pool.UnpinPage(curID, seen[curID]); uerr != nil {
					return nil, touched, uerr
				}
				idx = nextIdx
				curID = t.heapPageIDs[idx]
				nf, ferr := t.pool.FetchPage(curID)
				if ferr != nil {
					return nil, touched, ferr
				}
				f = nf
				continue
			}
			if t.heapAlloc == nil {
				_ = t.pool.UnpinPage(curID, seen[curID])
				return nil, touched, ErrNoPageAllocator
			}
			newID, aerr := t.heapAlloc()
			if aerr != nil {
				_ = t.pool.UnpinPage(curID, seen[curID])
				return nil, touched, fmt.Errorf("allocate heap page: %w", aerr)
			}
			nf, nerr := t.pool.NewPageWithID(page.ID(newID))
			if nerr != nil {
				_ = t.pool.UnpinPage(curID, seen[curID])
				return nil, touched, nerr
			}
			newSP, ierr := page.InitSlottedPage(nf.Data(), page.PageTypeHeap)
			if ierr != nil {
				_ = t.pool.UnpinPage(page.ID(newID), false)
				_ = t.pool.UnpinPage(curID, seen[curID])
				return nil, touched, ierr
			}
			sp.SetNextPageID(page.ID(newID))
			mark(curID)
			if uerr := t.pool.UnpinPage(curID, true); uerr != nil {
				return nil, touched, uerr
			}
			t.heapPageIDs = append(t.heapPageIDs, page.ID(newID))
			t.heapFreeBytes = append(t.heapFreeBytes, newSP.TotalFreeSpace())
			idx = len(t.heapPageIDs) - 1
			curID = page.ID(newID)
			f = nf
		}
		rowIDs = append(rowIDs, page.NewRowID(curID, slot))
		mark(curID)
	}
	t.insertPageIdx = idx
	if err := t.pool.UnpinPage(curID, true); err != nil {
		return nil, touched, err
	}
	return rowIDs, touched, nil
}

// ReadSlot returns a copy of the payload stored at the given RowID.
func (t *Table) ReadSlot(id page.RowID) ([]byte, error) {
	if t.pool == nil {
		return nil, ErrNoPool
	}
	f, err := t.pool.FetchPage(id.PageID())
	if err != nil {
		return nil, err
	}
	defer func() { _ = t.pool.UnpinPage(id.PageID(), false) }()

	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		return nil, err
	}
	payload, err := sp.Get(id.SlotIndex())
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(payload))
	copy(out, payload)
	return out, nil
}

// UpdateSlot replaces the payload stored at the given RowID. The slot index is
// preserved, so the RowID remains valid.
func (t *Table) UpdateSlot(id page.RowID, payload []byte) error {
	if t.pool == nil {
		return ErrNoPool
	}
	f, err := t.pool.FetchPage(id.PageID())
	if err != nil {
		return err
	}
	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		_ = t.pool.UnpinPage(id.PageID(), false)
		return err
	}
	if err := sp.Update(id.SlotIndex(), payload); err != nil {
		_ = t.pool.UnpinPage(id.PageID(), false)
		return err
	}
	t.recordPageFreeSpace(id.PageID(), sp.TotalFreeSpace(), true)
	return t.pool.UnpinPage(id.PageID(), true)
}

// RestoreSlot writes a prior payload back into the slot at the given RowID,
// reviving a slot marked dead by a delete. It is used by transaction undo.
func (t *Table) RestoreSlot(id page.RowID, payload []byte) error {
	t.rowCountValid.Store(false)
	if t.pool == nil {
		return ErrNoPool
	}
	f, err := t.pool.FetchPage(id.PageID())
	if err != nil {
		return err
	}
	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		_ = t.pool.UnpinPage(id.PageID(), false)
		return err
	}
	if id.SlotIndex() >= sp.SlotCount() {
		neededDirEnd := page.SlottedHeaderSize + int(id.SlotIndex()+1)*page.SlotSize
		if neededDirEnd > int(sp.FreeSpacePointer()) {
			if cerr := sp.Compact(); cerr != nil {
				_ = t.pool.UnpinPage(id.PageID(), false)
				return cerr
			}
			if neededDirEnd > int(sp.FreeSpacePointer()) {
				_ = t.pool.UnpinPage(id.PageID(), false)
				return page.ErrPageFull
			}
		}
		prev := sp.SlotCount()
		sp.SetSlotCount(id.SlotIndex() + 1)
		for s := prev; s <= id.SlotIndex(); s++ {
			sp.SetSlotAt(s, page.Slot{})
		}
	}
	if err := sp.SetSlotPayload(id.SlotIndex(), payload); err != nil {
		_ = t.pool.UnpinPage(id.PageID(), false)
		return err
	}
	t.recordPageFreeSpace(id.PageID(), sp.TotalFreeSpace(), false)
	return t.pool.UnpinPage(id.PageID(), true)
}

// DeleteSlot marks the slot at the given RowID dead. The slot index is
// preserved, so the RowID is not reused.
func (t *Table) DeleteSlot(id page.RowID) error {
	t.rowCountValid.Store(false)
	if t.pool == nil {
		return ErrNoPool
	}
	f, err := t.pool.FetchPage(id.PageID())
	if err != nil {
		return err
	}
	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		_ = t.pool.UnpinPage(id.PageID(), false)
		return err
	}
	if err := sp.Delete(id.SlotIndex()); err != nil {
		_ = t.pool.UnpinPage(id.PageID(), false)
		return err
	}
	t.recordPageFreeSpace(id.PageID(), sp.TotalFreeSpace(), true)
	return t.pool.UnpinPage(id.PageID(), true)
}

// ResetHeap clears the root page and truncates the chain to a single page. It
// is exposed so benchmarks and tests can return the chain to a steady state;
// production code appends through AppendPayloads.
func (t *Table) ResetHeap() error {
	t.rowCountValid.Store(false)
	t.insertPageIdx = 0
	if len(t.heapPageIDs) == 0 {
		return nil
	}
	if t.pool == nil {
		return ErrNoPool
	}
	rootID := t.heapPageIDs[0]
	f, err := t.pool.FetchPage(rootID)
	if err != nil {
		return err
	}
	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		_ = t.pool.UnpinPage(rootID, false)
		return err
	}
	if err := sp.Clear(); err != nil {
		_ = t.pool.UnpinPage(rootID, false)
		return err
	}
	sp.SetNextPageID(0)
	free := sp.TotalFreeSpace()
	if err := t.pool.UnpinPage(rootID, true); err != nil {
		return err
	}
	t.heapPageIDs = t.heapPageIDs[:1]
	t.heapFreeBytes = []uint16{free}
	return nil
}

// SetPageLSN stamps the log sequence number of the last change to a heap page
// into the page header and onto the cached frame. The checkpointer uses the
// header LSN as a replay barrier, and the pool's flush gate compares the frame
// LSN against the durable WAL LSN, so every WAL-framed page must carry the LSN
// of its frame in both places.
func (t *Table) SetPageLSN(id page.ID, lsn uint64) error {
	if t.pool == nil {
		return ErrNoPool
	}
	t.WriteLock()
	defer t.WriteUnlock()
	f, err := t.pool.FetchPage(id)
	if err != nil {
		return err
	}
	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		_ = t.pool.UnpinPage(id, false)
		return err
	}
	sp.SetPageLSN(lsn)
	f.SetLSN(lsn)
	return t.pool.UnpinPage(id, true)
}

// CopyPageImage copies the page's bytes into dst (len >= page.PageSize) under
// the table read lock without allocating a page buffer.
func (t *Table) CopyPageImage(id page.ID, dst []byte) error {
	if t.pool == nil {
		return ErrNoPool
	}
	if len(dst) < page.PageSize {
		return fmt.Errorf("page image buffer too small: %d < %d", len(dst), page.PageSize)
	}
	t.ReadLock()
	f, err := t.pool.FetchPage(id)
	if err != nil {
		t.ReadUnlock()
		return err
	}
	copy(dst[:page.PageSize], f.Data())
	unpinErr := t.pool.UnpinPage(id, false)
	t.ReadUnlock()
	if unpinErr != nil {
		return unpinErr
	}
	if sp, wrapErr := page.WrapSlottedPageValue(dst[:page.PageSize]); wrapErr == nil {
		sp.StampChecksum()
	}
	return nil
}

// PageImage returns a copy of the page's bytes, fetching it from the pool. The
// table read lock is held for the copy so a concurrent writer cannot mutate the
// page mid-image. It is used by the checkpointer and by tests to inspect a page
// without holding a pin.
func (t *Table) PageImage(id page.ID) ([]byte, error) {
	out := make([]byte, page.PageSize)
	if err := t.CopyPageImage(id, out); err != nil {
		return nil, err
	}
	return out, nil
}

// RestoreChain walks a heap page chain from the given root, installing the
// discovered page IDs as this table's chain and validating every slot. A
// corrupt slot is marked dead and counted in the returned corrupt count so one
// bad row cannot keep the database from opening; a chain read or parse failure
// is fatal because continuing would present a truncated table. Startup
// recovery calls this instead of wrapping slotted pages itself.
func (t *Table) RestoreChain(rootID uint32) ([]page.ID, int, error) {
	t.rowCountValid.Store(false)
	if t.pool == nil {
		return nil, 0, ErrNoPool
	}
	var ids []page.ID
	var freeBytes []uint16
	corrupt := 0
	visited := make(map[page.ID]bool)
	id := page.ID(rootID)
	for id != 0 && !visited[id] {
		visited[id] = true
		f, err := t.pool.FetchPage(id)
		if err != nil {
			return nil, corrupt, fmt.Errorf("read heap page %d: %w", id, err)
		}
		sp, err := page.WrapSlottedPage(f.Data())
		if err != nil {
			_ = t.pool.UnpinPage(id, false)
			return nil, corrupt, fmt.Errorf("parse heap page %d: %w", id, err)
		}
		ids = append(ids, id)

		dirty := false
		for s := range sp.SlotCount() {
			payload, gerr := sp.Get(s)
			if gerr != nil {
				continue
			}
			if _, derr := t.DecodePayload(payload); derr != nil {
				// One corrupt slot must not prevent the database from opening,
				// but the skip is counted so corruption is observable rather
				// than silent.
				corrupt++
				if delErr := sp.Delete(s); delErr == nil {
					dirty = true
				}
			}
		}
		free := sp.TotalFreeSpace()
		next := sp.NextPageID()
		if err := t.pool.UnpinPage(id, dirty); err != nil {
			return nil, corrupt, err
		}
		freeBytes = append(freeBytes, free)
		id = next
	}
	t.heapPageIDs = ids
	t.heapFreeBytes = freeBytes
	t.insertPageIdx = 0
	t.rebuildOverflowPageIDs()
	return ids, corrupt, nil
}
