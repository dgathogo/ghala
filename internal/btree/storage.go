package btree

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// StorageWalkStats summarizes header-level storage utilization of one B+Tree
// and its cell-attached overflow chains.
type StorageWalkStats struct {
	PageCount     int
	LeafPages     int
	InteriorPages int
	OverflowPages int
	TreeHeight    int
	UsedBytes     int64
	UsableBytes   int64
}

type storageWalkFrame struct {
	id    page.ID
	depth int
}

// CollectStorageStats performs an iterative header-only B+Tree walk under ctx
// without holding parent PageView pins across child visits (<= 2 simultaneous pins),
// making it safe under pager.MinCacheFrames.
func CollectStorageStats(
	ctx context.Context,
	r pager.PageReader,
	root page.ID,
	expectedKind page.Kind,
	maxValueBytes uint32,
	includeOverflow bool,
) (StorageWalkStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	payloadLen, err := validateRootReader(ctx, r, root)
	if err != nil {
		return StorageWalkStats{}, err
	}
	maxValBytes, err := resolveMaxValueBytes(maxValueBytes)
	if err != nil {
		return StorageWalkStats{}, err
	}

	_, isIndex, err := classifyRoot(ctx, r, root, expectedKind)
	if err != nil {
		return StorageWalkStats{}, err
	}

	totalPages := r.TotalPages()
	visited := make(map[page.ID]struct{}, 32)
	stack := []storageWalkFrame{{id: root, depth: 1}}
	var stats StorageWalkStats

	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return StorageWalkStats{}, err
		}
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if item.depth > MaxTreeDepth {
			return StorageWalkStats{}, ErrDepthExceeded
		}
		if item.id == page.SuperblockPageID || uint32(item.id) >= totalPages {
			return StorageWalkStats{}, ErrCorruptTree
		}
		if _, seen := visited[item.id]; seen {
			return StorageWalkStats{}, ErrCorruptTree
		}
		visited[item.id] = struct{}{}

		v, err := r.ReadPage(ctx, item.id)
		if err != nil {
			return StorageWalkStats{}, wrapPageErr(err)
		}
		children, toasts, used, isLeaf, err := inspectStorageNode(
			v,
			item,
			root,
			totalPages,
			payloadLen,
			isIndex,
			includeOverflow,
		)
		v.Release()
		if err != nil {
			return StorageWalkStats{}, err
		}

		stats.UsedBytes += int64(max(0, min(used, payloadLen)))
		stats.UsableBytes += int64(payloadLen)
		if isLeaf {
			stats.LeafPages++
			stats.TreeHeight = max(stats.TreeHeight, item.depth)
			for _, ptr := range toasts {
				ovfIDs, oerr := record.VerifyToast(ctx, r, ptr, maxValBytes)
				if oerr != nil {
					if errors.Is(oerr, context.Canceled) || errors.Is(oerr, context.DeadlineExceeded) {
						return StorageWalkStats{}, oerr
					}
					return StorageWalkStats{}, fmt.Errorf("%w: %w", ErrCorruptTree, oerr)
				}
				for _, oid := range ovfIDs {
					if _, seen := visited[oid]; seen {
						return StorageWalkStats{}, ErrCorruptTree
					}
					visited[oid] = struct{}{}
					stats.OverflowPages++
				}
			}
			continue
		}

		if item.depth >= MaxTreeDepth {
			return StorageWalkStats{}, ErrDepthExceeded
		}
		stats.InteriorPages++
		for _, child := range slices.Backward(children) {
			stack = append(stack, storageWalkFrame{id: child, depth: item.depth + 1})
		}
	}

	stats.PageCount = stats.LeafPages + stats.InteriorPages
	return stats, nil
}

func classifyRoot(
	ctx context.Context,
	r pager.PageReader,
	root page.ID,
	expectedKind page.Kind,
) (page.Kind, bool, error) {
	vRoot, err := r.ReadPage(ctx, root)
	if err != nil {
		return 0, false, wrapPageErr(err)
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
		return 0, false, ErrCorruptTree
	}

	if expectedKind != 0 {
		switch expectedKind {
		case page.KindTableLeaf, page.KindTableInterior:
			if isIndex {
				return 0, false, ErrCorruptTree
			}
		case page.KindIndexLeaf, page.KindIndexInterior:
			if !isIndex {
				return 0, false, ErrCorruptTree
			}
		default:
			return 0, false, ErrInvalidArgument
		}
	}
	return rootKind, isIndex, nil
}

func collectLeafToasts(
	pl []byte,
	hdr slottedHeader,
	isIndex bool,
	collectOverflow bool,
	wrapCorrupt bool,
) ([]record.ToastPointer, error) {
	var toasts []record.ToastPointer
	n := int(hdr.cellCount)
	for i := range n {
		var (
			raw  []byte
			over bool
			cerr error
		)
		if isIndex {
			var flags uint8
			_, _, flags, raw, _, cerr = readIndexLeafCellAt(pl, hdr, i)
			over = flags&indexFlagOverflow != 0
		} else {
			var flags uint8
			_, flags, raw, _, cerr = readLeafCellAt(pl, hdr, i)
			over = flags == cellFlagOverflow
		}
		if cerr != nil {
			return nil, cerr
		}
		if collectOverflow && over {
			ptr, perr := record.DecodeToastPointer(raw)
			if perr != nil {
				if wrapCorrupt {
					return nil, ErrCorruptTree
				}
				return nil, perr
			}
			toasts = append(toasts, ptr)
		}
	}
	return toasts, nil
}

func collectInteriorChildren(
	pl []byte,
	hdr slottedHeader,
	selfID, root page.ID,
	totalPages uint32,
	isIndex bool,
) ([]page.ID, error) {
	n := int(hdr.cellCount)
	children := make([]page.ID, n+1)
	for i := range n {
		var (
			cid  page.ID
			cerr error
		)
		if isIndex {
			cid, _, _, _, cerr = readIndexInteriorCellAt(pl, hdr, i, selfID, root, totalPages)
		} else {
			cid, _, cerr = readInteriorCellAt(pl, hdr, i, selfID, root, totalPages)
		}
		if cerr != nil {
			return nil, cerr
		}
		children[i] = cid
	}
	children[n] = hdr.auxID1
	return children, nil
}

func inspectStorageNode(
	v pager.PageView,
	item storageWalkFrame,
	root page.ID,
	totalPages uint32,
	payloadLen int,
	isIndex bool,
	includeOverflow bool,
) (children []page.ID, toasts []record.ToastPointer, used int, isLeaf bool, err error) {
	kind := v.Kind()
	if isIndex {
		if kind != page.KindIndexLeaf && kind != page.KindIndexInterior {
			return nil, nil, 0, false, ErrCorruptTree
		}
	} else {
		if kind != page.KindTableLeaf && kind != page.KindTableInterior {
			return nil, nil, 0, false, ErrCorruptTree
		}
	}

	hdr, err := readSlottedHeader(kind, v.Flags(), v.TypeHeader(), payloadLen, item.id, totalPages)
	if err != nil {
		return nil, nil, 0, false, err
	}
	used = leafUsedBytes(payloadLen, hdr)
	pl := v.Payload()
	n := int(hdr.cellCount)

	if kind == page.KindTableLeaf || kind == page.KindIndexLeaf {
		if item.id != root && n == 0 {
			return nil, nil, 0, true, ErrCorruptTree
		}
		if isIndex {
			if _, verr := ensureIndexLeafVerified(v, hdr); verr != nil {
				return nil, nil, 0, true, verr
			}
		} else {
			if _, verr := ensureTableLeafVerified(v, hdr); verr != nil {
				return nil, nil, 0, true, verr
			}
		}
		toasts, cerr := collectLeafToasts(pl, hdr, isIndex, includeOverflow, true)
		if cerr != nil {
			return nil, nil, 0, true, cerr
		}
		return nil, toasts, used, true, nil
	}

	if n == 0 {
		return nil, nil, 0, false, ErrCorruptTree
	}
	if isIndex {
		if verr := ensureIndexInteriorVerified(v, hdr, item.id, root, totalPages); verr != nil {
			return nil, nil, 0, false, verr
		}
	} else {
		if verr := ensureTableInteriorVerified(v, hdr, item.id, root, totalPages); verr != nil {
			return nil, nil, 0, false, verr
		}
	}
	children, err = collectInteriorChildren(pl, hdr, item.id, root, totalPages, isIndex)
	if err != nil {
		return nil, nil, 0, false, err
	}
	return children, nil, used, false, nil
}
