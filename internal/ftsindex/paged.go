package ftsindex

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

var ftsSavepointSeq atomic.Uint64

func withInternalSavepoint(ctx context.Context, rw pager.PageReadWriter, fn func() error) error {
	spName := "__ghala_fts_" + strconv.FormatUint(ftsSavepointSeq.Add(1), 10)
	if err := rw.Savepoint(ctx, spName); err != nil {
		return err
	}
	if err := fn(); err != nil {
		if rbErr := rw.RollbackTo(context.WithoutCancel(ctx), spName); rbErr != nil {
			return errors.Join(err, rbErr)
		}
		if relErr := rw.ReleaseSavepoint(spName); relErr != nil {
			return errors.Join(err, relErr)
		}
		return err
	}
	return rw.ReleaseSavepoint(spName)
}

func validateUsableSize(usableSize int) (int, error) {
	if usableSize != page.PageSize &&
		(usableSize < page.PageSize-page.MaxEncryptedReserve ||
			usableSize > page.PageSize-page.MinEncryptedReserve) {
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
	if v.Kind() != expectedKind || v.Flags() != 0 {
		return chainHeader{}, ErrCorruptIndex
	}
	th := v.TypeHeader()
	nextID := page.ID(binary.LittleEndian.Uint32(th[0:4]))
	chunkLen := int(binary.LittleEndian.Uint16(th[4:6]))
	reserved1 := binary.LittleEndian.Uint16(th[6:8])
	seq := binary.LittleEndian.Uint32(th[8:12])
	reserved2 := binary.LittleEndian.Uint32(th[12:16])

	if reserved1 != 0 || reserved2 != 0 || seq != expectedSeq {
		return chainHeader{}, ErrCorruptIndex
	}
	if chunkLen < 1 || chunkLen > payloadLen {
		return chainHeader{}, ErrCorruptIndex
	}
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
	th := wp.TypeHeader()
	binary.LittleEndian.PutUint32(th[0:4], uint32(nextID))
	binary.LittleEndian.PutUint16(th[4:6], uint16(len(chunk)))
	binary.LittleEndian.PutUint16(th[6:8], 0)
	binary.LittleEndian.PutUint32(th[8:12], seq)
	binary.LittleEndian.PutUint32(th[12:16], 0)

	pl := wp.Payload()
	copy(pl[:len(chunk)], chunk)
	clear(pl[len(chunk):])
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
	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if !validNonRootPageID(headID, totalPages, schemaRoot) {
		return nil, nil, ErrCorruptIndex
	}
	if expectedPages > 0 {
		if expectedPages >= totalPages {
			return nil, nil, ErrCorruptIndex
		}
		if expectedLen > uint64(expectedPages)*uint64(payloadLen) {
			return nil, nil, ErrCorruptIndex
		}
	}

	initCap := payloadLen
	if expectedLen > 0 {
		initCap = int(min(expectedLen, uint64(payloadLen)*16))
	}
	out := make([]byte, 0, initCap)

	visitedCap := 4
	if expectedPages > 0 {
		visitedCap = int(min(expectedPages, 256))
	}
	visited := make([]page.ID, 0, visitedCap)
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
		visited = append(visited, currID)

		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return nil, nil, wrapPageErr(err)
		}
		hdr, err := readChainPageHeader(v, currID, expectedKind, seq, payloadLen, totalPages, schemaRoot)
		if err != nil {
			v.Release()
			return nil, nil, err
		}
		if expectedPages > 0 {
			if seq >= expectedPages || (seq == expectedPages-1) != (hdr.nextID == 0) {
				v.Release()
				return nil, nil, ErrCorruptIndex
			}
			if uint64(len(out))+uint64(hdr.chunkLen) > expectedLen {
				v.Release()
				return nil, nil, ErrCorruptIndex
			}
		}
		out = append(out, v.Payload()[:hdr.chunkLen]...)
		v.Release()
		currID = hdr.nextID
	}

	if expectedPages > 0 && uint32(len(visited)) != expectedPages {
		return nil, nil, ErrCorruptIndex
	}
	if expectedLen > 0 && uint64(len(out)) != expectedLen {
		return nil, nil, ErrCorruptIndex
	}
	return out, visited, nil
}

func readChainPrefix(
	ctx context.Context,
	r pager.PageReader,
	headID page.ID,
	expectedKind page.Kind,
	minPrefixBytes int,
	payloadLen int,
) ([]byte, error) {
	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if !validNonRootPageID(headID, totalPages, schemaRoot) {
		return nil, ErrCorruptIndex
	}

	out := make([]byte, 0, min(minPrefixBytes, payloadLen*4))
	seen := make(map[page.ID]struct{}, 4)
	currID := headID
	for seq := uint32(0); currID != 0; seq++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seq >= totalPages {
			return nil, ErrCorruptIndex
		}
		if _, dup := seen[currID]; dup {
			return nil, ErrCorruptIndex
		}
		seen[currID] = struct{}{}

		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return nil, wrapPageErr(err)
		}
		hdr, err := readChainPageHeader(v, currID, expectedKind, seq, payloadLen, totalPages, schemaRoot)
		if err != nil {
			v.Release()
			return nil, err
		}
		out = append(out, v.Payload()[:hdr.chunkLen]...)
		v.Release()
		if len(out) >= minPrefixBytes {
			return out, nil
		}
		currID = hdr.nextID
	}
	return out, nil
}

func walkChainIDs(
	ctx context.Context,
	r pager.PageReader,
	headID page.ID,
	expectedKind page.Kind,
	expectedPages uint32,
	payloadLen int,
) ([]page.ID, error) {
	totalPages := r.TotalPages()
	schemaRoot := r.Superblock().SchemaRootPageID
	if !validNonRootPageID(headID, totalPages, schemaRoot) {
		return nil, ErrCorruptIndex
	}
	if expectedPages > 0 && expectedPages >= totalPages {
		return nil, ErrCorruptIndex
	}

	visitedCap := 4
	if expectedPages > 0 {
		visitedCap = int(min(expectedPages, 256))
	}
	visited := make([]page.ID, 0, visitedCap)
	seen := make(map[page.ID]struct{}, 4)
	currID := headID
	for seq := uint32(0); currID != 0; seq++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seq >= totalPages {
			return nil, ErrCorruptIndex
		}
		if _, dup := seen[currID]; dup {
			return nil, ErrCorruptIndex
		}
		seen[currID] = struct{}{}
		visited = append(visited, currID)

		v, err := r.ReadPage(ctx, currID)
		if err != nil {
			return nil, wrapPageErr(err)
		}
		hdr, err := readChainPageHeader(v, currID, expectedKind, seq, payloadLen, totalPages, schemaRoot)
		v.Release()
		if err != nil {
			return nil, err
		}
		if expectedPages > 0 && (seq >= expectedPages || (seq == expectedPages-1) != (hdr.nextID == 0)) {
			return nil, ErrCorruptIndex
		}
		currID = hdr.nextID
	}
	if expectedPages > 0 && uint32(len(visited)) != expectedPages {
		return nil, ErrCorruptIndex
	}
	return visited, nil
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
