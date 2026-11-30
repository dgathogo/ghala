# ZenithDB Crash Recovery Matrix

How each storage component behaves across the transaction lifecycle and a crash.
Recovery is WAL **redo-only**: `wal.AnalyzeWAL` (Pass 1) collects the committed
transaction IDs, then `wal.Redo` (Pass 2) replays committed Page Write frames;
uncommitted transactions are discarded; staged writes become visible only on
commit.

---

## Recovery Matrix

| Component | Committed | Rolled back | Torn / corrupted frame | Uncommitted at crash |
|:---|:---|:---|:---|:---|
| **Catalog metadata** (pages 2–6) | Replayed from the WAL into the base file by the redo pass; schema and type watermarks match the committed DDL | N/A — DDL auto-commits before it runs and is never rolled back | Analysis stops at the first invalid frame; earlier committed frames replay safely | Ignored by analysis; the base file keeps the last committed checkpoint |
| **Write-ahead log** | Page Write frames + a trailing Commit Mark (`FrameTypeCommitMark`) | Page Write frames + an Abort Mark (`FrameTypeAbortMark`) | CRC32 mismatch or a short header stops analysis; the log is truncated at that offset | Discarded — no Commit Mark, so the TxID is never in the committed set |
| **Heap pages (slotted rows)** | Applied from the workspace at commit, framed, and persisted through the buffer pool; reloaded via the heap chain on startup | The workspace is discarded — nothing was applied to pages, so there is nothing to undo | Analysis stops at the first bad frame; pages keep their last committed LSN | Never reached the pages: uncommitted rows live only in the workspace, and their frames are not replayed |
| **Secondary indexes** | B+Tree pages applied and framed with the heap at commit; reloaded by walking each chain at startup | Staged index keys live in the workspace overlay and are discarded with it | Analysis stops at the first bad frame; pages keep their last committed LSN | Never reached the pages — staged keys are not applied until commit |

---

## Invariants

1. **Analysis (Pass 1)** — `wal.AnalyzeWAL` scans the log, verifies each frame's
   CRC32, and collects the TxIDs that carry a Commit Mark. A corrupt or torn
   frame stops the scan and records the truncation offset; the file is truncated
   there before replay.
2. **Redo (Pass 2)** — `wal.Redo` replays a Page Write frame only if its TxID was
   committed in Pass 1 **and** its LSN is strictly greater than the target page's
   embedded Page LSN (a newer on-disk page is never overwritten). Uncommitted and
   aborted frames are dropped.
3. **Staged writes** — DML mutates pages only at commit, under the exclusive
   reader gate; a rollback discards the workspace, so uncommitted data never
   reaches a page. A commit mark that fails *after* the apply reverts the applied
   pages (burst-scoped undo + index rebuilds).
4. **No phantom reuse** — a dropped type writes a persistent tombstone in
   `sys_types`, so its TypeID is never reused; dropped DDL pages go to the orphan
   registry and are swept at the next checkpoint.
5. **Clean recovery** — after replay the engine restores user tables and index
   trees; when replay actually ran, the WAL is non-empty, the file is newly
   initialized, or `Header0` was reconciled, it runs a startup checkpoint and
   clears the log (skipping the redundant checkpoint/sync when reopening an
   already-clean database). The frame sequence continues from the checkpoint
   watermark, so page stamps stay comparable across sessions.
6. **Atomic create-table-from-CSV** — `create table … from_csv/from_text` frames
   the table's bootstrap page, its data pages, and the table's catalog pages under
   one TxID, then writes a single Commit Mark. Recovery applies all of them
   together or none, so a crash never leaves a table that exists without its rows
   (or rows without their table).
7. **Overflow chains are framed with their row** — a row too large for a heap
   slot is split across `PageTypeOverflow` pages. The insert/update frames the
   heap page and every overflow page it allocated under the same TxID, so replay
   never restores a v4 slot header whose chain is missing. Overflow pages are
   tracked by `Table.OverflowPageIDs` for the orphan sweep, the checkpointer,
   and the close-time flush, so a live chain is never reclaimed as an orphan;
   when an updating or deleting transaction commits cleanly, its superseded
   overflow page IDs are removed from `Table.OverflowPageIDs` and queued in
   the orphan registry for checkpoint reclamation.
