package index

import (
	"bytes"
	"fmt"

	"github.com/dgathogo/zenithdb/internal/page"
)

// VisitEntries invokes fn for every (key, RowID) pair in the index in sorted
// leaf order. The key slice passed to fn is borrowed from the underlying leaf
// page and must not be retained across calls.
func (t *Tree) VisitEntries(fn func(key []byte, rowID page.RowID) error) error {
	for i := range t.pages {
		bp := t.pages[i].bp
		count := bp.Count()
		for j := range count {
			key, rid, err := bp.GetLeaf(j)
			if err != nil {
				return fmt.Errorf("%w: leaf %d slot %d: %w", ErrCorruptedIndex, t.pages[i].id, j, err)
			}
			if err := fn(key, rid); err != nil {
				return err
			}
		}
	}
	return nil
}

// Verify checks structural invariants across every leaf, interior parent,
// upper interior level, and root of the B+Tree, returning an error wrapping
// ErrCorruptedIndex if any invariant fails.
func (t *Tree) Verify() error {
	if t == nil || len(t.pages) == 0 {
		return fmt.Errorf("%w: empty tree", ErrCorruptedIndex)
	}
	if t.pages[0].id != t.headID {
		return fmt.Errorf("%w: head leaf id %d != headID %d", ErrCorruptedIndex, t.pages[0].id, t.headID)
	}

	seen := make(map[uint32]*BTreePage, len(t.pages)+len(t.parents)+8)
	if err := t.verifyLeaves(seen); err != nil {
		return err
	}
	if err := t.verifyInteriorLevels(seen); err != nil {
		return err
	}
	for i := range t.retired {
		rp := t.retired[i]
		if rp.bp == nil || rp.bp.sp == nil {
			return fmt.Errorf("%w: nil retired page %d", ErrCorruptedIndex, rp.id)
		}
		if err := registerUniqueTreePage(seen, rp.id, rp.bp); err != nil {
			return err
		}
	}

	if len(t.pageIndex) != len(seen) {
		return fmt.Errorf("%w: pageIndex size %d != tree page count %d", ErrCorruptedIndex, len(t.pageIndex), len(seen))
	}
	for id, bp := range seen {
		if t.pageIndex[id] != bp {
			return fmt.Errorf("%w: pageIndex mismatch for page %d", ErrCorruptedIndex, id)
		}
	}
	return nil
}

func registerUniqueTreePage(seen map[uint32]*BTreePage, id uint32, bp *BTreePage) error {
	if prev, dup := seen[id]; dup {
		return fmt.Errorf("%w: duplicate page id %d (%p vs %p)", ErrCorruptedIndex, id, prev, bp)
	}
	seen[id] = bp
	return nil
}

func verifyPageSlottedAndCRC(id uint32, bp *BTreePage, isDirty bool) error {
	if bp == nil || bp.sp == nil {
		return fmt.Errorf("%w: nil page %d", ErrCorruptedIndex, id)
	}
	sp, err := page.WrapSlottedPageValue(bp.sp.Data())
	if err != nil {
		return fmt.Errorf("%w: page %d layout: %w", ErrCorruptedIndex, id, err)
	}
	if !isDirty {
		if err := sp.VerifyChecksum(); err != nil {
			return fmt.Errorf("%w: page %d checksum: %w", ErrCorruptedIndex, id, err)
		}
	}
	return nil
}

func (t *Tree) verifyLeaves(seen map[uint32]*BTreePage) error {
	var prevGlobalKey []byte
	hasPrevGlobal := false

	for i := range t.pages {
		id := t.pages[i].id
		bp := t.pages[i].bp
		_, isDirty := t.checkpointDirty[id]
		if err := verifyPageSlottedAndCRC(id, bp, isDirty); err != nil {
			return err
		}
		if !bp.IsLeaf() {
			return fmt.Errorf("%w: leaf %d has non-leaf type", ErrCorruptedIndex, id)
		}
		if err := registerUniqueTreePage(seen, id, bp); err != nil {
			return err
		}

		wantPrev := page.ID(0)
		if i > 0 {
			wantPrev = page.ID(t.pages[i-1].id)
		}
		wantNext := page.ID(0)
		if i+1 < len(t.pages) {
			wantNext = page.ID(t.pages[i+1].id)
		}
		if bp.PrevLeaf() != wantPrev {
			return fmt.Errorf("%w: leaf %d PrevLeaf = %d, want %d", ErrCorruptedIndex, id, bp.PrevLeaf(), wantPrev)
		}
		if bp.NextLeaf() != wantNext {
			return fmt.Errorf("%w: leaf %d NextLeaf = %d, want %d", ErrCorruptedIndex, id, bp.NextLeaf(), wantNext)
		}

		var prevLocal []byte
		hasLocal := false
		count := bp.Count()
		for j := range count {
			k, _, err := bp.GetLeaf(j)
			if err != nil {
				return fmt.Errorf("%w: leaf %d slot %d: %w", ErrCorruptedIndex, id, j, err)
			}
			if hasLocal && bytes.Compare(prevLocal, k) > 0 {
				return fmt.Errorf("%w: leaf %d slot %d out of order", ErrCorruptedIndex, id, j)
			}
			if !hasLocal && hasPrevGlobal && bytes.Compare(prevGlobalKey, k) > 0 {
				return fmt.Errorf("%w: leaf %d first key precedes previous leaf last key", ErrCorruptedIndex, id)
			}
			prevLocal = k
			hasLocal = true
		}
		if hasLocal {
			prevGlobalKey = prevLocal
			hasPrevGlobal = true
		}
	}
	return nil
}

func (t *Tree) verifyInteriorLevels(seen map[uint32]*BTreePage) error {
	if len(t.pages) == 1 {
		if len(t.parents) != 0 || len(t.upperLevels) != 0 || t.root != nil {
			return fmt.Errorf("%w: single-leaf tree has interior nodes", ErrCorruptedIndex)
		}
		return nil
	}
	if len(t.parents) == 0 {
		// Unsplit/vacated multi-leaf chains are invalid because splits always create parents.
		return fmt.Errorf("%w: multi-leaf tree has no parents", ErrCorruptedIndex)
	}

	covered := 0
	for pi := range t.parents {
		ip := t.parents[pi]
		_, isDirty := t.checkpointDirty[ip.id]
		if err := verifyPageSlottedAndCRC(ip.id, ip.bp, isDirty); err != nil {
			return err
		}
		if ip.bp.IsLeaf() {
			return fmt.Errorf("%w: parent %d is marked as leaf", ErrCorruptedIndex, ip.id)
		}
		if err := registerUniqueTreePage(seen, ip.id, ip.bp); err != nil {
			return err
		}
		if ip.firstLeaf != covered {
			return fmt.Errorf("%w: parent %d firstLeaf = %d, want %d", ErrCorruptedIndex, ip.id, ip.firstLeaf, covered)
		}
		if err := t.verifyLeafParentNode(ip); err != nil {
			return err
		}
		covered = ip.firstLeaf + int(ip.bp.Count()) + 1
	}

	lastNonEmpty := -1
	for i := range t.pages {
		if t.pages[i].bp.Count() > 0 {
			lastNonEmpty = i
		}
	}
	if covered < lastNonEmpty+1 || covered > len(t.pages) {
		return fmt.Errorf(
			"%w: parents cover %d leaves, want in [%d, %d]",
			ErrCorruptedIndex,
			covered,
			lastNonEmpty+1,
			len(t.pages),
		)
	}

	if len(t.parents) == 1 {
		if len(t.upperLevels) != 0 || t.root != nil {
			return fmt.Errorf("%w: single-parent tree has upper levels or root", ErrCorruptedIndex)
		}
		return nil
	}
	if t.root == nil {
		return fmt.Errorf("%w: multi-parent tree missing root", ErrCorruptedIndex)
	}

	// Build leaf-parent minimum keys for separator validation up the upper levels.
	childNodes := t.parents
	childMinKeys := make([][]byte, len(childNodes))
	childHasKey := make([]bool, len(childNodes))
	for i := range childNodes {
		start := childNodes[i].firstLeaf
		end := min(start+int(childNodes[i].bp.Count())+1, len(t.pages))
		childMinKeys[i], childHasKey[i] = firstLeafKeyInRange(t.pages[start:end])
	}

	for lvl := range t.upperLevels {
		nodes := t.upperLevels[lvl]
		if len(nodes) == 0 {
			return fmt.Errorf("%w: empty upper level %d", ErrCorruptedIndex, lvl)
		}
		nextMinKeys := make([][]byte, len(nodes))
		nextHasKey := make([]bool, len(nodes))
		if err := verifyUpperLevel(
			nodes,
			childNodes,
			childMinKeys,
			childHasKey,
			seen,
			t.checkpointDirty,
			nextMinKeys,
			nextHasKey,
		); err != nil {
			return err
		}
		childNodes = nodes
		childMinKeys = nextMinKeys
		childHasKey = nextHasKey
	}

	// Root sits atop childNodes (either upperLevels[last] or t.parents).
	if err := verifyUpperLevel(
		[]indexPage{*t.root},
		childNodes,
		childMinKeys,
		childHasKey,
		seen,
		t.checkpointDirty,
		nil,
		nil,
	); err != nil {
		return err
	}
	return nil
}

func (t *Tree) verifyLeafParentNode(ip indexPage) error {
	count := ip.bp.Count()
	if count == 0 {
		return fmt.Errorf("%w: empty parent page %d", ErrCorruptedIndex, ip.id)
	}
	var prevSep []byte
	hasPrev := false
	for j := range count {
		sep, child, err := ip.bp.GetInterior(j)
		if err != nil {
			return fmt.Errorf("%w: parent %d entry %d: %w", ErrCorruptedIndex, ip.id, j, err)
		}
		if hasPrev && bytes.Compare(prevSep, sep) > 0 {
			return fmt.Errorf("%w: parent %d separator %d out of order", ErrCorruptedIndex, ip.id, j)
		}
		prevSep = sep
		hasPrev = true

		leafIdx := ip.firstLeaf + int(j) + 1
		if leafIdx >= len(t.pages) {
			return fmt.Errorf("%w: parent %d entry %d points past leaf chain", ErrCorruptedIndex, ip.id, j)
		}
		if t.pages[leafIdx].id != uint32(child) {
			return fmt.Errorf("%w: parent %d entry %d child %d != leaf %d",
				ErrCorruptedIndex, ip.id, j, child, t.pages[leafIdx].id)
		}
		leaf := t.pages[leafIdx].bp
		if leaf.Count() > 0 {
			firstKey, _, err := leaf.GetLeaf(0)
			if err != nil {
				return fmt.Errorf("%w: leaf %d slot 0: %w", ErrCorruptedIndex, t.pages[leafIdx].id, err)
			}
			if bytes.Compare(sep, firstKey) > 0 {
				return fmt.Errorf("%w: parent %d entry %d separator exceeds leaf %d first key",
					ErrCorruptedIndex, ip.id, j, t.pages[leafIdx].id)
			}
		}
	}
	return nil
}

func verifyUpperLevel(
	nodes []indexPage,
	childNodes []indexPage,
	childMinKeys [][]byte,
	childHasKey []bool,
	seen map[uint32]*BTreePage,
	dirty map[uint32]struct{},
	outMinKeys [][]byte,
	outHasKey []bool,
) error {
	covered := 0
	for ni := range nodes {
		ip := nodes[ni]
		_, isDirty := dirty[ip.id]
		if err := verifyPageSlottedAndCRC(ip.id, ip.bp, isDirty); err != nil {
			return err
		}
		if ip.bp.IsLeaf() {
			return fmt.Errorf("%w: upper interior page %d marked as leaf", ErrCorruptedIndex, ip.id)
		}
		if err := registerUniqueTreePage(seen, ip.id, ip.bp); err != nil {
			return err
		}
		if ip.firstLeaf != covered {
			return fmt.Errorf(
				"%w: upper interior page %d offset %d != %d",
				ErrCorruptedIndex,
				ip.id,
				ip.firstLeaf,
				covered,
			)
		}
		count := ip.bp.Count()
		if count == 0 {
			return fmt.Errorf("%w: empty upper interior page %d", ErrCorruptedIndex, ip.id)
		}
		var prevSep []byte
		hasPrev := false
		for j := range count {
			sep, child, err := ip.bp.GetInterior(j)
			if err != nil {
				return fmt.Errorf("%w: upper interior %d entry %d: %w", ErrCorruptedIndex, ip.id, j, err)
			}
			childIdx := ip.firstLeaf + int(j)
			if childIdx >= len(childNodes) {
				return fmt.Errorf("%w: upper interior %d entry %d child out of range", ErrCorruptedIndex, ip.id, j)
			}
			if childNodes[childIdx].id != uint32(child) {
				return fmt.Errorf("%w: upper interior %d entry %d child %d != %d",
					ErrCorruptedIndex, ip.id, j, child, childNodes[childIdx].id)
			}
			if j == 0 {
				if len(sep) != 0 {
					return fmt.Errorf("%w: upper interior %d entry 0 separator non-empty", ErrCorruptedIndex, ip.id)
				}
			} else {
				if hasPrev && bytes.Compare(prevSep, sep) > 0 {
					return fmt.Errorf("%w: upper interior %d separator %d out of order", ErrCorruptedIndex, ip.id, j)
				}
				if childHasKey[childIdx] && bytes.Compare(sep, childMinKeys[childIdx]) > 0 {
					return fmt.Errorf("%w: upper interior %d entry %d separator exceeds child minimum key",
						ErrCorruptedIndex, ip.id, j)
				}
				prevSep = sep
				hasPrev = true
			}
			if outHasKey != nil && !outHasKey[ni] && childHasKey[childIdx] {
				outMinKeys[ni] = childMinKeys[childIdx]
				outHasKey[ni] = true
			}
		}
		covered += int(count)
	}
	if covered != len(childNodes) {
		return fmt.Errorf("%w: upper level covers %d children, want %d", ErrCorruptedIndex, covered, len(childNodes))
	}
	return nil
}

func firstLeafKeyInRange(leaves []indexPage) ([]byte, bool) {
	for i := range leaves {
		if leaves[i].bp.Count() > 0 {
			k, _, err := leaves[i].bp.GetLeaf(0)
			if err == nil {
				return k, true
			}
		}
	}
	return nil, false
}
