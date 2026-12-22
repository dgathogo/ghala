package stmt

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/fts"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

const (
	ftsDocMemOverhead     int64 = 64
	ftsTombstoneMemBytes  int64 = 64
	ftsBackfillBatchCap         = 256
	ftsMaxBackfillBatchMB int64 = 4 << 20
)

type ftsBufferedDoc struct {
	fields []string
	bytes  int64
}

type ftsIndexDelta struct {
	docs       map[int64]ftsBufferedDoc
	tombstones map[int64]struct{}
}

type ftsStmtBuffer struct {
	mem      *eval.MemoryAccount
	reserved int64
	byIndex  map[page.ID]*ftsIndexDelta
}

func newFTSStmtBuffer(mem *eval.MemoryAccount) *ftsStmtBuffer {
	return &ftsStmtBuffer{
		mem:     mem,
		byIndex: make(map[page.ID]*ftsIndexDelta),
	}
}

func (b *ftsStmtBuffer) release() {
	if b == nil {
		return
	}
	if b.mem != nil && b.reserved > 0 {
		b.mem.Release(b.reserved)
	}
	b.reserved = 0
	clear(b.byIndex)
}

func (b *ftsStmtBuffer) delta(manifestID page.ID) *ftsIndexDelta {
	d, ok := b.byIndex[manifestID]
	if !ok {
		d = &ftsIndexDelta{
			docs:       make(map[int64]ftsBufferedDoc),
			tombstones: make(map[int64]struct{}),
		}
		b.byIndex[manifestID] = d
	}
	return d
}

func (b *ftsStmtBuffer) reserveDelta(deltaBytes int64) error {
	if deltaBytes == 0 || b.mem == nil {
		return nil
	}
	if deltaBytes > 0 {
		if err := b.mem.Reserve(deltaBytes); err != nil {
			return err
		}
		b.reserved += deltaBytes
		return nil
	}
	release := min(-deltaBytes, b.reserved)
	if release > 0 {
		b.mem.Release(release)
		b.reserved -= release
	}
	return nil
}

func measureDocBytes(fields []string) int64 {
	n := ftsDocMemOverhead
	for _, s := range fields {
		n += int64(len(s))
	}
	return n
}

func (b *ftsStmtBuffer) upsertDoc(manifestID page.ID, rowKey int64, fields []string) error {
	d := b.delta(manifestID)
	var oldBytes int64
	if prev, ok := d.docs[rowKey]; ok {
		oldBytes = prev.bytes
	}
	hadTomb := false
	if _, ok := d.tombstones[rowKey]; ok {
		hadTomb = true
		oldBytes += ftsTombstoneMemBytes
	}

	newBytes := measureDocBytes(fields)
	if err := b.reserveDelta(newBytes - oldBytes); err != nil {
		return err
	}
	if hadTomb {
		delete(d.tombstones, rowKey)
	}
	d.docs[rowKey] = ftsBufferedDoc{
		fields: fields,
		bytes:  newBytes,
	}
	return nil
}

func (b *ftsStmtBuffer) deleteDoc(manifestID page.ID, rowKey int64) error {
	d := b.delta(manifestID)
	var oldBytes int64
	hadDoc := false
	if prev, ok := d.docs[rowKey]; ok {
		hadDoc = true
		oldBytes = prev.bytes
	}
	if _, alreadyTomb := d.tombstones[rowKey]; alreadyTomb {
		if hadDoc {
			delete(d.docs, rowKey)
			return b.reserveDelta(-oldBytes)
		}
		return nil
	}
	if err := b.reserveDelta(ftsTombstoneMemBytes - oldBytes); err != nil {
		return err
	}
	if hadDoc {
		delete(d.docs, rowKey)
	}
	d.tombstones[rowKey] = struct{}{}
	return nil
}

func (b *ftsStmtBuffer) flush(ctx context.Context, rw pager.PageReadWriter) error {
	if b == nil || len(b.byIndex) == 0 {
		return nil
	}
	manifestIDs := make([]page.ID, 0, len(b.byIndex))
	for id := range b.byIndex {
		manifestIDs = append(manifestIDs, id)
	}
	slices.Sort(manifestIDs)

	for _, manifestID := range manifestIDs {
		d := b.byIndex[manifestID]
		var docs []ftsindex.Document
		if len(d.docs) > 0 {
			docs = make([]ftsindex.Document, 0, len(d.docs))
			for rk, entry := range d.docs {
				docs = append(docs, ftsindex.Document{
					RowKey: rk,
					Fields: entry.fields,
				})
			}
			slices.SortFunc(docs, func(a, b ftsindex.Document) int {
				return cmp.Compare(a.RowKey, b.RowKey)
			})
		}
		var tombs []int64
		if len(d.tombstones) > 0 {
			tombs = make([]int64, 0, len(d.tombstones))
			for rk := range d.tombstones {
				tombs = append(tombs, rk)
			}
			slices.Sort(tombs)
		}
		if len(docs) == 0 && len(tombs) == 0 {
			continue
		}
		if err := ftsindex.FlushSegment(ctx, rw, manifestID, docs, tombs); err != nil {
			return err
		}
		if _, err := ftsindex.MaybeCompact(ctx, rw, manifestID); err != nil {
			return err
		}
	}
	return nil
}

func (st *execState) ftsActive(tbl *catalog.TableDef) bool {
	return tbl != nil && len(tbl.TextIndexes) > 0
}

func (st *execState) ensureFTSBuffer() *ftsStmtBuffer {
	if st.fts == nil {
		st.fts = newFTSStmtBuffer(st.mem)
	}
	return st.fts
}

func ftsScalarValuesEqual(ov, nv record.Value) bool {
	oEmpty := ov.IsNull() || (ov.Type() == record.TypeText && ov.Text() == "")
	nEmpty := nv.IsNull() || (nv.Type() == record.TypeText && nv.Text() == "")
	if oEmpty && nEmpty {
		return true
	}
	if ov.IsNull() || nv.IsNull() || ov.Type() != record.TypeText || nv.Type() != record.TypeText {
		return false
	}
	return ov.Text() == nv.Text()
}

func ftsIndexedColsChanged(tbl *catalog.TableDef, oldRawVals, newVals []record.Value) bool {
	for i := range tbl.TextIndexes {
		for _, colName := range tbl.TextIndexes[i].Columns {
			_, idx, ok := tbl.Column(colName)
			if !ok || idx < 0 || idx >= len(oldRawVals) || idx >= len(newVals) {
				return true
			}
			ov, nv := oldRawVals[idx], newVals[idx]
			if ov.IsToast() || nv.IsToast() {
				if !ov.IsToast() || !nv.IsToast() || ov.Toast() != nv.Toast() {
					return true
				}
				continue
			}
			if !ftsScalarValuesEqual(ov, nv) {
				return true
			}
		}
	}
	return false
}

func (st *execState) detoastForFTS(
	tbl *catalog.TableDef,
	rawVals []record.Value,
) ([]record.Value, func(), error) {
	noop := func() {}
	if tbl == nil || len(tbl.TextIndexes) == 0 {
		return rawVals, noop, nil
	}
	needed := make([]bool, len(rawVals))
	anyToast := false
	for i := range tbl.TextIndexes {
		for _, colName := range tbl.TextIndexes[i].Columns {
			_, idx, ok := tbl.Column(colName)
			if ok && idx >= 0 && idx < len(needed) && rawVals[idx].IsToast() {
				needed[idx] = true
				anyToast = true
			}
		}
	}
	if !anyToast {
		return rawVals, noop, nil
	}
	schema := tbl.RecordSchema()
	out := slices.Clone(rawVals)
	var reserved int64
	release := func() {
		if reserved > 0 && st.mem != nil {
			st.mem.Release(reserved)
			reserved = 0
		}
	}
	for idx, need := range needed {
		if !need {
			continue
		}
		ptr := out[idx].Toast()
		if uint64(ptr.TotalByteLen) > uint64(st.maxValueBytes) {
			release()
			return nil, noop, record.ErrValueTooLarge
		}
		est := int64(ptr.TotalByteLen)
		if st.mem != nil && est > 0 {
			if err := st.mem.Reserve(est); err != nil {
				release()
				return nil, noop, err
			}
			reserved += est
		}
		resolved, err := record.DetoastValue(st.ctx, st.sctx.RW, schema.Column(idx), out[idx], st.maxValueBytes)
		if err != nil {
			release()
			return nil, noop, err
		}
		out[idx] = resolved
	}
	return out, release, nil
}

func extractFTSFields(tbl *catalog.TableDef, tidx *catalog.TextIndexDef, vals []record.Value) ([]string, error) {
	fields := make([]string, len(tidx.Columns))
	for i, colName := range tidx.Columns {
		_, idx, ok := tbl.Column(colName)
		if !ok || idx < 0 || idx >= len(vals) {
			return nil, fmt.Errorf("%w: text index %q column %q missing", ErrInvalidArgument, tidx.Name, colName)
		}
		v := vals[idx]
		if v.IsNull() {
			fields[i] = ""
			continue
		}
		if v.Type() != record.TypeText {
			return nil, fmt.Errorf(
				"%w: text index %q column %q has non-text value",
				ErrInvalidArgument,
				tidx.Name,
				colName,
			)
		}
		fields[i] = strings.Clone(v.Text())
	}
	return fields, nil
}

func (st *execState) ftsOnInsert(tbl *catalog.TableDef, rowKey int64, fullVals []record.Value) error {
	if tbl == nil || len(tbl.TextIndexes) == 0 {
		return nil
	}
	buf := st.ensureFTSBuffer()
	for i := range tbl.TextIndexes {
		tidx := &tbl.TextIndexes[i]
		fields, err := extractFTSFields(tbl, tidx, fullVals)
		if err != nil {
			return err
		}
		if err := buf.upsertDoc(tidx.RootPageID, rowKey, fields); err != nil {
			return err
		}
	}
	return nil
}

func ftsIndexFieldsEqual(
	tbl *catalog.TableDef,
	tidx *catalog.TextIndexDef,
	oldFull, newFull []record.Value,
) (bool, error) {
	equal := true
	for _, colName := range tidx.Columns {
		_, idx, ok := tbl.Column(colName)
		if !ok || idx < 0 || idx >= len(oldFull) || idx >= len(newFull) {
			return false, fmt.Errorf("%w: text index %q column %q missing", ErrInvalidArgument, tidx.Name, colName)
		}
		ov, nv := oldFull[idx], newFull[idx]
		if !ov.IsNull() && ov.Type() != record.TypeText {
			return false, fmt.Errorf(
				"%w: text index %q column %q has non-text value",
				ErrInvalidArgument,
				tidx.Name,
				colName,
			)
		}
		if !nv.IsNull() && nv.Type() != record.TypeText {
			return false, fmt.Errorf(
				"%w: text index %q column %q has non-text value",
				ErrInvalidArgument,
				tidx.Name,
				colName,
			)
		}
		if !ftsScalarValuesEqual(ov, nv) {
			equal = false
		}
	}
	return equal, nil
}

func (st *execState) ftsOnUpdate(
	tbl *catalog.TableDef,
	rowKey int64,
	oldFull, newFull []record.Value,
) error {
	if tbl == nil || len(tbl.TextIndexes) == 0 {
		return nil
	}
	buf := st.ensureFTSBuffer()
	for i := range tbl.TextIndexes {
		tidx := &tbl.TextIndexes[i]
		eq, err := ftsIndexFieldsEqual(tbl, tidx, oldFull, newFull)
		if err != nil {
			return err
		}
		if eq {
			continue
		}
		newFields, err := extractFTSFields(tbl, tidx, newFull)
		if err != nil {
			return err
		}
		if err := buf.upsertDoc(tidx.RootPageID, rowKey, newFields); err != nil {
			return err
		}
	}
	return nil
}

func (st *execState) ftsOnDelete(tbl *catalog.TableDef, rowKey int64) error {
	if tbl == nil || len(tbl.TextIndexes) == 0 {
		return nil
	}
	buf := st.ensureFTSBuffer()
	for i := range tbl.TextIndexes {
		tidx := &tbl.TextIndexes[i]
		if err := buf.deleteDoc(tidx.RootPageID, rowKey); err != nil {
			return err
		}
	}
	return nil
}

func resolveTextIndexSpec(
	tbl *catalog.TableDef,
	s *ir.CreateIndexStmt,
) (fts.TokenizerKind, []int, error) {
	if s.Unique || len(s.Include) > 0 {
		return "", nil, fmt.Errorf("%w: invalid text index options on %q", catalog.ErrInvalidSchema, s.Name)
	}
	cols := make([]string, len(s.Keys))
	for i, k := range s.Keys {
		if k.Expr != nil || k.ExprText != "" {
			return "", nil, fmt.Errorf(
				"%w: text index %q cannot use expression keys",
				catalog.ErrInvalidSchema,
				s.Name,
			)
		}
		if k.Column != "" {
			cols[i] = k.Column
		} else {
			cols[i] = strings.Join(k.Segments, ".")
		}
	}
	if len(cols) == 0 {
		return "", nil, fmt.Errorf("%w: text index %q requires at least one column", catalog.ErrInvalidSchema, s.Name)
	}
	if len(cols) > ftsindex.MaxFields {
		return "", nil, fmt.Errorf("%w: text index %q field count %d exceeds %d",
			catalog.ErrInvalidSchema, s.Name, len(cols), ftsindex.MaxFields)
	}

	colIdxs := make([]int, len(cols))
	seen := make(map[string]struct{}, len(cols))
	for i, cName := range cols {
		col, idx, ok := tbl.Column(cName)
		if !ok {
			return "", nil, fmt.Errorf("%w: text index %q column %q not found in %q",
				catalog.ErrInvalidSchema, s.Name, cName, tbl.Name)
		}
		if col.Type != ir.TypeText {
			return "", nil, fmt.Errorf("%w: text index %q column %q has type %s, want text",
				catalog.ErrInvalidSchema, s.Name, cName, col.Type)
		}
		ck := strings.ToLower(col.Name)
		if _, dup := seen[ck]; dup {
			return "", nil, fmt.Errorf("%w: duplicate column %q on text index %q",
				catalog.ErrInvalidSchema, col.Name, s.Name)
		}
		seen[ck] = struct{}{}
		colIdxs[i] = idx
	}

	tokStr := s.Tokenizer
	if tokStr == "" {
		tokStr = string(fts.TokenizerWords)
	}
	tokKind, err := fts.ParseTokenizerKind(tokStr)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", catalog.ErrInvalidSchema, err)
	}
	return tokKind, colIdxs, nil
}

func createTextIndexBuiltin(
	st *execState,
	tbl *catalog.TableDef,
	s *ir.CreateIndexStmt,
) (page.ID, error) {
	cat := st.sctx.WCat.Current()
	if _, _, exists := cat.TextIndex(s.Name); exists {
		return 0, fmt.Errorf("%w: duplicate text index %q", catalog.ErrAlreadyExists, s.Name)
	}
	if _, _, exists := cat.Index(s.Name); exists {
		return 0, fmt.Errorf("%w: text index %q collides with index", catalog.ErrAlreadyExists, s.Name)
	}

	tokKind, colIdxs, err := resolveTextIndexSpec(tbl, s)
	if err != nil {
		return 0, err
	}

	manifestID, err := ftsindex.Create(st.ctx, st.sctx.RW, ftsindex.Config{
		Tokenizer:  tokKind,
		FieldCount: len(colIdxs),
	})
	if err != nil {
		return 0, err
	}

	if err := backfillTextIndex(st, tbl, manifestID, colIdxs); err != nil {
		return 0, err
	}
	return manifestID, nil
}

func backfillSoftBatchLimit(mem *eval.MemoryAccount) int64 {
	if mem == nil {
		return ftsMaxBackfillBatchMB
	}
	limit := mem.Limit()
	if limit <= 0 {
		return ftsMaxBackfillBatchMB
	}
	return min(max(limit/2, int64(1024)), ftsMaxBackfillBatchMB)
}

func backfillTextIndex(
	st *execState,
	tbl *catalog.TableDef,
	manifestID page.ID,
	colIdxs []int,
) error {
	schema := tbl.RecordSchema()
	tblBT := btree.Table{
		Root:          tbl.RootPageID,
		MaxValueBytes: st.maxValueBytes,
	}

	softBatchLimit := backfillSoftBatchLimit(st.mem)
	var (
		nextKey      int64
		seekFromNext bool
		batchDocs    = make([]ftsindex.Document, 0, ftsBackfillBatchCap)
		batchBytes   int64
		valsBuf      = make([]record.Value, 0, schema.NumColumns())
	)
	defer func() {
		if batchBytes > 0 {
			st.mem.Release(batchBytes)
			batchBytes = 0
		}
	}()

	for {
		cur, err := tblBT.OpenCursor(st.ctx, st.sctx.RW)
		if err != nil {
			return err
		}
		var ok bool
		if seekFromNext {
			ok, err = cur.Seek(st.ctx, nextKey)
		} else {
			ok, err = cur.First(st.ctx)
		}
		if err != nil {
			_ = cur.Close()
			return err
		}
		if !ok {
			_ = cur.Close()
			break
		}

		pausedMidScan := false
		for ok {
			if err := st.ctx.Err(); err != nil {
				_ = cur.Close()
				return err
			}
			rk := cur.Key()
			rowBytes, err := cur.Value(st.ctx)
			if err != nil {
				_ = cur.Close()
				return err
			}
			vals, err := record.DecodeRow(rowBytes, schema, valsBuf[:0])
			if err != nil {
				_ = cur.Close()
				return err
			}
			valsBuf = vals

			estBytes := ftsDocMemOverhead
			for _, colIdx := range colIdxs {
				v := vals[colIdx]
				var add int64
				if v.IsToast() {
					ptr := v.Toast()
					if uint64(ptr.TotalByteLen) > uint64(st.maxValueBytes) {
						_ = cur.Close()
						return record.ErrValueTooLarge
					}
					add = int64(ptr.TotalByteLen)
				} else if !v.IsNull() && v.Type() == record.TypeText {
					add = int64(len(v.Text()))
				}
				if add > math.MaxInt64-estBytes {
					_ = cur.Close()
					return record.ErrValueTooLarge
				}
				estBytes += add
			}
			if len(batchDocs) > 0 && (len(batchDocs) >= ftsBackfillBatchCap || batchBytes+estBytes > softBatchLimit) {
				nextKey = rk
				seekFromNext = true
				pausedMidScan = true
				break
			}
			if err := st.mem.Reserve(estBytes); err != nil {
				if len(batchDocs) > 0 {
					nextKey = rk
					seekFromNext = true
					pausedMidScan = true
					break
				}
				_ = cur.Close()
				return err
			}

			fields := make([]string, len(colIdxs))
			for fi, colIdx := range colIdxs {
				v := vals[colIdx]
				if v.IsToast() {
					v, err = record.DetoastValue(st.ctx, st.sctx.RW, schema.Column(colIdx), v, st.maxValueBytes)
					if err != nil {
						st.mem.Release(estBytes)
						_ = cur.Close()
						return err
					}
				}
				if !v.IsNull() && v.Type() == record.TypeText {
					fields[fi] = strings.Clone(v.Text())
				}
			}

			docBytes := measureDocBytes(fields)
			if docBytes > estBytes {
				if err := st.mem.Reserve(docBytes - estBytes); err != nil {
					st.mem.Release(estBytes)
					if len(batchDocs) > 0 {
						nextKey = rk
						seekFromNext = true
						pausedMidScan = true
						break
					}
					_ = cur.Close()
					return err
				}
			} else if docBytes < estBytes {
				st.mem.Release(estBytes - docBytes)
			}
			batchBytes += docBytes
			batchDocs = append(batchDocs, ftsindex.Document{
				RowKey: rk,
				Fields: fields,
			})

			ok, err = cur.Next(st.ctx)
			if err != nil {
				_ = cur.Close()
				return err
			}
			if !ok {
				break
			}
			if rk == math.MaxInt64 {
				nextKey = rk
				seekFromNext = true
				pausedMidScan = true
				break
			}
			nextKey = rk + 1
			seekFromNext = true
		}
		_ = cur.Close()

		if len(batchDocs) > 0 {
			if err := ftsindex.FlushSegment(st.ctx, st.sctx.RW, manifestID, batchDocs, nil); err != nil {
				return err
			}
			if _, err := ftsindex.MaybeCompact(st.ctx, st.sctx.RW, manifestID); err != nil {
				return err
			}
			st.mem.Release(batchBytes)
			batchBytes = 0
			batchDocs = batchDocs[:0]
		}
		if !pausedMidScan {
			break
		}
	}
	return nil
}
