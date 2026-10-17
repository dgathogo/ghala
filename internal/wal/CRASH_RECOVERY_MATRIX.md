# ZenithDB Crash Recovery Matrix

This document defines the formal crash recovery matrix for ZenithDB across the 4 core storage components (`Catalog`, `WAL`, `Heap Slotted Pages`, and `Secondary Indexes`) under each transaction lifecycle state.

---

## Recovery Matrix

| Component | Committed State | Rolled Back State | Torn / Corrupted Frame | Uncommitted at Crash |
|:---|:---|:---|:---|:---|
| **Catalog Metadata** (Pages 2–6) | Replayed from WAL to disk via Redo pass; schema versions & monotonic type watermarks match committed DDL | N/A (DDL auto-commits prior to execution; DDL is never rolled back) | Truncated at first invalid frame; prior committed frames replayed safely | Ignored during WAL analysis; disk pages retain last committed checkpoint |
| **Write-Ahead Log (WAL)** | Contains Page Write frames + trailing Commit Mark (wal.FrameTypeCommitMark) | Contains Page Write frames + Abort Mark (wal.FrameTypeAbortMark) | CRC32 mismatch or truncated header detected; truncated cleanly | Discarded during Redo pass (no Commit Mark found in Pass 1) |
| **Heap Pages (Slotted Rows)** | Persisted to disk via buffer pool; reloaded into table data via heap chain on startup | Uncommitted slotted mutations reversed in-place via RowUndo replay; uncommitted pages pinned during tx | Truncated at WAL level; pages remain at last committed LSN | Slotted pages retain prior state; uncommitted LSN frames never applied |
| **Secondary Indexes** | B+Tree leaf and interior pages persisted to disk; replayed during Redo pass | Index deletions/updates maintained synchronously or rolled back via undo; uncommitted frames never replay | Truncated at WAL level; pages remain at last committed LSN | Slotted B+Tree pages retain prior state; uncommitted LSN frames never applied |

---

## Invariant Guarantees
1. **Analysis Pass (Pass 1)**: `wal.AnalyzeWAL` identifies all committed TxIDs before any page writes occur. Uncommitted or aborted TxIDs are never written to disk pages.
2. **Idempotent Redo (Pass 2)**: Replay compares frame LSN with `diskLSN`. If `diskLSN >= frame.LSN()`, replay is safely skipped.
3. **No Phantom Re-use**: Dropped types write persistent tombstones; the watermark monotonically increases past dropped IDs even across crashes.
4. **Crash Safety for Torn Frames**: Any partial write at EOF terminates analysis; the WAL is truncated at the clean boundary without data corruption.
