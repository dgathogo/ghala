package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
)

type statsJSON struct {
	PlanCacheHits    uint64               `json:"plan_cache_hits"`
	PlanCacheMisses  uint64               `json:"plan_cache_misses"`
	PlanCacheEntries int                  `json:"plan_cache_entries"`
	Pager            pagerStatsJSON       `json:"pager"`
	Telemetry        []metricJSON         `json:"telemetry"`
	Storage          *[]storageObjectJSON `json:"storage,omitzero"`
}

type storageObjectJSON struct {
	ObjectName     string   `json:"object_name"`
	TableName      string   `json:"table_name"`
	Kind           string   `json:"kind"`
	RootPageID     *uint32  `json:"root_page_id"`
	PageCount      int      `json:"page_count"`
	LeafPages      *int     `json:"leaf_pages"`
	InteriorPages  *int     `json:"interior_pages"`
	TreeHeight     *int     `json:"tree_height"`
	ApproxFillPct  *float64 `json:"approx_fill_pct"`
	HasTreeMetrics bool     `json:"has_tree_metrics"`
	Bytes          int64    `json:"bytes"`
}

type pagerStatsJSON struct {
	CacheHits            uint64 `json:"cache_hits"`
	CacheMisses          uint64 `json:"cache_misses"`
	CacheEvictions       uint64 `json:"cache_evictions"`
	DirtySpills          uint64 `json:"dirty_spills"`
	InPlaceSlotReuses    uint64 `json:"in_place_slot_reuses"`
	WALFramesWritten     uint64 `json:"wal_frames_written"`
	WALFramesCommitted   uint64 `json:"wal_frames_committed"`
	WALFramesReplayed    uint64 `json:"wal_frames_replayed"`
	BackgroundErrors     uint64 `json:"background_errors"`
	EncryptedPageWrites  uint64 `json:"encrypted_page_writes"`
	WALSizeBytes         int64  `json:"wal_size_bytes"`
	ActiveReaders        int64  `json:"active_readers"`
	PinnedFrames         int64  `json:"pinned_frames"`
	OldestReaderLSN      uint64 `json:"oldest_reader_lsn"`
	OldestReaderAgeNs    int64  `json:"oldest_reader_age_ns"`
	CheckpointsCompleted uint64 `json:"checkpoints_completed"`
	FreePagesAvailable   uint32 `json:"free_pages_available"`
	FreePagesPending     uint32 `json:"free_pages_pending"`
}

type metricJSON struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
	Kind  string `json:"kind"`
}

type verifyReportJSON struct {
	TotalPages          uint32 `json:"total_pages"`
	FreePages           int    `json:"free_pages"`
	TablePages          int    `json:"table_pages"`
	IndexPages          int    `json:"index_pages"`
	ToastPages          int    `json:"toast_pages"`
	SchemaPages         int    `json:"schema_pages"`
	TextIndexPages      int    `json:"text_index_pages"`
	VerifiedTables      int    `json:"verified_tables"`
	VerifiedIndexes     int    `json:"verified_indexes"`
	VerifiedTextIndexes int    `json:"verified_text_indexes"`
}

type readerJSON struct {
	ReaderID                 uint64 `json:"reader_id"`
	SnapshotLSN              uint64 `json:"snapshot_lsn"`
	AgeNs                    int64  `json:"age_ns"`
	BlockingCheckpointStage1 bool   `json:"blocking_checkpoint_stage1"`
	BlockingWALReset         bool   `json:"blocking_wal_reset"`
	Stack                    string `json:"stack,omitempty"`
}

type slowQueryJSON struct {
	TimestampUTC     string `json:"timestamp_utc"`
	ActiveDurationNs int64  `json:"active_duration_ns"`
	TotalLifetimeNs  int64  `json:"total_lifetime_ns"`
	StmtKind         string `json:"stmt_kind"`
	PlanCacheHit     bool   `json:"plan_cache_hit"`
	Rows             int64  `json:"rows"`
	PagesRead        int64  `json:"pages_read"`
	PeakWorkMemBytes int64  `json:"peak_work_mem_bytes"`
	ErrorCode        string `json:"error_code,omitempty"`
	Query            string `json:"query"`
}

func marshalJSONValue(v any, pretty bool) ([]byte, error) {
	if pretty {
		return json.Marshal(v, jsontext.WithIndent("  "))
	}
	return json.Marshal(v)
}

func writeJSONValue(w io.Writer, v any, pretty bool) error {
	b, err := marshalJSONValue(v, pretty)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}
