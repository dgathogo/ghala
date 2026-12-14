package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ghala.dev"
)

const (
	diagRequestTimeout   = 10 * time.Second
	maxDiagResponseBytes = 16 * 1024 * 1024
)

type diagClient struct {
	sockPath string
	http     *http.Client
}

func newDiagClient(sockPath string) *diagClient {
	return &diagClient{
		sockPath: sockPath,
		http: &http.Client{
			Timeout: diagRequestTimeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
				},
			},
		},
	}
}

func (c *diagClient) doJSON(ctx context.Context, method, path string, reqBody, dst any) error {
	if strings.TrimSpace(c.sockPath) == "" {
		return fmt.Errorf("%w: empty socket path", ghala.ErrInvalidArgument)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDiagResponseBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxDiagResponseBytes {
		return fmt.Errorf("diagnostic response from %s exceeds %d bytes", path, maxDiagResponseBytes)
	}

	if resp.StatusCode != http.StatusOK {
		var errPayload struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errPayload) == nil && errPayload.Error != "" {
			return fmt.Errorf("diag %s (%d): %s", path, resp.StatusCode, errPayload.Error)
		}
		return fmt.Errorf("diag %s returned HTTP %d", path, resp.StatusCode)
	}

	if dst == nil {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (c *diagClient) Stats(ctx context.Context) (ghala.Stats, error) {
	var raw struct {
		PlanCacheHits    uint64         `json:"plan_cache_hits"`
		PlanCacheMisses  uint64         `json:"plan_cache_misses"`
		PlanCacheEntries int            `json:"plan_cache_entries"`
		Pager            pagerStatsJSON `json:"pager"`
		Telemetry        []struct {
			Name  string `json:"name"`
			Value int64  `json:"value"`
			Kind  string `json:"kind"`
		} `json:"telemetry"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/stats", nil, &raw); err != nil {
		return ghala.Stats{}, err
	}
	metrics := make([]ghala.Metric, len(raw.Telemetry))
	for i, m := range raw.Telemetry {
		metrics[i] = ghala.Metric{
			Name:  m.Name,
			Value: m.Value,
			Kind:  ghala.MetricKind(m.Kind),
		}
	}
	return ghala.Stats{
		PlanCacheHits:    raw.PlanCacheHits,
		PlanCacheMisses:  raw.PlanCacheMisses,
		PlanCacheEntries: raw.PlanCacheEntries,
		Pager: ghala.PagerStats{
			CacheHits:            raw.Pager.CacheHits,
			CacheMisses:          raw.Pager.CacheMisses,
			CacheEvictions:       raw.Pager.CacheEvictions,
			DirtySpills:          raw.Pager.DirtySpills,
			InPlaceSlotReuses:    raw.Pager.InPlaceSlotReuses,
			WALFramesWritten:     raw.Pager.WALFramesWritten,
			WALFramesCommitted:   raw.Pager.WALFramesCommitted,
			WALFramesReplayed:    raw.Pager.WALFramesReplayed,
			BackgroundErrors:     raw.Pager.BackgroundErrors,
			EncryptedPageWrites:  raw.Pager.EncryptedPageWrites,
			WALSizeBytes:         raw.Pager.WALSizeBytes,
			ActiveReaders:        raw.Pager.ActiveReaders,
			PinnedFrames:         raw.Pager.PinnedFrames,
			OldestReaderLSN:      raw.Pager.OldestReaderLSN,
			OldestReaderAge:      time.Duration(raw.Pager.OldestReaderAgeNs) * time.Nanosecond,
			CheckpointsCompleted: raw.Pager.CheckpointsCompleted,
			FreePagesAvailable:   raw.Pager.FreePagesAvailable,
			FreePagesPending:     raw.Pager.FreePagesPending,
		},
		Telemetry: metrics,
	}, nil
}

func (c *diagClient) Storage(ctx context.Context, includeToast bool) ([]ghala.StorageObjectStats, error) {
	q := url.Values{}
	q.Set("include_toast", strconv.FormatBool(includeToast))
	var raw struct {
		Storage []struct {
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
		} `json:"storage"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/storage?"+q.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]ghala.StorageObjectStats, len(raw.Storage))
	for i, obj := range raw.Storage {
		item := ghala.StorageObjectStats{
			ObjectName:     obj.ObjectName,
			TableName:      obj.TableName,
			Kind:           obj.Kind,
			PageCount:      obj.PageCount,
			HasTreeMetrics: obj.HasTreeMetrics,
			Bytes:          obj.Bytes,
		}
		if obj.RootPageID != nil {
			item.RootPageID = *obj.RootPageID
		}
		if obj.LeafPages != nil {
			item.LeafPages = *obj.LeafPages
		}
		if obj.InteriorPages != nil {
			item.InteriorPages = *obj.InteriorPages
		}
		if obj.TreeHeight != nil {
			item.TreeHeight = *obj.TreeHeight
		}
		if obj.ApproxFillPct != nil {
			item.ApproxFillPct = *obj.ApproxFillPct
		}
		out[i] = item
	}
	return out, nil
}

func (c *diagClient) Readers(ctx context.Context) ([]ghala.ActiveReaderInfo, error) {
	var raw struct {
		Readers []struct {
			ReaderID                 uint64 `json:"reader_id"`
			SnapshotLSN              uint64 `json:"snapshot_lsn"`
			AgeNs                    int64  `json:"age_ns"`
			BlockingCheckpointStage1 bool   `json:"blocking_checkpoint_stage1"`
			BlockingWALReset         bool   `json:"blocking_wal_reset"`
			Stack                    string `json:"stack"`
		} `json:"readers"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/readers", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]ghala.ActiveReaderInfo, len(raw.Readers))
	for i, r := range raw.Readers {
		out[i] = ghala.ActiveReaderInfo{
			ReaderID:                 r.ReaderID,
			SnapshotLSN:              r.SnapshotLSN,
			Age:                      time.Duration(r.AgeNs) * time.Nanosecond,
			BlockingCheckpointStage1: r.BlockingCheckpointStage1,
			BlockingWALReset:         r.BlockingWALReset,
			Stack:                    r.Stack,
		}
	}
	return out, nil
}

func (c *diagClient) SlowQueries(ctx context.Context) ([]ghala.SlowQueryEntry, error) {
	var raw struct {
		SlowQueries []struct {
			TimestampUTC     string `json:"timestamp_utc"`
			ActiveDurationNs int64  `json:"active_duration_ns"`
			TotalLifetimeNs  int64  `json:"total_lifetime_ns"`
			StmtKind         string `json:"stmt_kind"`
			PlanCacheHit     bool   `json:"plan_cache_hit"`
			Rows             int64  `json:"rows"`
			PagesRead        int64  `json:"pages_read"`
			PeakWorkMemBytes int64  `json:"peak_work_mem_bytes"`
			ErrorCode        string `json:"error_code"`
			Query            string `json:"query"`
		} `json:"slow_queries"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/slow-queries", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]ghala.SlowQueryEntry, len(raw.SlowQueries))
	for i, sq := range raw.SlowQueries {
		ts, err := time.Parse(time.RFC3339Nano, sq.TimestampUTC)
		if err != nil {
			return nil, fmt.Errorf("invalid slow query timestamp %q: %w", sq.TimestampUTC, err)
		}
		out[i] = ghala.SlowQueryEntry{
			TimestampUTC:     ts,
			ActiveDuration:   time.Duration(sq.ActiveDurationNs) * time.Nanosecond,
			TotalLifetime:    time.Duration(sq.TotalLifetimeNs) * time.Nanosecond,
			StmtKind:         sq.StmtKind,
			PlanCacheHit:     sq.PlanCacheHit,
			Rows:             sq.Rows,
			PagesRead:        sq.PagesRead,
			PeakWorkMemBytes: sq.PeakWorkMemBytes,
			ErrorCode:        sq.ErrorCode,
			Query:            sq.Query,
		}
	}
	return out, nil
}

func (c *diagClient) Explain(ctx context.Context, query string, analyze bool) (*ghala.ExplainReport, error) {
	req := struct {
		Query   string `json:"query"`
		Analyze bool   `json:"analyze"`
	}{
		Query:   query,
		Analyze: analyze,
	}
	var rep ghala.ExplainReport
	if err := c.doJSON(ctx, http.MethodPost, "/explain", req, &rep); err != nil {
		return nil, err
	}
	return &rep, nil
}
