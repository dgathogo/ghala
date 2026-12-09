package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// VerifyOptions configures structural B+Tree verification.
type VerifyOptions struct {
	// SkipOverflow disables verification of KindOverflow TOAST chains when true.
	SkipOverflow bool
	// MaxValueBytes caps verified TOAST payload lengths; zero uses record.DefaultMaxValueBytes.
	MaxValueBytes uint32
	// ExpectedKind, when non-zero, requires root to belong to the matching Table or Index kind family.
	ExpectedKind page.Kind
	// CheckUniqueKeys, when true on an Index tree, verifies non-NULL keys are unique.
	CheckUniqueKeys bool
}

// VerifyStats summarizes the structure of a verified B+Tree.
type VerifyStats struct {
	Kind          page.Kind
	Depth         int
	LeafPages     int
	InteriorPages int
	OverflowPages int
	Entries       int64
	UniqueKeys    int64
}

// Verify structurally validates the B+Tree rooted at root and returns all visited page IDs
// (interior, leaf, and overflow pages when !opts.SkipOverflow).
func Verify(
	ctx context.Context,
	r pager.PageReader,
	root page.ID,
	opts VerifyOptions,
) ([]page.ID, VerifyStats, error) {
	payloadLen, err := validateRootReader(ctx, r, root)
	if err != nil {
		return nil, VerifyStats{}, err
	}
	maxValBytes, err := resolveMaxValueBytes(opts.MaxValueBytes)
	if err != nil {
		return nil, VerifyStats{}, err
	}

	vRoot, err := r.ReadPage(ctx, root)
	if err != nil {
		return nil, VerifyStats{}, wrapPageErr(err)
	}
	rootKind := vRoot.Kind()
	vRoot.Release()

	var isIndex bool
	switch rootKind {
	case page.KindTableLeaf, page.KindTableInterior:
		isIndex = false
	case page.KindIndexLeaf, page.KindIndexInterior:
		isIndex = true
	default:
		return nil, VerifyStats{}, ErrCorruptTree
	}

	if opts.ExpectedKind != 0 {
		switch opts.ExpectedKind {
		case page.KindTableLeaf, page.KindTableInterior:
			if isIndex {
				return nil, VerifyStats{}, ErrCorruptTree
			}
		case page.KindIndexLeaf, page.KindIndexInterior:
			if !isIndex {
				return nil, VerifyStats{}, ErrCorruptTree
			}
		default:
			return nil, VerifyStats{}, ErrInvalidArgument
		}
	}

	vs := &verifyState{
		ctx:         ctx,
		r:           r,
		root:        root,
		payloadLen:  payloadLen,
		totalPages:  r.TotalPages(),
		maxValBytes: maxValBytes,
		opts:        opts,
		isIndex:     isIndex,
		visitedSet:  make(map[page.ID]struct{}, 32),
		stats:       VerifyStats{Kind: rootKind},
	}

	if isIndex {
		err = vs.walkIndex(root, 1, false, indexSep{}, false, indexSep{})
	} else {
		err = vs.walkTable(root, 1, false, 0, false, 0)
	}
	if err != nil {
		return nil, VerifyStats{}, err
	}
	if !vs.hasPrevLeaf || vs.prevLeafNext != 0 {
		return nil, VerifyStats{}, ErrCorruptTree
	}
	vs.stats.Depth = vs.leafDepth
	return vs.visited, vs.stats, nil
}

type verifyState struct {
	ctx         context.Context
	r           pager.PageReader
	root        page.ID
	payloadLen  int
	totalPages  uint32
	maxValBytes uint32
	opts        VerifyOptions
	isIndex     bool

	visitedSet map[page.ID]struct{}
	visited    []page.ID
	stats      VerifyStats

	leafDepth    int
	hasPrevLeaf  bool
	prevLeafID   page.ID
	prevLeafNext page.ID

	hasPrevTableKey bool
	prevTableLast   int64

	hasPrevIdxEntry bool
	prevIdxLast     indexSep
	hasLastKey      bool
	lastKey         []byte
	hasLastNonNull  bool
	lastNonNullKey  []byte
}

func (vs *verifyState) markVisited(id page.ID) error {
	if _, seen := vs.visitedSet[id]; seen {
		return ErrCorruptTree
	}
	vs.visitedSet[id] = struct{}{}
	vs.visited = append(vs.visited, id)
	return nil
}

func (vs *verifyState) verifyToasts(ptrs []record.ToastPointer) error {
	for _, ptr := range ptrs {
		ovfIDs, err := record.VerifyToast(vs.ctx, vs.r, ptr, vs.maxValBytes)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("%w: %w", ErrCorruptTree, err)
		}
		for _, oid := range ovfIDs {
			if err := vs.markVisited(oid); err != nil {
				return err
			}
			vs.stats.OverflowPages++
		}
	}
	return nil
}

func (vs *verifyState) checkLeafLinkAndDepth(nodeID page.ID, depth int, hdr slottedHeader) error {
	if vs.leafDepth == 0 {
		vs.leafDepth = depth
	} else if depth != vs.leafDepth {
		return ErrCorruptTree
	}
	if nodeID != vs.root && hdr.cellCount == 0 {
		return ErrCorruptTree
	}
	if !vs.hasPrevLeaf {
		if hdr.auxID1 != 0 {
			return ErrCorruptTree
		}
	} else if hdr.auxID1 != vs.prevLeafID || vs.prevLeafNext != nodeID {
		return ErrCorruptTree
	}
	vs.hasPrevLeaf = true
	vs.prevLeafID = nodeID
	vs.prevLeafNext = hdr.auxID2
	return nil
}

func (vs *verifyState) walkTable(
	nodeID page.ID,
	depth int,
	hasMin bool,
	minBound int64,
	hasMax bool,
	maxBound int64,
) error {
	if err := vs.ctx.Err(); err != nil {
		return err
	}
	if depth > MaxTreeDepth {
		return ErrDepthExceeded
	}
	if err := vs.markVisited(nodeID); err != nil {
		return err
	}

	v, err := vs.r.ReadPage(vs.ctx, nodeID)
	if err != nil {
		return wrapPageErr(err)
	}
	kind := v.Kind()
	if kind != page.KindTableLeaf && kind != page.KindTableInterior {
		v.Release()
		return ErrCorruptTree
	}
	hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), vs.payloadLen, nodeID, vs.totalPages)
	if err != nil {
		v.Release()
		return err
	}

	if kind == page.KindTableLeaf {
		pl := v.Payload()
		if _, err := validateLeafFull(pl, hdr); err != nil {
			v.Release()
			return err
		}
		if err := vs.checkLeafLinkAndDepth(nodeID, depth, hdr); err != nil {
			v.Release()
			return err
		}
		n := int(hdr.cellCount)
		var toasts []record.ToastPointer
		if n > 0 {
			firstKey, _, _, _, err := readLeafCellAt(pl, hdr, 0)
			if err != nil {
				v.Release()
				return err
			}
			lastKey, _, _, _, err := readLeafCellAt(pl, hdr, n-1)
			if err != nil {
				v.Release()
				return err
			}
			if (hasMin && firstKey < minBound) || (hasMax && lastKey >= maxBound) {
				v.Release()
				return ErrCorruptTree
			}
			if vs.hasPrevTableKey && firstKey <= vs.prevTableLast {
				v.Release()
				return ErrCorruptTree
			}
			vs.prevTableLast = lastKey
			vs.hasPrevTableKey = true
			vs.stats.Entries += int64(n)
			vs.stats.UniqueKeys += int64(n)

			if !vs.opts.SkipOverflow {
				for i := range n {
					_, flags, data, _, err := readLeafCellAt(pl, hdr, i)
					if err != nil {
						v.Release()
						return err
					}
					if flags == cellFlagOverflow {
						ptr, err := record.DecodeToastPointer(data)
						if err != nil {
							v.Release()
							return ErrCorruptTree
						}
						toasts = append(toasts, ptr)
					}
				}
			}
		}
		v.Release()
		vs.stats.LeafPages++
		return vs.verifyToasts(toasts)
	}

	if depth >= MaxTreeDepth {
		v.Release()
		return ErrDepthExceeded
	}
	pl := v.Payload()
	if err := validateInteriorFull(pl, hdr, nodeID, vs.root, vs.totalPages); err != nil {
		v.Release()
		return err
	}
	if hdr.cellCount == 0 {
		v.Release()
		return ErrCorruptTree
	}

	n := int(hdr.cellCount)
	seps := make([]int64, n)
	children := make([]page.ID, n+1)
	for i := range n {
		cid, sk, err := readInteriorCellAt(pl, hdr, i, nodeID, vs.root, vs.totalPages)
		if err != nil {
			v.Release()
			return err
		}
		children[i] = cid
		seps[i] = sk
	}
	children[n] = hdr.auxID1
	v.Release()

	if (hasMin && seps[0] <= minBound) || (hasMax && seps[n-1] >= maxBound) {
		return ErrCorruptTree
	}
	vs.stats.InteriorPages++

	for i := range n + 1 {
		cHasMin, cMin := hasMin, minBound
		if i > 0 {
			cHasMin = true
			cMin = seps[i-1]
		}
		cHasMax, cMax := hasMax, maxBound
		if i < n {
			cHasMax = true
			cMax = seps[i]
		}
		if err := vs.walkTable(children[i], depth+1, cHasMin, cMin, cHasMax, cMax); err != nil {
			return err
		}
	}
	return nil
}

func (vs *verifyState) walkIndex(
	nodeID page.ID,
	depth int,
	hasMin bool,
	minBound indexSep,
	hasMax bool,
	maxBound indexSep,
) error {
	if err := vs.ctx.Err(); err != nil {
		return err
	}
	if depth > MaxTreeDepth {
		return ErrDepthExceeded
	}
	if err := vs.markVisited(nodeID); err != nil {
		return err
	}

	v, err := vs.r.ReadPage(vs.ctx, nodeID)
	if err != nil {
		return wrapPageErr(err)
	}
	kind := v.Kind()
	if kind != page.KindIndexLeaf && kind != page.KindIndexInterior {
		v.Release()
		return ErrCorruptTree
	}
	hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), vs.payloadLen, nodeID, vs.totalPages)
	if err != nil {
		v.Release()
		return err
	}

	if kind == page.KindIndexLeaf {
		pl := v.Payload()
		if _, err := validateIndexLeafFull(pl, hdr); err != nil {
			v.Release()
			return err
		}
		if err := vs.checkLeafLinkAndDepth(nodeID, depth, hdr); err != nil {
			v.Release()
			return err
		}
		n := int(hdr.cellCount)
		var toasts []record.ToastPointer
		if n > 0 {
			fk, frk, _, _, _, err := readIndexLeafCellAt(pl, hdr, 0)
			if err != nil {
				v.Release()
				return err
			}
			lk, lrk, _, _, _, err := readIndexLeafCellAt(pl, hdr, n-1)
			if err != nil {
				v.Release()
				return err
			}
			if (hasMin && compareIndexEntry(fk, frk, minBound.key, minBound.rowKey) < 0) ||
				(hasMax && compareIndexEntry(lk, lrk, maxBound.key, maxBound.rowKey) >= 0) {
				v.Release()
				return ErrCorruptTree
			}
			if vs.hasPrevIdxEntry && compareIndexEntry(fk, frk, vs.prevIdxLast.key, vs.prevIdxLast.rowKey) <= 0 {
				v.Release()
				return ErrCorruptTree
			}
			vs.prevIdxLast = indexSep{key: slices.Clone(lk), rowKey: lrk}
			vs.hasPrevIdxEntry = true
			vs.stats.Entries += int64(n)

			for i := range n {
				k, _, flags, inc, _, err := readIndexLeafCellAt(pl, hdr, i)
				if err != nil {
					v.Release()
					return err
				}
				if !vs.hasLastKey || !bytes.Equal(vs.lastKey, k) {
					vs.stats.UniqueKeys++
					vs.lastKey = append(vs.lastKey[:0], k...)
					vs.hasLastKey = true
				}
				if vs.opts.CheckUniqueKeys && flags&indexFlagHasNull == 0 {
					if vs.hasLastNonNull && bytes.Equal(vs.lastNonNullKey, k) {
						v.Release()
						return ErrCorruptTree
					}
					vs.lastNonNullKey = append(vs.lastNonNullKey[:0], k...)
					vs.hasLastNonNull = true
				}
				if !vs.opts.SkipOverflow && flags&indexFlagOverflow != 0 {
					ptr, err := record.DecodeToastPointer(inc)
					if err != nil {
						v.Release()
						return ErrCorruptTree
					}
					toasts = append(toasts, ptr)
				}
			}
		}
		v.Release()
		vs.stats.LeafPages++
		return vs.verifyToasts(toasts)
	}

	if depth >= MaxTreeDepth {
		v.Release()
		return ErrDepthExceeded
	}
	pl := v.Payload()
	if _, err := validateIndexInteriorFull(pl, hdr, nodeID, vs.root, vs.totalPages); err != nil {
		v.Release()
		return err
	}
	if hdr.cellCount == 0 {
		v.Release()
		return ErrCorruptTree
	}

	n := int(hdr.cellCount)
	seps := make([]indexSep, n)
	children := make([]page.ID, n+1)
	for i := range n {
		cid, sk, srk, _, err := readIndexInteriorCellAt(pl, hdr, i, nodeID, vs.root, vs.totalPages)
		if err != nil {
			v.Release()
			return err
		}
		children[i] = cid
		seps[i] = indexSep{key: slices.Clone(sk), rowKey: srk}
	}
	children[n] = hdr.auxID1
	v.Release()

	if (hasMin && compareIndexEntry(seps[0].key, seps[0].rowKey, minBound.key, minBound.rowKey) <= 0) ||
		(hasMax && compareIndexEntry(seps[n-1].key, seps[n-1].rowKey, maxBound.key, maxBound.rowKey) >= 0) {
		return ErrCorruptTree
	}
	vs.stats.InteriorPages++

	for i := range n + 1 {
		cHasMin, cMin := hasMin, minBound
		if i > 0 {
			cHasMin = true
			cMin = seps[i-1]
		}
		cHasMax, cMax := hasMax, maxBound
		if i < n {
			cHasMax = true
			cMax = seps[i]
		}
		if err := vs.walkIndex(children[i], depth+1, cHasMin, cMin, cHasMax, cMax); err != nil {
			return err
		}
	}
	return nil
}
