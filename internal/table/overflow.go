package table

import (
	"encoding/binary"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/page"
)

// Overflow storage for large rows. A row payload that does not fit in a heap
// slot is split across a chain of PageTypeOverflow pages; the heap slot then
// holds a v4 header pointing at the chain. The encoding package stays I/O-free:
// it produces the full row bytes, and the table layer splits and reassembles
// them here.
const (
	// rowFormatV4Tag marks a heap slot payload that points at an overflow chain
	// instead of holding the row inline.
	rowFormatV4Tag byte = 0x04

	// overflowHeaderSize is the v4 slot header: tag(1) + total length(4) +
	// first overflow page ID(4).
	overflowHeaderSize = 9
)

// storePayload returns the bytes to store in a heap slot for a full row payload.
// A payload that fits in a slot is returned unchanged; a larger one is split
// into an overflow chain and replaced by a v4 header. The returned page IDs are
// the overflow pages the caller must frame for WAL replay.
func (t *Table) storePayload(payload []byte) ([]byte, []page.ID, error) {
	if len(payload) <= page.MaxRowSize {
		return payload, nil, nil
	}
	return t.writeOverflow(payload)
}

// writeOverflow writes payload across a chain of overflow pages and returns the
// v4 slot header plus the page IDs it allocated.
func (t *Table) writeOverflow(payload []byte) ([]byte, []page.ID, error) {
	if t.heapAlloc == nil {
		return nil, nil, ErrNoPageAllocator
	}
	var ids []page.ID
	var first, prev page.ID
	for off := 0; off < len(payload); {
		// A slot rejects a payload above MaxRowSize, so that is the chunk cap.
		end := min(off+page.MaxRowSize, len(payload))
		chunk := payload[off:end]

		rawID, err := t.heapAlloc()
		if err != nil {
			return nil, ids, fmt.Errorf("allocate overflow page: %w", err)
		}
		id := page.ID(rawID)
		f, err := t.pool.NewPageWithID(id)
		if err != nil {
			return nil, ids, err
		}
		sp, err := page.InitSlottedPage(f.Data(), page.PageTypeOverflow)
		if err != nil {
			_ = t.pool.UnpinPage(id, false)
			return nil, ids, err
		}
		if _, err := sp.Insert(chunk); err != nil {
			_ = t.pool.UnpinPage(id, false)
			return nil, ids, err
		}
		if first == 0 {
			first = id
		}
		if prev != 0 {
			if err := t.linkOverflow(prev, id); err != nil {
				_ = t.pool.UnpinPage(id, false)
				return nil, ids, err
			}
		}
		if err := t.pool.UnpinPage(id, true); err != nil {
			return nil, ids, err
		}
		ids = append(ids, id)
		t.overflowPageIDs = append(t.overflowPageIDs, id)
		prev = id
		off = end
	}

	header := make([]byte, overflowHeaderSize)
	header[0] = rowFormatV4Tag
	binary.LittleEndian.PutUint32(header[1:5], uint32(len(payload)))
	binary.LittleEndian.PutUint32(header[5:9], uint32(first))
	return header, ids, nil
}

// linkOverflow sets prev's next-page pointer to next.
func (t *Table) linkOverflow(prev, next page.ID) error {
	f, err := t.pool.FetchPage(prev)
	if err != nil {
		return err
	}
	sp, err := page.WrapSlottedPage(f.Data())
	if err != nil {
		_ = t.pool.UnpinPage(prev, false)
		return err
	}
	sp.SetNextPageID(next)
	return t.pool.UnpinPage(prev, true)
}

// loadPayload reassembles a full row payload from a heap slot payload, following
// an overflow chain when the slot holds a v4 header. A corrupt or truncated
// chain is rejected with encoding.ErrCorruptedRow rather than panicking.
func (t *Table) loadPayload(slotPayload []byte) ([]byte, error) {
	full, _, err := t.loadPayloadInto(nil, slotPayload)
	return full, err
}

// loadPayloadInto is loadPayload reusing dst across overflow decodes so a scan
// over many large rows allocates the reassembly buffer once. When slotPayload is
// inline, it returns (slotPayload, dst, nil) without touching dst.
func (t *Table) loadPayloadInto(dst, slotPayload []byte) ([]byte, []byte, error) {
	if len(slotPayload) == 0 || slotPayload[0] != rowFormatV4Tag {
		return slotPayload, dst, nil
	}
	if len(slotPayload) < overflowHeaderSize {
		return nil, dst, encoding.ErrCorruptedRow
	}
	total := int(binary.LittleEndian.Uint32(slotPayload[1:5]))
	first := page.ID(binary.LittleEndian.Uint32(slotPayload[5:9]))
	var out []byte
	if cap(dst) >= total {
		out = dst[:0]
	} else {
		out = make([]byte, 0, total)
	}
	cur := first
	var seenArr [8]page.ID
	seenCount := 0
	var seenMap map[page.ID]struct{}
	for cur != 0 {
		if seenMap != nil {
			if _, dup := seenMap[cur]; dup {
				return nil, out, encoding.ErrCorruptedRow
			}
			seenMap[cur] = struct{}{}
		} else {
			for i := range seenCount {
				if seenArr[i] == cur {
					return nil, out, encoding.ErrCorruptedRow
				}
			}
			if seenCount < len(seenArr) {
				seenArr[seenCount] = cur
				seenCount++
			} else {
				seenMap = make(map[page.ID]struct{}, 16)
				for _, prevID := range seenArr {
					seenMap[prevID] = struct{}{}
				}
				seenMap[cur] = struct{}{}
			}
		}
		f, err := t.pool.FetchPageWithReadAhead(cur, 16)
		if err != nil {
			return nil, out, err
		}
		sp, err := page.WrapSlottedPageValue(f.Data())
		if err != nil {
			_ = t.pool.UnpinPage(cur, false)
			return nil, out, err
		}
		chunk, err := sp.Get(0)
		if err != nil {
			_ = t.pool.UnpinPage(cur, false)
			return nil, out, err
		}
		out = append(out, chunk...)
		next := sp.NextPageID()
		_ = t.pool.UnpinPage(cur, false)
		if len(out) > total {
			return nil, out, encoding.ErrCorruptedRow
		}
		cur = next
	}
	if len(out) != total {
		return nil, out, encoding.ErrCorruptedRow
	}
	return out, out, nil
}

// OverflowPageIDs returns a copy of the table's overflow page IDs.
func (t *Table) OverflowPageIDs() []page.ID {
	t.ReadLock()
	defer t.ReadUnlock()
	return append([]page.ID(nil), t.overflowPageIDs...)
}

// overflowChainIDs walks an overflow v4 slot header and returns the page IDs in
// its chain. Non-overflow or malformed headers return nil.
func (t *Table) overflowChainIDs(slotPayload []byte) []uint32 {
	if len(slotPayload) < overflowHeaderSize || slotPayload[0] != rowFormatV4Tag || t.pool == nil {
		return nil
	}
	cur := page.ID(binary.LittleEndian.Uint32(slotPayload[5:9]))
	if cur == 0 {
		return nil
	}
	var ids []uint32
	var seen map[page.ID]struct{}
	for cur != 0 {
		if len(ids) > 0 {
			if seen == nil {
				seen = make(map[page.ID]struct{}, 8)
				for _, prev := range ids {
					seen[page.ID(prev)] = struct{}{}
				}
			}
			if _, dup := seen[cur]; dup {
				break
			}
			seen[cur] = struct{}{}
		}
		ids = append(ids, uint32(cur))
		f, err := t.pool.FetchPage(cur)
		if err != nil {
			break
		}
		sp, err := page.WrapSlottedPageValue(f.Data())
		if err != nil {
			_ = t.pool.UnpinPage(cur, false)
			break
		}
		next := sp.NextPageID()
		_ = t.pool.UnpinPage(cur, false)
		cur = next
	}
	return ids
}

// RemoveOverflowPageIDs forgets superseded overflow page IDs once their
// deleting or updating transaction commits cleanly and hands them to the orphan
// registry for checkpoint reclamation.
func (t *Table) RemoveOverflowPageIDs(ids []uint32) {
	if t == nil || len(ids) == 0 {
		return
	}
	drop := make(map[page.ID]struct{}, len(ids))
	for _, id := range ids {
		drop[page.ID(id)] = struct{}{}
	}
	t.WriteLock()
	defer t.WriteUnlock()
	kept := t.overflowPageIDs[:0]
	for _, pid := range t.overflowPageIDs {
		if _, rm := drop[pid]; !rm {
			kept = append(kept, pid)
		}
	}
	t.overflowPageIDs = kept
}

// rebuildOverflowPageIDs walks the heap chain and records every overflow page
// reachable from a v4 slot header. RestoreChain calls it after installing the
// chain, so a reopened table knows its overflow pages for the orphan sweep and
// the checkpointer.
func (t *Table) rebuildOverflowPageIDs() {
	t.overflowPageIDs = t.overflowPageIDs[:0]
	seen := make(map[page.ID]struct{})
	for _, id := range t.heapPageIDs {
		f, err := t.pool.FetchPage(id)
		if err != nil {
			continue
		}
		sp, err := page.WrapSlottedPage(f.Data())
		if err != nil {
			_ = t.pool.UnpinPage(id, false)
			continue
		}
		count := sp.SlotCount()
		for slot := range count {
			payload, err := sp.Get(slot)
			if err != nil || len(payload) < overflowHeaderSize || payload[0] != rowFormatV4Tag {
				continue
			}
			cur := page.ID(binary.LittleEndian.Uint32(payload[5:9]))
			for cur != 0 {
				if _, dup := seen[cur]; dup {
					break
				}
				seen[cur] = struct{}{}
				t.overflowPageIDs = append(t.overflowPageIDs, cur)
				nf, nerr := t.pool.FetchPage(cur)
				if nerr != nil {
					break
				}
				nsp, nerr := page.WrapSlottedPage(nf.Data())
				if nerr != nil {
					_ = t.pool.UnpinPage(cur, false)
					break
				}
				next := nsp.NextPageID()
				_ = t.pool.UnpinPage(cur, false)
				cur = next
			}
		}
		_ = t.pool.UnpinPage(id, false)
	}
}
