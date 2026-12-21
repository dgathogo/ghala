package ftsindex

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"runtime"
	"strings"
	"sync"
	"testing"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
	"ghala.dev/internal/vfs/simvfs"
)

func openMemPager(t *testing.T, encrypted bool, reserve uint16, cacheFrames int) *pager.Pager {
	t.Helper()
	if cacheFrames <= 0 {
		cacheFrames = pager.MinCacheFrames
	}
	opts := pager.Options{
		FS:             vfs.NewMemFS(),
		CacheSizeBytes: int64(cacheFrames) * page.PageSize,
		Durability:     pager.DurabilityProcessCrash,
	}
	if encrypted {
		key := make([]byte, 32)
		for i := range key {
			key[i] = byte(i + 1)
		}
		opts.EncryptionKey = key
		opts.ReservedBytes = reserve
	}
	p, err := pager.Open(t.Context(), "ftsindex.db", opts)
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("pager.Close: %v", err)
		}
	})
	return p
}

func compactAllTest(ctx context.Context, rw pager.PageReadWriter, manifestID page.ID) error {
	payloadLen, err := validateReader(ctx, rw, manifestID)
	if err != nil {
		return err
	}
	m, contIDs, err := loadManifest(ctx, rw, manifestID, payloadLen)
	if err != nil {
		return err
	}
	if len(m.Segments) == 0 || (len(m.Segments) == 1 && m.Segments[0].TombstoneCount == 0) {
		return nil
	}
	targetTier := maxTier(m.Segments)
	if len(m.Segments) > 1 && targetTier < math.MaxUint8 {
		targetTier++
	}
	return compactRange(ctx, rw, manifestID, m, contIDs, 0, len(m.Segments)-1, targetTier, payloadLen)
}

func verifyPageAccounting(t *testing.T, p *pager.Pager, manifestID page.ID, hasManifest bool) VerifyStats {
	t.Helper()
	ctx := t.Context()
	var stats VerifyStats
	err := p.View(ctx, func(rtx *pager.ReadTx) error {
		freeIDs, err := p.VerifyFreeList(ctx, rtx)
		if err != nil {
			return fmt.Errorf("VerifyFreeList: %w", err)
		}
		seen := make(map[page.ID]string)
		for _, id := range freeIDs {
			if prev, dup := seen[id]; dup {
				return fmt.Errorf("duplicate free page %d (%s)", id, prev)
			}
			seen[id] = "free"
		}
		if hasManifest {
			visited, st, err := Verify(ctx, rtx, manifestID)
			if err != nil {
				return fmt.Errorf("Verify: %w", err)
			}
			stats = st
			for _, id := range visited {
				if prev, dup := seen[id]; dup {
					return fmt.Errorf("page %d both %s and fts", id, prev)
				}
				seen[id] = "fts"
			}
		}
		total := rtx.TotalPages()
		if uint32(len(seen)) != total-1 {
			return fmt.Errorf("accounted %d pages != TotalPages-1 (%d)", len(seen), total-1)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("verifyPageAccounting: %v", err)
	}
	return stats
}

func TestCreateValidationAndMultiPageManifest(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	_, err := Create(ctx, nil, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil rw: got %v, want ErrInvalidArgument", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		_, err := Create(canceled, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ctx: got %v", err)
		}
		if _, err := Create(ctx, rw, Config{Tokenizer: "bad", FieldCount: 1}); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("bad tokenizer: got %v", err)
		}
		_, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 0})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("fieldCount=0: got %v", err)
		}
		_, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: MaxFields + 1})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("fieldCount>MaxFields: got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Update validation: %v", err)
	}

	// FieldCount = 2048 forces a 3-page manifest chain (16,384B TotalFieldLens > 8,160B single page).
	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: MaxFields})
		return err
	}); err != nil {
		t.Fatalf("Create(2048 fields): %v", err)
	}

	st := verifyPageAccounting(t, p, manifestID, true)
	if st.FieldCount != MaxFields || st.ManifestPages < 2 || st.LiveDocCount != 0 || st.SegmentCount != 0 {
		t.Fatalf("unexpected 2048-field manifest stats: %+v", st)
	}

	// Flush 1 document into 2048-field index (sparse active-field postings check).
	fields := make([]string, MaxFields)
	fields[0] = "hello world"
	fields[MaxFields-1] = "tail field token"
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return FlushSegment(ctx, rw, manifestID, []Document{{RowKey: 42, Fields: fields}}, nil)
	}); err != nil {
		t.Fatalf("FlushSegment 2048 fields: %v", err)
	}
	st = verifyPageAccounting(t, p, manifestID, true)
	if st.LiveDocCount != 1 || st.SegmentCount != 1 {
		t.Fatalf("unexpected stats after 2048-field flush: %+v", st)
	}

	// Drop frees all manifest continuation pages and segment pages.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return Drop(ctx, rw, manifestID)
	}); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	verifyPageAccounting(t, p, manifestID, false)
}

func TestPlaintextAndEncryptedLifecycleAndExactCounts(t *testing.T) {
	configs := []struct {
		name      string
		encrypted bool
		reserve   uint16
		tokenizer fts.TokenizerKind
	}{
		{"plaintext_words", false, 0, fts.TokenizerWords},
		{"enc28_words", true, 28, fts.TokenizerWords},
		{"enc256_trigram", true, 256, fts.TokenizerTrigram},
	}

	for _, tc := range configs {
		t.Run(tc.name, func(t *testing.T) {
			p := openMemPager(t, tc.encrypted, tc.reserve, pager.MinCacheFrames)
			ctx := t.Context()

			var manifestID page.ID
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				var err error
				manifestID, err = Create(ctx, rw, Config{Tokenizer: tc.tokenizer, FieldCount: 2})
				return err
			}); err != nil {
				t.Fatalf("Create: %v", err)
			}

			// Empty flush must be a fast no-op.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				return FlushSegment(ctx, rw, manifestID, nil, nil)
			}); err != nil {
				t.Fatalf("empty FlushSegment: %v", err)
			}
			st := verifyPageAccounting(t, p, manifestID, true)
			if st.SegmentCount != 0 {
				t.Fatalf("empty FlushSegment created segment: %+v", st)
			}

			// Invalid UTF-8 and mismatched FieldCount must fail without mutating state.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				err := FlushSegment(
					ctx,
					rw,
					manifestID,
					[]Document{{RowKey: 1, Fields: []string{"\xff\xfe", "ok"}}},
					nil,
				)
				if !errors.Is(err, ErrInvalidUTF8) || !errors.Is(err, fts.ErrInvalidUTF8) {
					t.Fatalf("invalid UTF-8: got %v, want ftsindex.ErrInvalidUTF8 & fts.ErrInvalidUTF8", err)
				}
				err = FlushSegment(ctx, rw, manifestID, []Document{{RowKey: 1, Fields: []string{"only one"}}}, nil)
				if !errors.Is(err, ErrInvalidArgument) {
					t.Fatalf("field mismatch: got %v, want ErrInvalidArgument", err)
				}
				return nil
			}); err != nil {
				t.Fatalf("Update invalid inputs: %v", err)
			}

			// Insert with negative, zero, extreme int64 RowKeys and duplicate RowKey (last wins).
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				return FlushSegment(ctx, rw, manifestID, []Document{
					{RowKey: 5, Fields: []string{"old title", "old body"}},
					{RowKey: math.MinInt64, Fields: []string{"alpha beta", "gamma"}},
					{RowKey: 0, Fields: []string{"zero doc", "search engine"}},
					{RowKey: 5, Fields: []string{"new title", "updated body text"}},
					{RowKey: math.MaxInt64, Fields: []string{"omega zeta", ""}},
				}, nil)
			}); err != nil {
				t.Fatalf("FlushSegment 1: %v", err)
			}
			st = verifyPageAccounting(t, p, manifestID, true)
			if st.LiveDocCount != 4 || st.SegmentCount != 1 {
				t.Fatalf("after flush 1: got %+v", st)
			}

			// Update RowKey 5 WITH explicit tombstone [5] (simulating DML update) + add RowKey 10.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				return FlushSegment(ctx, rw, manifestID, []Document{
					{RowKey: 5, Fields: []string{"replaced", "again"}},
					{RowKey: 10, Fields: []string{"ten", "eleven twelve"}},
				}, []int64{5})
			}); err != nil {
				t.Fatalf("FlushSegment update+tombstone: %v", err)
			}
			st = verifyPageAccounting(t, p, manifestID, true)
			if st.LiveDocCount != 5 || st.SegmentCount != 2 {
				t.Fatalf("after update: got %+v", st)
			}

			// FlushSegment tombstones for live keys [0, 5] and non-existent key [999].
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				return FlushSegment(ctx, rw, manifestID, nil, []int64{0, 5, 999, 5})
			}); err != nil {
				t.Fatalf("FlushSegment tombstones: %v", err)
			}
			st = verifyPageAccounting(t, p, manifestID, true)
			if st.LiveDocCount != 3 || st.SegmentCount != 3 {
				t.Fatalf("after tombstones: got %+v", st)
			}

			// Tombstones for already-dead/non-existent keys must be a no-op.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				return FlushSegment(ctx, rw, manifestID, nil, []int64{0, 5, 999})
			}); err != nil {
				t.Fatalf("noop tombstones: %v", err)
			}
			st = verifyPageAccounting(t, p, manifestID, true)
			if st.LiveDocCount != 3 || st.SegmentCount != 3 {
				t.Fatalf("after noop tombstones: got %+v", st)
			}

			// Re-insert deleted RowKey 5.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				return FlushSegment(ctx, rw, manifestID, []Document{
					{RowKey: 5, Fields: []string{"resurrected", "five"}},
				}, nil)
			}); err != nil {
				t.Fatalf("re-insert RowKey 5: %v", err)
			}
			st = verifyPageAccounting(t, p, manifestID, true)
			if st.LiveDocCount != 4 || st.SegmentCount != 4 {
				t.Fatalf("after re-insert: got %+v", st)
			}

			// Drop frees 100% of pages.
			if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
				return Drop(ctx, rw, manifestID)
			}); err != nil {
				t.Fatalf("Drop: %v", err)
			}
			verifyPageAccounting(t, p, manifestID, false)
		})
	}
}

func TestMultiBlockPostingsAndExactBlockBounds(t *testing.T) {
	p := openMemPager(t, true, 256, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Build 300 docs (> 2 blocks of 128 docs) sharing term "common",
	// with field 1 empty on some docs and populated on others, forcing multi-page segment chains.
	docs := make([]Document, 300)
	for i := range docs {
		f0 := "common " + strings.Repeat("pad ", (i%5)+1) + fmt.Sprintf("uniq_%d", i)
		if i%10 == 0 {
			f0 = "common common common " + f0
		}
		f1 := ""
		if i%3 == 0 {
			f1 = "common secondary " + strings.Repeat("word ", (i%7)+1)
		}
		docs[i] = Document{RowKey: int64(i*3 - 100), Fields: []string{f0, f1}}
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return FlushSegment(ctx, rw, manifestID, docs, nil)
	}); err != nil {
		t.Fatalf("FlushSegment 300 docs: %v", err)
	}

	st := verifyPageAccounting(t, p, manifestID, true)
	if st.LiveDocCount != 300 || st.SegmentPages < 2 || st.TotalBlocks < 303 {
		t.Fatalf("unexpected multi-block stats: %+v", st)
	}
}

func TestTieredCompactionNoTombstoneResurrection(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Flush 4 segments in Tier 0 -> MaybeCompact merges into Tier 1.
	for i := range 4 {
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			return FlushSegment(ctx, rw, manifestID, []Document{
				{RowKey: int64(i*10 + 1), Fields: []string{"doc alpha", "body one"}},
				{RowKey: int64(i*10 + 2), Fields: []string{"doc beta", "body two"}},
			}, nil)
		}); err != nil {
			t.Fatalf("FlushSegment %d: %v", i, err)
		}
	}

	var compacted bool
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		compacted, err = MaybeCompact(ctx, rw, manifestID)
		return err
	}); err != nil {
		t.Fatalf("MaybeCompact 1: %v", err)
	}
	if !compacted {
		t.Fatal("expected MaybeCompact to compact 4 Tier-0 segments")
	}
	st := verifyPageAccounting(t, p, manifestID, true)
	if st.SegmentCount != 1 || st.LiveDocCount != 8 {
		t.Fatalf("after 1st compaction: %+v", st)
	}

	// Now Tier 1 has keys {1,2,11,12,21,22,31,32}.
	// Add 4 Tier-0 segments: tombstone key 1 (from Tier 1!), insert 100..103.
	// Note: dead ratio here is 1/(8+4+1) < 30%, so ONLY Tier 0 (4 segments) compacts into Tier 1!
	// Key 1's tombstone MUST NOT be dropped during Tier-0 compaction, or Tier 1's key 1 would resurrect!
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 100, Fields: []string{"hundred", "text"}},
		}, []int64{1})
	}); err != nil {
		t.Fatalf("FlushSegment tombstone 1: %v", err)
	}
	for i := range 3 {
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			return FlushSegment(ctx, rw, manifestID, []Document{
				{RowKey: int64(101 + i), Fields: []string{"extra", fmt.Sprintf("item %d", i)}},
			}, nil)
		}); err != nil {
			t.Fatalf("FlushSegment extra %d: %v", i, err)
		}
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		compacted, err = MaybeCompact(ctx, rw, manifestID)
		return err
	}); err != nil {
		t.Fatalf("MaybeCompact 2: %v", err)
	}
	if !compacted {
		t.Fatal("expected MaybeCompact to compact 4 Tier-0 segments")
	}
	st = verifyPageAccounting(t, p, manifestID, true)
	if st.LiveDocCount != 11 {
		t.Fatalf("tombstone resurrection check failed! LiveDocCount=%d, want 11 (stats=%+v)", st.LiveDocCount, st)
	}

	// compactAllTest merges all remaining segments and drops tombstones.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return compactAllTest(ctx, rw, manifestID)
	}); err != nil {
		t.Fatalf("compactAllTest: %v", err)
	}
	st = verifyPageAccounting(t, p, manifestID, true)
	if st.SegmentCount != 1 || st.LiveDocCount != 11 || st.TotalTombstones != 0 {
		t.Fatalf("after compactAllTest: %+v", st)
	}

	// Delete all 11 docs -> dead ratio >= 30% triggers MaybeCompact to reclaim everything to 0 segments!
	allKeys := []int64{2, 11, 12, 21, 22, 31, 32, 100, 101, 102, 103}
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return FlushSegment(ctx, rw, manifestID, nil, allKeys)
	}); err != nil {
		t.Fatalf("FlushSegment all tombstones: %v", err)
	}
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		compacted, err = MaybeCompact(ctx, rw, manifestID)
		return err
	}); err != nil {
		t.Fatalf("MaybeCompact dead ratio: %v", err)
	}
	if !compacted {
		t.Fatal("expected dead-ratio MaybeCompact to trigger")
	}
	st = verifyPageAccounting(t, p, manifestID, true)
	if st.SegmentCount != 0 || st.LiveDocCount != 0 {
		t.Fatalf("after full delete compaction: %+v", st)
	}
}

func TestSavepointRollbackAndConcurrentReadTxRace(t *testing.T) {
	p := openMemPager(t, true, 28, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 1, Fields: []string{"baseline document"}},
			{RowKey: 2, Fields: []string{"second document"}},
		}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// User savepoint rollback across FlushSegment and Drop.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := rw.Savepoint(ctx, "user_sp"); err != nil {
			return err
		}
		if err := FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 3, Fields: []string{"rolled back doc"}},
		}, []int64{1}); err != nil {
			return err
		}
		if err := Drop(ctx, rw, manifestID); err != nil {
			return err
		}
		if err := rw.RollbackTo(ctx, "user_sp"); err != nil {
			return err
		}
		return rw.ReleaseSavepoint("user_sp")
	}); err != nil {
		t.Fatalf("savepoint rollback: %v", err)
	}

	st := verifyPageAccounting(t, p, manifestID, true)
	if st.LiveDocCount != 2 || st.SegmentCount != 1 {
		t.Fatalf("after rollback: %+v", st)
	}

	// Concurrent ReadTx readers verifying snapshots while writer flushes and compacts.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	readerErrs := make(chan error, 8)
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				err := p.View(ctx, func(rtx *pager.ReadTx) error {
					_, st, err := Verify(ctx, rtx, manifestID)
					if err != nil {
						return err
					}
					if st.LiveDocCount < 2 {
						return fmt.Errorf("unexpected LiveDocCount=%d", st.LiveDocCount)
					}
					return nil
				})
				if err != nil {
					readerErrs <- err
					return
				}
			}
		})
	}

	for step := range 8 {
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if err := FlushSegment(ctx, rw, manifestID, []Document{
				{RowKey: int64(10 + step), Fields: []string{fmt.Sprintf("concurrent step %d", step)}},
			}, nil); err != nil {
				return err
			}
			_, err := MaybeCompact(ctx, rw, manifestID)
			return err
		}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("writer step %d: %v", step, err)
		}
	}
	close(stop)
	wg.Wait()
	close(readerErrs)
	for err := range readerErrs {
		t.Fatalf("concurrent reader error: %v", err)
	}

	st = verifyPageAccounting(t, p, manifestID, true)
	if st.LiveDocCount != 10 {
		t.Fatalf("final LiveDocCount=%d, want 10", st.LiveDocCount)
	}
}

func TestSimVFSPowerLossCrashRecovery(t *testing.T) {
	ctx := t.Context()
	fs, err := simvfs.New(simvfs.SimFSOptions{SectorSize: 4096})
	if err != nil {
		t.Fatalf("simvfs.New: %v", err)
	}

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	openSimPager := func(targetFS vfs.FS) *pager.Pager {
		p, err := pager.Open(ctx, "crash_fts.db", pager.Options{
			FS:             targetFS,
			EncryptionKey:  key,
			ReservedBytes:  28,
			CacheSizeBytes: pager.MinCacheFrames * page.PageSize,
			Durability:     pager.DurabilityPowerLoss,
		})
		if err != nil {
			t.Fatalf("pager.Open: %v", err)
		}
		return p
	}

	p := openSimPager(fs)
	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 2})
		if err != nil {
			return err
		}
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 1, Fields: []string{"durable alpha", "one"}},
			{RowKey: 2, Fields: []string{"durable beta", "two"}},
		}, nil)
	}); err != nil {
		_ = p.Close()
		t.Fatalf("initial commit: %v", err)
	}

	// Start an uncommitted WriteTx that mutates the FTS index, then simulate sudden power loss.
	tx, err := p.BeginWrite(ctx)
	if err != nil {
		_ = p.Close()
		t.Fatalf("BeginWrite: %v", err)
	}
	if err := FlushSegment(ctx, tx, manifestID, []Document{
		{RowKey: 3, Fields: []string{"uncommitted crash doc", "three"}},
	}, []int64{1}); err != nil {
		_ = tx.Rollback()
		_ = p.Close()
		t.Fatalf("uncommitted FlushSegment: %v", err)
	}

	crashedFS, err := fs.CrashPowerLoss(4242, simvfs.DefaultCrashOptions())
	if err != nil {
		_ = tx.Rollback()
		_ = p.Close()
		t.Fatalf("CrashPowerLoss: %v", err)
	}
	_ = tx.Rollback()
	_ = p.Close()

	recovered := openSimPager(crashedFS)
	defer func() { _ = recovered.Close() }()

	st := verifyPageAccounting(t, recovered, manifestID, true)
	if st.LiveDocCount != 2 || st.SegmentCount != 1 {
		t.Fatalf("post-crash stats = %+v, want LiveDocCount=2 SegmentCount=1", st)
	}
}

func TestVerifyHostileCorruptPagesAndCycles(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 1, Fields: []string{"hello world"}},
			{RowKey: 2, Fields: []string{"world peace"}},
		}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// Locate segment head page ID from Verify.
	var visited []page.ID
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		var err error
		visited, _, err = Verify(ctx, rtx, manifestID)
		return err
	}); err != nil {
		t.Fatalf("baseline Verify: %v", err)
	}
	if len(visited) < 2 {
		t.Fatalf("expected >= 2 visited pages, got %v", visited)
	}
	segHeadID := visited[1]

	// Helper to run corruption inside a rolled-back savepoint and assert Verify returns ErrCorruptIndex.
	assertCorrupt := func(name string, mutate func(rw pager.PageReadWriter) error) {
		t.Helper()
		err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			if err := rw.Savepoint(ctx, "corrupt"); err != nil {
				return err
			}
			if err := mutate(rw); err != nil {
				return err
			}
			if _, _, err := Verify(ctx, rw, manifestID); !errors.Is(err, ErrCorruptIndex) {
				return fmt.Errorf("%s: Verify got %w, want ErrCorruptIndex", name, err)
			}
			if err := rw.RollbackTo(ctx, "corrupt"); err != nil {
				return err
			}
			return rw.ReleaseSavepoint("corrupt")
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	assertCorrupt("wrong_manifest_kind", func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, manifestID)
		if err != nil {
			return err
		}
		w.SetKind(page.KindTableLeaf)
		w.Release()
		return nil
	})

	assertCorrupt("manifest_self_loop", func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, manifestID)
		if err != nil {
			return err
		}
		binary.LittleEndian.PutUint32(w.TypeHeader()[0:4], uint32(manifestID))
		w.Release()
		return nil
	})

	assertCorrupt("manifest_nonzero_flags", func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, manifestID)
		if err != nil {
			return err
		}
		w.SetFlags(1)
		w.Release()
		return nil
	})

	assertCorrupt("manifest_wrong_live_doc_count", func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, manifestID)
		if err != nil {
			return err
		}
		pl := w.Payload()
		chunkLen := int(binary.LittleEndian.Uint16(w.TypeHeader()[4:6]))
		binary.LittleEndian.PutUint64(pl[12:20], 999)
		crc := crc32.Update(0, crc32.MakeTable(crc32.Castagnoli), pl[:32])
		crc = crc32.Update(crc, crc32.MakeTable(crc32.Castagnoli), pl[36:chunkLen])
		binary.LittleEndian.PutUint32(pl[32:36], crc)
		w.Release()
		return nil
	})

	assertCorrupt("segment_wrong_kind", func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, segHeadID)
		if err != nil {
			return err
		}
		w.SetKind(page.KindOverflow)
		w.Release()
		return nil
	})

	assertCorrupt("segment_shared_page_with_manifest", func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, segHeadID)
		if err != nil {
			return err
		}
		binary.LittleEndian.PutUint32(w.TypeHeader()[0:4], uint32(manifestID))
		w.Release()
		return nil
	})

	assertCorrupt("segment_corrupt_crc", func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, segHeadID)
		if err != nil {
			return err
		}
		w.Payload()[80] ^= 0xff
		w.Release()
		return nil
	})
}

func TestExactFieldBlockBoundsAndHostileDecoders(t *testing.T) {
	// Verify exact FieldBlockBound computation when doc A has tf[1]=0, fieldLen[1]=0
	// and doc B has tf[1]=2, fieldLen[1]=5: MinFieldLen[1] MUST be 5, not 0.
	docMetas, termInputs, err := buildSegmentInputs(fts.TokenizerWords, 2, []Document{
		{RowKey: -10, Fields: []string{"alpha beta", ""}},
		{RowKey: 20, Fields: []string{"alpha", "alpha alpha one two three"}},
	})
	if err != nil {
		t.Fatalf("buildSegmentInputs: %v", err)
	}
	segBytes, err := encodeSegment(1, fts.TokenizerWords, 2, docMetas, nil, termInputs)
	if err != nil {
		t.Fatalf("encodeSegment: %v", err)
	}
	exactBuf := make([]byte, len(segBytes))
	copy(exactBuf, segBytes)

	hdr, err := decodeSegmentHeader(exactBuf, true)
	if err != nil {
		t.Fatalf("decodeSegmentHeader: %v", err)
	}
	dict, totalBlocks, err := decodeDictionary(exactBuf, hdr)
	if err != nil {
		t.Fatalf("decodeDictionary: %v", err)
	}
	blocks, err := decodeBlockDirectory(exactBuf, hdr, totalBlocks)
	if err != nil {
		t.Fatalf("decodeBlockDirectory: %v", err)
	}
	if len(dict) != 5 || dict[0].Term != "alpha" {
		t.Fatalf("unexpected dict: %+v", dict)
	}
	b := blocks[dict[0].BlockStartIdx]
	wantBounds := []fts.FieldBlockBound{
		{MaxTF: 1, MinFieldLen: 1},
		{MaxTF: 2, MinFieldLen: 5},
	}
	if len(b.FieldBounds) != 2 || b.FieldBounds[0] != wantBounds[0] || b.FieldBounds[1] != wantBounds[1] {
		t.Fatalf("block bounds = %+v, want %+v", b.FieldBounds, wantBounds)
	}
	if dict[0].TermFieldBounds[1] != wantBounds[1] {
		t.Fatalf("term bounds = %+v, want %+v", dict[0].TermFieldBounds, wantBounds)
	}

	// Hostile truncated / corrupted buffers with cap == len.
	for cut := range exactBuf {
		if cut < segmentHeaderSize {
			torn := make([]byte, cut)
			copy(torn, exactBuf[:cut])
			if _, err := decodeSegmentHeader(torn, true); !errors.Is(err, ErrCorruptIndex) {
				t.Fatalf("truncated header len=%d: got %v", cut, err)
			}
		}
	}

	// Hostile manifest decoder checks with cap == len.
	mBytes, err := encodeManifest(&manifest{
		Tokenizer:      fts.TokenizerWords,
		FieldCount:     1,
		LiveDocCount:   1,
		NextSegmentID:  2,
		TotalFieldLens: []uint64{3},
		Segments: []segmentMeta{{
			SegmentID:     1,
			Tier:          0,
			DocCount:      1,
			HeadPageID:    5,
			PageCount:     1,
			StreamByteLen: segmentHeaderSize,
		}},
	})
	if err != nil {
		t.Fatalf("encodeManifest: %v", err)
	}
	for cut := 0; cut < len(mBytes); cut += 7 {
		torn := make([]byte, cut)
		copy(torn, mBytes[:cut])
		if _, err := decodeManifest(torn, 100, 1); !errors.Is(err, ErrCorruptIndex) {
			t.Fatalf("truncated manifest len=%d: got %v", cut, err)
		}
	}
}

func TestMultiPageManifestGrowthAndShrink(t *testing.T) {
	p := openMemPager(t, true, 256, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// At UsableSize=7936 (PayloadLen=7904), each SegmentMeta is 36B so ~218 fit on 1 page.
	// Flush 230 tiny segments inside one transaction to force multi-page manifest growth,
	// then compact to shrink manifest back to 1 page and verify old continuation pages freed.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		for i := range 230 {
			if err := FlushSegment(ctx, rw, manifestID, []Document{
				{RowKey: int64(i + 1), Fields: []string{"growth token"}},
			}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("230 flushes: %v", err)
	}

	st := verifyPageAccounting(t, p, manifestID, true)
	if st.ManifestPages < 2 || st.SegmentCount != 230 || st.LiveDocCount != 230 {
		t.Fatalf("expected >= 2 manifest pages, got %+v", st)
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		return compactAllTest(ctx, rw, manifestID)
	}); err != nil {
		t.Fatalf("compactAllTest: %v", err)
	}

	st = verifyPageAccounting(t, p, manifestID, true)
	if st.ManifestPages != 1 || st.SegmentCount != 1 || st.LiveDocCount != 230 {
		t.Fatalf("expected shrunk 1-page manifest after compactAllTest, got %+v", st)
	}
}

func TestHostileRunningBlocksWraparoundAndBounds(t *testing.T) {
	// 128 terms each with DocFreq = 0xFFFFFFFF (BlockCount = 33,554,432):
	// 128 * 33,554,432 = 2^32 wraps uint32 runningBlocks back to 0!
	const termCount = 128
	const docFreq = uint32(0xFFFFFFFF)
	const blockCount = uint32((uint64(docFreq)-1)/BlockSize + 1) // 33,554,432
	const fieldCount = 1

	dictStart := uint64(segmentHeaderSize)
	termEntrySize := 4 + 4 + 12 + fieldBlockBoundSize*fieldCount // 4B term "t000"
	dictBuf := make([]byte, dictStart+uint64(termCount*termEntrySize))

	off := int(dictStart)
	var blockStart uint32
	for i := range termCount {
		term := fmt.Sprintf("t%03d", i)
		binary.LittleEndian.PutUint32(dictBuf[off:off+4], uint32(len(term)))
		off += 4
		copy(dictBuf[off:off+len(term)], term)
		off += len(term)
		binary.LittleEndian.PutUint32(dictBuf[off:off+4], docFreq)
		binary.LittleEndian.PutUint32(dictBuf[off+4:off+8], blockStart)
		binary.LittleEndian.PutUint32(dictBuf[off+8:off+12], blockCount)
		off += 12
		off += fieldBlockBoundSize * fieldCount
		blockStart += blockCount
	}
	if blockStart != 0 {
		t.Fatalf("expected uint32 wrap to 0, got %d", blockStart)
	}

	hdr := segmentHeader{
		Tokenizer:      fts.TokenizerWords,
		SegmentID:      1,
		FieldCount:     fieldCount,
		DocCount:       math.MaxUint32,
		TermCount:      termCount,
		DocMetaOffset:  segmentHeaderSize,
		DictOffset:     dictStart,
		BlockDirOffset: uint64(len(dictBuf)),
		PostingsOffset: uint64(len(dictBuf)),
		TotalByteLen:   uint64(len(dictBuf)),
	}

	_, _, err := decodeDictionary(dictBuf, hdr)
	if !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("decodeDictionary wraparound: got %v, want ErrCorruptIndex", err)
	}
}

func TestHostileBlockDirRelOffsetWraparound(t *testing.T) {
	// Direct decodeBlockDirectory wraparound check: relOff = MaxUint64-1, pLen = 10.
	docMetas, termInputs, err := buildSegmentInputs(fts.TokenizerWords, 1, []Document{
		{RowKey: 1, Fields: []string{"hello"}},
	})
	if err != nil {
		t.Fatalf("buildSegmentInputs: %v", err)
	}
	segBytes, err := encodeSegment(1, fts.TokenizerWords, 1, docMetas, nil, termInputs)
	if err != nil {
		t.Fatalf("encodeSegment: %v", err)
	}
	hdr, err := decodeSegmentHeader(segBytes, true)
	if err != nil {
		t.Fatalf("decodeSegmentHeader: %v", err)
	}
	binary.LittleEndian.PutUint64(segBytes[hdr.BlockDirOffset+8:hdr.BlockDirOffset+16], math.MaxUint64-1)
	binary.LittleEndian.PutUint32(segBytes[hdr.BlockDirOffset+16:hdr.BlockDirOffset+20], 3)
	if _, err := decodeBlockDirectory(segBytes, hdr, 1); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("decodeBlockDirectory wraparound: got %v, want ErrCorruptIndex", err)
	}

	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		if err := FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 1, Fields: []string{"hello"}},
		}, nil); err != nil {
			return err
		}
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 2, Fields: []string{"world"}},
		}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	var segHeadID page.ID
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		visited, _, err := Verify(ctx, rtx, manifestID)
		if err != nil {
			return err
		}
		segHeadID = visited[1]
		return nil
	}); err != nil {
		t.Fatalf("baseline Verify: %v", err)
	}

	// Corrupt BlockDirectory[0].PostingsRelOffset = math.MaxUint64 - 1, PostingsLen = 10
	// and fix StreamCRC32C so decodeSegmentHeader passes and hits decodeBlockDirectory.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, segHeadID)
		if err != nil {
			return err
		}
		chunkLen := int(binary.LittleEndian.Uint16(w.TypeHeader()[4:6]))
		pl := w.Payload()[:chunkLen]
		blockDirOff := int(binary.LittleEndian.Uint64(pl[56:64]))
		binary.LittleEndian.PutUint64(pl[blockDirOff+8:blockDirOff+16], math.MaxUint64-1)
		binary.LittleEndian.PutUint32(pl[blockDirOff+16:blockDirOff+20], 10)
		crc := streamCRC32C(pl, 80)
		binary.LittleEndian.PutUint32(pl[80:84], crc)
		w.Release()

		if _, _, err := Verify(ctx, rw, manifestID); !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("Verify wraparound: got %w, want ErrCorruptIndex", err)
		}
		if err := compactAllTest(ctx, rw, manifestID); !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("compactAllTest wraparound: got %w, want ErrCorruptIndex", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type fakeLargeTotalPagesReader struct {
	pager.PageReader
	fakeTotal uint32
}

func (f fakeLargeTotalPagesReader) TotalPages() uint32 {
	return f.fakeTotal
}

func TestHostileReadChainNoGiantPrealloc(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		payloadLen := rtx.UsableSize() - page.EnvelopeSize
		// Single-page chain (NextPageID=0) claiming 256 MiB across 40,000 pages.
		fake := fakeLargeTotalPagesReader{PageReader: rtx, fakeTotal: 100000}

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, _, err := readChain(ctx, fake, manifestID, page.KindFTSManifest, 40000, 256<<20, payloadLen)
		runtime.ReadMemStats(&after)

		if !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("readChain got %w, want ErrCorruptIndex", err)
		}
		if after.TotalAlloc-before.TotalAlloc > 4<<20 {
			return fmt.Errorf("readChain preallocated %d bytes on 1-page chain", after.TotalAlloc-before.TotalAlloc)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestResolveLiveKeysHeaderConsistency(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		return FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 1, Fields: []string{"alpha"}},
		}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	var segHeadID page.ID
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		visited, _, err := Verify(ctx, rtx, manifestID)
		if err != nil {
			return err
		}
		segHeadID = visited[1]
		return nil
	}); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	// Mutate segment header TokenizerKind from words(1) to trigram(2)
	// (passes decodeSegmentHeader(..., false), caught only by manifest-consistency check).
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		w, err := rw.WritePage(ctx, segHeadID)
		if err != nil {
			return err
		}
		w.Payload()[6] = tokenizerTrigram
		w.Release()

		err = FlushSegment(ctx, rw, manifestID, []Document{
			{RowKey: 1, Fields: []string{"beta"}},
		}, nil)
		if !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("FlushSegment with mismatched segment header Tokenizer got %w, want ErrCorruptIndex", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHostileWalkChainIDsNoGiantPrealloc(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		payloadLen := rtx.UsableSize() - page.EnvelopeSize
		// Single-page chain claiming expectedPages = 50,000,000 (~200 MB slice header if uncapped).
		fake := fakeLargeTotalPagesReader{PageReader: rtx, fakeTotal: 100000000}

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := walkChainIDs(ctx, fake, manifestID, page.KindFTSManifest, 50000000, payloadLen)
		runtime.ReadMemStats(&after)

		if !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("walkChainIDs got %w, want ErrCorruptIndex", err)
		}
		if after.TotalAlloc-before.TotalAlloc > 4<<20 {
			return fmt.Errorf(
				"walkChainIDs preallocated %d bytes on 1-page chain",
				after.TotalAlloc-before.TotalAlloc,
			)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHostileDecodeDictionaryInvertedOffsets(t *testing.T) {
	buf := make([]byte, segmentHeaderSize+16)
	hdr := segmentHeader{
		Tokenizer:      fts.TokenizerWords,
		SegmentID:      1,
		FieldCount:     1,
		DocCount:       1,
		TermCount:      10000000,
		DocMetaOffset:  segmentHeaderSize,
		DictOffset:     segmentHeaderSize + 12,
		BlockDirOffset: segmentHeaderSize, // inverted: BlockDirOffset < DictOffset
		PostingsOffset: segmentHeaderSize,
		TotalByteLen:   uint64(len(buf)),
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := decodeDictionary(buf, hdr)
	runtime.ReadMemStats(&after)

	if !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("decodeDictionary inverted offsets: got %v, want ErrCorruptIndex", err)
	}
	if after.TotalAlloc-before.TotalAlloc > 1<<20 {
		t.Fatalf("decodeDictionary preallocated %d bytes on inverted offsets", after.TotalAlloc-before.TotalAlloc)
	}
}

type countingPageReader struct {
	pager.PageReader
	reads int
}

func (c *countingPageReader) ReadPage(ctx context.Context, id page.ID) (pager.PageView, error) {
	c.reads++
	return c.PageReader.ReadPage(ctx, id)
}

func TestCountPagesReadsManifestOnlyAndMatchesVerify(t *testing.T) {
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	ctx := t.Context()

	var manifestID page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		var err error
		manifestID, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		return err
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for i := range 5 {
		if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
			return FlushSegment(ctx, rw, manifestID, []Document{
				{RowKey: int64(i + 1), Fields: []string{fmt.Sprintf("alpha beta_%d", i)}},
			}, nil)
		}); err != nil {
			t.Fatalf("FlushSegment %d: %v", i, err)
		}
	}

	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		verifiedIDs, vstats, err := Verify(ctx, rtx, manifestID)
		if err != nil {
			return err
		}
		if len(verifiedIDs) <= vstats.ManifestPages {
			return fmt.Errorf(
				"expected segment pages > 0, got total=%d manifest=%d",
				len(verifiedIDs),
				vstats.ManifestPages,
			)
		}

		cr := &countingPageReader{PageReader: rtx}
		got, err := CountPages(ctx, cr, manifestID)
		if err != nil {
			return fmt.Errorf("CountPages: %w", err)
		}
		if got != len(verifiedIDs) {
			return fmt.Errorf("CountPages = %d, want %d (Verify)", got, len(verifiedIDs))
		}
		if cr.reads != vstats.ManifestPages {
			return fmt.Errorf("CountPages read %d pages, want %d manifest pages only", cr.reads, vstats.ManifestPages)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Hostile/invalid inputs and summed PageCount exceeding TotalPages.
	if _, err := CountPages(ctx, nil, manifestID); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil reader got %v, want ErrInvalidArgument", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := CountPages(ctx, rtx, 0); !errors.Is(err, ErrInvalidArgument) {
			return fmt.Errorf("zero manifestID got %w, want ErrInvalidArgument", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Craft a valid-CRC manifest where each individual seg.PageCount < TotalPages (so decodeManifest
	// accepts every entry), while the summed page count exceeds TotalPages and is caught by CountPages.
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		payloadLen := rw.UsableSize() - page.EnvelopeSize
		m, contIDs, err := loadManifest(ctx, rw, manifestID, payloadLen)
		if err != nil {
			return err
		}
		totalPages := rw.TotalPages()
		if len(m.Segments) < 2 || totalPages < 4 {
			return fmt.Errorf("unexpected test layout: segs=%d totalPages=%d", len(m.Segments), totalPages)
		}
		m.Segments[0].PageCount = totalPages - 1
		m.Segments[1].PageCount = totalPages - 1
		mBytes, err := encodeManifest(m)
		if err != nil {
			return err
		}
		return rewriteManifestChain(ctx, rw, manifestID, contIDs, mBytes, payloadLen)
	}); err != nil {
		t.Fatalf("craft manifest: %v", err)
	}
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		if _, err := CountPages(ctx, rtx, manifestID); !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("summed PageCount >= TotalPages got %w, want ErrCorruptIndex", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCompactionAndHeaderValidationInvariants(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0, pager.MinCacheFrames)
	var mid page.ID
	var err error
	if err = p.Update(ctx, func(rw pager.PageReadWriter) error {
		mid, err = Create(ctx, rw, Config{Tokenizer: fts.TokenizerWords, FieldCount: 1})
		if err != nil {
			return err
		}
		if err := FlushSegment(ctx, rw, mid, []Document{{RowKey: 1, Fields: []string{"alpha"}}}, nil); err != nil {
			return err
		}
		return FlushSegment(ctx, rw, mid, []Document{{RowKey: 2, Fields: []string{"beta"}}}, nil)
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// prepareCompactedRange must reject mismatched DocCount / TombstoneCount vs manifest SegmentMeta.
	if err := p.View(ctx, func(rtx *pager.ReadTx) error {
		pl, err := validateReader(ctx, rtx, mid)
		if err != nil {
			return err
		}
		m, _, err := loadManifest(ctx, rtx, mid, pl)
		if err != nil {
			return err
		}
		mBad := *m
		mBad.Segments = append([]segmentMeta(nil), m.Segments...)
		mBad.Segments[0].DocCount = 99
		if _, err := prepareCompactedRange(ctx, rtx, &mBad, 0, 1, pl); !errors.Is(err, ErrCorruptIndex) {
			return fmt.Errorf("prepareCompactedRange bad DocCount err = %w, want ErrCorruptIndex", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// mergeSegmentPostings must reject orphan RowKey absent from owner, cross-block non-monotonic,
	// and MaxRowKey mismatch.
	_, ti, err := buildSegmentInputs(fts.TokenizerWords, 1, []Document{
		{RowKey: 1, Fields: []string{"mono"}},
		{RowKey: 2, Fields: []string{"mono"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b0 := encodePostingBlock(nil, ti[0].Postings[:1], fts.TokenizerWords)
	b1 := encodePostingBlock(nil, ti[0].Postings[:1], fts.TokenizerWords)
	stream := make([]byte, segmentHeaderSize+len(b0)+len(b1))
	copy(stream[segmentHeaderSize:], b0)
	copy(stream[segmentHeaderSize+len(b0):], b1)
	badSeg := decodedSegment{
		hdr: segmentHeader{
			Tokenizer:      fts.TokenizerWords,
			FieldCount:     1,
			PostingsOffset: segmentHeaderSize,
			TotalByteLen:   uint64(len(stream)),
		},
		buf:  stream,
		dict: []dictEntry{{Term: "mono", DocFreq: BlockSize + 1, BlockStartIdx: 0, BlockCount: 2}},
		blocks: []blockDirEntry{
			{MaxRowKey: 1, PostingsRelOffset: 0, PostingsLen: uint32(len(b0))},
			{MaxRowKey: 1, PostingsRelOffset: uint64(len(b0)), PostingsLen: uint32(len(b1))},
		},
	}
	if _, err := mergeSegmentPostings(
		[]decodedSegment{badSeg}, map[int64]int{1: 0}, fts.TokenizerWords, 1,
	); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("mergeSegmentPostings non-monotonic err = %v, want ErrCorruptIndex", err)
	}
	// Single-block MaxRowKey mismatch.
	maxMismatchSeg := decodedSegment{
		hdr:  badSeg.hdr,
		buf:  stream,
		dict: []dictEntry{{Term: "mono", DocFreq: 1, BlockStartIdx: 0, BlockCount: 1}},
		blocks: []blockDirEntry{
			{MaxRowKey: 99, PostingsRelOffset: 0, PostingsLen: uint32(len(b0))},
		},
	}
	if _, err := mergeSegmentPostings(
		[]decodedSegment{maxMismatchSeg}, map[int64]int{1: 0}, fts.TokenizerWords, 1,
	); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("mergeSegmentPostings MaxRowKey mismatch err = %v, want ErrCorruptIndex", err)
	}
	// Single-block orphan RowKey absent from owner map.
	orphanSeg := decodedSegment{
		hdr:    badSeg.hdr,
		buf:    stream,
		dict:   []dictEntry{{Term: "mono", DocFreq: 1, BlockStartIdx: 0, BlockCount: 1}},
		blocks: badSeg.blocks[:1],
	}
	if _, err := mergeSegmentPostings(
		[]decodedSegment{orphanSeg}, map[int64]int{}, fts.TokenizerWords, 1,
	); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("mergeSegmentPostings orphan owner err = %v, want ErrCorruptIndex", err)
	}
	// computeBlockBounds must return ErrCorruptIndex when posting RowKey is missing from docMap.
	if _, err := computeBlockBounds(ti[0].Postings[:1], map[int64][]uint32{}, 1); !errors.Is(
		err, ErrCorruptIndex,
	) {
		t.Fatalf("computeBlockBounds missing docMap err = %v, want ErrCorruptIndex", err)
	}
}
