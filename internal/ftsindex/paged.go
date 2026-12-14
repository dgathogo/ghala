package ftsindex

import (
	"context"
	"fmt"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

const internalSavepointPrefix = "__ghala_fts_"

func validateUsableSize(usableSize int) (int, error) {
	if !page.ValidUsableSize(usableSize) {
		return 0, fmt.Errorf("%w: invalid usable size %d", ErrInvalidArgument, usableSize)
	}
	return usableSize - page.EnvelopeSize, nil
}

func validateReader(ctx context.Context, r pager.PageReader, manifestID page.ID) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r == nil {
		return 0, fmt.Errorf("%w: nil PageReader", ErrInvalidArgument)
	}
	payloadLen, err := validateUsableSize(r.UsableSize())
	if err != nil {
		return 0, err
	}
	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if !validNonRootPageID(manifestID, totalPages, schemaRoot) {
		return 0, fmt.Errorf("%w: invalid manifest page ID %d", ErrInvalidArgument, manifestID)
	}
	return payloadLen, nil
}

func validNonRootPageID(id page.ID, totalPages uint32, schemaRoot page.ID) bool {
	return id != page.SuperblockPageID && uint32(id) < totalPages && id != schemaRoot
}

type chainHeader struct {
	nextID   page.ID
	chunkLen int
	seq      uint32
}

func readChainPageHeader(
	v pager.PageView,
	currID page.ID,
	expectedKind page.Kind,
	expectedSeq uint32,
	payloadLen int,
	totalPages uint32,
	schemaRoot page.ID,
) (chainHeader, error) {
	if v.Kind() != expectedKind {
		return chainHeader{}, ErrCorruptIndex
	}
	ch, err := page.ReadChainHeader(v.Flags(), v.TypeHeader(), payloadLen)
	if err != nil || ch.ChainSeq != expectedSeq {
		return chainHeader{}, ErrCorruptIndex
	}
	nextID := ch.NextPageID
	chunkLen := int(ch.ChunkBytes)
	seq := ch.ChainSeq
	if nextID != 0 {
		if nextID == currID || !validNonRootPageID(nextID, totalPages, schemaRoot) {
			return chainHeader{}, ErrCorruptIndex
		}
	}
	return chainHeader{nextID: nextID, chunkLen: chunkLen, seq: seq}, nil
}

func writeChainPage(
	wp pager.WritablePage,
	nextID page.ID,
	chunk []byte,
	seq uint32,
) {
	wp.SetFlags(0)
	page.WriteChainHeader(wp.TypeHeader(), page.ChainHeader{
		NextPageID: nextID,
		ChunkBytes: uint16(len(chunk)),
		ChainSeq:   seq,
	})

	pl := wp.Payload()
	copy(pl[:len(chunk)], chunk)
	clear(pl[len(chunk):])
}

type chainWalkOptions struct {
	expectedPages uint32
	expectedLen   uint64
	minPrefixLen  int
	collectBytes  bool
	collectIDs    bool
}

func walkChain(
	ctx context.Context,
	r pager.PageReader,
	headID page.ID,
	expectedKind page.Kind,
	opts chainWalkOptions,
) ([]byte, []page.ID, error) {
	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if !validNonRootPageID(headID, totalPages, schemaRoot) {
		return nil, nil, ErrCorruptIndex
	}
	payloadLen := r.UsableSize() - page.EnvelopeSize
	if opts.expectedPages > 0 {
		if opts.expectedPages >= totalPages {
			return nil, nil, ErrCorruptIndex
		}
		if opts.expectedLen > 0 && opts.expectedLen > uint64(opts.expectedPages)*uint64(payloadLen) {
			return nil, nil, ErrCorruptIndex
		}
	}

	var out []byte
	if opts.collectBytes {
		initCap := payloadLen
		if opts.expectedLen > 0 {
			initCap = int(min(opts.expectedLen, uint64(payloadLen)*16))
		} else if opts.minPrefixLen > 0 {
			initCap = min(opts.minPrefixLen, payloadLen*4)
		}
		out = make([]byte, 0, initCap)
	}

	var visited []page.ID
	if opts.collectIDs {
		visitedCap := 4
		if opts.expectedPages > 0 {
			visitedCap = int(min(opts.expectedPages, 256))
		}
		visited = make([]page.ID, 0, visitedCap)
	}
	seen := make(map[page.ID]struct{}, 4)

	currID := headID
	for seq := uint32(0); currID != 0; seq++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if seq >= totalPages {
			return nil, nil, ErrCorruptIndex
		}
		if _, dup := seen[currID]; dup {
			return nil, nil, ErrCorruptIndex
		}
		seen[currID] = struct{}{}
		if opts.collectIDs {
			visited = append(visited, currID)
		}

		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return nil, nil, wrapPageErr(err)
		}
		hdr, err := readChainPageHeader(v, currID, expectedKind, seq, payloadLen, totalPages, schemaRoot)
		if err != nil {
			v.Release()
			return nil, nil, err
		}
		if opts.expectedPages > 0 {
			if seq >= opts.expectedPages || (seq == opts.expectedPages-1) != (hdr.nextID == 0) {
				v.Release()
				return nil, nil, ErrCorruptIndex
			}
			if opts.expectedLen > 0 && uint64(len(out))+uint64(hdr.chunkLen) > opts.expectedLen {
				v.Release()
				return nil, nil, ErrCorruptIndex
			}
		}
		if opts.collectBytes {
			out = append(out, v.Payload()[:hdr.chunkLen]...)
		}
		v.Release()
		if opts.minPrefixLen > 0 && len(out) >= opts.minPrefixLen {
			return out, visited, nil
		}
		currID = hdr.nextID
	}

	if opts.expectedPages > 0 && opts.collectIDs && uint32(len(visited)) != opts.expectedPages {
		return nil, nil, ErrCorruptIndex
	}
	if opts.expectedLen > 0 && opts.collectBytes && uint64(len(out)) != opts.expectedLen {
		return nil, nil, ErrCorruptIndex
	}
	return out, visited, nil
}

func readChain(
	ctx context.Context,
	r pager.PageReader,
	headID page.ID,
	expectedKind page.Kind,
	expectedPages uint32,
	expectedLen uint64,
	payloadLen int,
) ([]byte, []page.ID, error) {
	_ = payloadLen
	return walkChain(ctx, r, headID, expectedKind, chainWalkOptions{
		expectedPages: expectedPages,
		expectedLen:   expectedLen,
		collectBytes:  true,
		collectIDs:    true,
	})
}

func readChainPrefix(
	ctx context.Context,
	r pager.PageReader,
	headID page.ID,
	expectedKind page.Kind,
	minPrefixBytes int,
	payloadLen int,
) ([]byte, error) {
	_ = payloadLen
	out, _, err := walkChain(ctx, r, headID, expectedKind, chainWalkOptions{
		minPrefixLen: minPrefixBytes,
		collectBytes: true,
	})
	return out, err
}

func walkChainIDs(
	ctx context.Context,
	r pager.PageReader,
	headID page.ID,
	expectedKind page.Kind,
	expectedPages uint32,
	payloadLen int,
) ([]page.ID, error) {
	_ = payloadLen
	_, ids, err := walkChain(ctx, r, headID, expectedKind, chainWalkOptions{
		expectedPages: expectedPages,
		collectIDs:    true,
	})
	return ids, err
}

func writeNewChain(
	ctx context.Context,
	rw pager.PageReadWriter,
	kind page.Kind,
	data []byte,
	payloadLen int,
) (page.ID, uint32, error) {
	if len(data) == 0 {
		return 0, 0, fmt.Errorf("%w: empty page chain payload", ErrInvalidArgument)
	}
	chunkCount := (len(data)-1)/payloadLen + 1
	var nextID page.ID
	for seq := chunkCount - 1; seq >= 0; seq-- {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		start := seq * payloadLen
		end := min(start+payloadLen, len(data))

		wp, err := rw.AllocPage(ctx, kind)
		if err != nil {
			return 0, 0, err
		}
		writeChainPage(wp, nextID, data[start:end], uint32(seq))
		nextID = wp.ID()
		wp.Release()
	}
	return nextID, uint32(chunkCount), nil
}

func rewriteManifestChain(
	ctx context.Context,
	rw pager.PageReadWriter,
	manifestID page.ID,
	oldContIDs []page.ID,
	data []byte,
	payloadLen int,
) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty manifest stream", ErrInvalidArgument)
	}
	chunkCount := (len(data)-1)/payloadLen + 1
	var nextID page.ID
	for seq := chunkCount - 1; seq >= 1; seq-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := seq * payloadLen
		end := min(start+payloadLen, len(data))

		wp, err := rw.AllocPage(ctx, page.KindFTSManifest)
		if err != nil {
			return err
		}
		writeChainPage(wp, nextID, data[start:end], uint32(seq))
		nextID = wp.ID()
		wp.Release()
	}

	rootEnd := min(payloadLen, len(data))
	wp, err := rw.WritePage(ctx, manifestID)
	if err != nil {
		return wrapPageErr(err)
	}
	if err := wp.SetKind(page.KindFTSManifest); err != nil {
		wp.Release()
		return wrapPageErr(err)
	}
	writeChainPage(wp, nextID, data[:rootEnd], 0)
	wp.Release()

	for _, id := range oldContIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rw.FreePage(ctx, id); err != nil {
			return err
		}
	}
	return nil
}
