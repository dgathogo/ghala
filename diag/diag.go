// Package diag provides a read-only local diagnostic HTTP and Unix-socket server for live *ghala.DB instances.
package diag

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ghala.dev"
)

const (
	defaultMaxExplainBodyBytes int64       = 64 * 1024
	defaultSocketMode          fs.FileMode = 0o600
	defaultShutdownTimeout                 = 5 * time.Second
)

type config struct {
	maxExplainBodyBytes int64
	allowExplainAnalyze bool
	socketMode          fs.FileMode
}

func defaultConfig() config {
	return config{
		maxExplainBodyBytes: defaultMaxExplainBodyBytes,
		allowExplainAnalyze: true,
		socketMode:          defaultSocketMode,
	}
}

// Option configures NewHandler, StartUnix, and ListenUnix.
type Option interface {
	apply(*config)
}

type optionFunc func(*config)

func (f optionFunc) apply(c *config) {
	f(c)
}

// WithMaxExplainBodyBytes sets the maximum POST /explain request body size in bytes (default 64 KiB).
func WithMaxExplainBodyBytes(n int64) Option {
	return optionFunc(func(c *config) {
		if n > 0 {
			c.maxExplainBodyBytes = n
		}
	})
}

// WithAllowExplainAnalyze controls whether POST /explain permits {"analyze": true}
// and inline `explain analyze ...` execution (default true).
func WithAllowExplainAnalyze(allow bool) Option {
	return optionFunc(func(c *config) {
		c.allowExplainAnalyze = allow
	})
}

// WithSocketMode sets filesystem permissions applied to Unix domain sockets created by StartUnix (default 0600).
func WithSocketMode(mode fs.FileMode) Option {
	return optionFunc(func(c *config) {
		if perm := mode.Perm(); perm != 0 {
			c.socketMode = perm
		}
	})
}

type pagerStatsPayload struct {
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

type telemetryMetricPayload struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
	Kind  string `json:"kind"`
}

type statsResponse struct {
	PlanCacheHits    uint64                   `json:"plan_cache_hits"`
	PlanCacheMisses  uint64                   `json:"plan_cache_misses"`
	PlanCacheEntries int                      `json:"plan_cache_entries"`
	Pager            pagerStatsPayload        `json:"pager"`
	Telemetry        []telemetryMetricPayload `json:"telemetry"`
}

type telemetryResponse struct {
	Telemetry []telemetryMetricPayload `json:"telemetry"`
}

type readerPayload struct {
	ReaderID                 uint64 `json:"reader_id"`
	SnapshotLSN              uint64 `json:"snapshot_lsn"`
	AgeNs                    int64  `json:"age_ns"`
	BlockingCheckpointStage1 bool   `json:"blocking_checkpoint_stage1"`
	BlockingWALReset         bool   `json:"blocking_wal_reset"`
	Stack                    string `json:"stack,omitempty"`
}

type readersResponse struct {
	Readers []readerPayload `json:"readers"`
}

type slowQueryPayload struct {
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

type slowQueriesResponse struct {
	SlowQueries []slowQueryPayload `json:"slow_queries"`
}

type storageObjectPayload struct {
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

type storageResponse struct {
	Storage []storageObjectPayload `json:"storage"`
}

type explainRequest struct {
	Query   string `json:"query"`
	Analyze bool   `json:"analyze"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// NewHandler returns a strict read-only HTTP handler exposing live Ghala engine diagnostics.
func NewHandler(db *ghala.DB, opts ...Option) http.Handler {
	cfg := defaultConfig()
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&cfg)
		}
	}

	mux := http.NewServeMux()
	withDB := func(fn func(http.ResponseWriter, *http.Request, *ghala.DB)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			if db == nil {
				writeJSONError(w, http.StatusServiceUnavailable, "database is nil")
				return
			}
			if db.IsClosed() {
				writeJSONError(w, http.StatusServiceUnavailable, ghala.ErrClosed.Error())
				return
			}
			fn(w, r, db)
		}
	}

	mux.HandleFunc("GET /stats", withDB(func(w http.ResponseWriter, _ *http.Request, d *ghala.DB) {
		st := d.Stats()
		payload := statsResponse{
			PlanCacheHits:    st.PlanCacheHits,
			PlanCacheMisses:  st.PlanCacheMisses,
			PlanCacheEntries: st.PlanCacheEntries,
			Pager: pagerStatsPayload{
				CacheHits:            st.Pager.CacheHits,
				CacheMisses:          st.Pager.CacheMisses,
				CacheEvictions:       st.Pager.CacheEvictions,
				DirtySpills:          st.Pager.DirtySpills,
				InPlaceSlotReuses:    st.Pager.InPlaceSlotReuses,
				WALFramesWritten:     st.Pager.WALFramesWritten,
				WALFramesCommitted:   st.Pager.WALFramesCommitted,
				WALFramesReplayed:    st.Pager.WALFramesReplayed,
				BackgroundErrors:     st.Pager.BackgroundErrors,
				EncryptedPageWrites:  st.Pager.EncryptedPageWrites,
				WALSizeBytes:         st.Pager.WALSizeBytes,
				ActiveReaders:        st.Pager.ActiveReaders,
				PinnedFrames:         st.Pager.PinnedFrames,
				OldestReaderLSN:      st.Pager.OldestReaderLSN,
				OldestReaderAgeNs:    st.Pager.OldestReaderAge.Nanoseconds(),
				CheckpointsCompleted: st.Pager.CheckpointsCompleted,
				FreePagesAvailable:   st.Pager.FreePagesAvailable,
				FreePagesPending:     st.Pager.FreePagesPending,
			},
			Telemetry: makeTelemetryPayloads(st.Telemetry),
		}
		writeJSON(w, payload)
	}))

	mux.HandleFunc("GET /telemetry", withDB(func(w http.ResponseWriter, _ *http.Request, d *ghala.DB) {
		st := d.Stats()
		writeJSON(w, telemetryResponse{
			Telemetry: makeTelemetryPayloads(st.Telemetry),
		})
	}))

	mux.HandleFunc("GET /readers", withDB(func(w http.ResponseWriter, _ *http.Request, d *ghala.DB) {
		raw := d.ActiveReaders()
		out := make([]readerPayload, len(raw))
		for i, r := range raw {
			out[i] = readerPayload{
				ReaderID:                 r.ReaderID,
				SnapshotLSN:              r.SnapshotLSN,
				AgeNs:                    r.Age.Nanoseconds(),
				BlockingCheckpointStage1: r.BlockingCheckpointStage1,
				BlockingWALReset:         r.BlockingWALReset,
				Stack:                    r.Stack,
			}
		}
		writeJSON(w, readersResponse{Readers: out})
	}))

	mux.HandleFunc("GET /slow-queries", withDB(func(w http.ResponseWriter, _ *http.Request, d *ghala.DB) {
		raw := d.SlowQueries()
		out := make([]slowQueryPayload, len(raw))
		for i, sq := range raw {
			out[i] = slowQueryPayload{
				TimestampUTC:     sq.TimestampUTC.UTC().Format(time.RFC3339Nano),
				ActiveDurationNs: sq.ActiveDuration.Nanoseconds(),
				TotalLifetimeNs:  sq.TotalLifetime.Nanoseconds(),
				StmtKind:         sq.StmtKind,
				PlanCacheHit:     sq.PlanCacheHit,
				Rows:             sq.Rows,
				PagesRead:        sq.PagesRead,
				PeakWorkMemBytes: sq.PeakWorkMemBytes,
				ErrorCode:        sq.ErrorCode,
				Query:            sq.Query,
			}
		}
		writeJSON(w, slowQueriesResponse{SlowQueries: out})
	}))

	mux.HandleFunc("GET /storage", withDB(func(w http.ResponseWriter, r *http.Request, d *ghala.DB) {
		includeToast := true
		if rawFlag := r.URL.Query().Get("include_toast"); rawFlag != "" {
			parsed, perr := strconv.ParseBool(rawFlag)
			if perr != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid include_toast %q", rawFlag))
				return
			}
			includeToast = parsed
		}
		raw, err := d.StorageStats(r.Context(), ghala.WithIncludeToast(includeToast))
		if err != nil {
			writeMappedDBError(w, err)
			return
		}
		out := make([]storageObjectPayload, len(raw))
		for i, obj := range raw {
			item := storageObjectPayload{
				ObjectName:     obj.ObjectName,
				TableName:      obj.TableName,
				Kind:           obj.Kind,
				PageCount:      obj.PageCount,
				HasTreeMetrics: obj.HasTreeMetrics,
				Bytes:          obj.Bytes,
			}
			if obj.Kind != "toast" && obj.RootPageID != 0 {
				rp := obj.RootPageID
				item.RootPageID = &rp
			}
			if obj.HasTreeMetrics {
				lp := obj.LeafPages
				ip := obj.InteriorPages
				th := obj.TreeHeight
				fp := obj.ApproxFillPct
				item.LeafPages = &lp
				item.InteriorPages = &ip
				item.TreeHeight = &th
				item.ApproxFillPct = &fp
			}
			out[i] = item
		}
		writeJSON(w, storageResponse{Storage: out})
	}))

	mux.HandleFunc("POST /explain", withDB(func(w http.ResponseWriter, r *http.Request, d *ghala.DB) {
		r.Body = http.MaxBytesReader(w, r.Body, cfg.maxExplainBodyBytes)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "explain request body too large")
				return
			}
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		var req explainRequest
		if err := json.Unmarshal(body, &req, json.RejectUnknownMembers(true)); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(req.Query) == "" {
			writeJSONError(w, http.StatusBadRequest, "missing query")
			return
		}
		if req.Analyze && !cfg.allowExplainAnalyze {
			writeMappedDBError(w, fmt.Errorf("%w: explain analyze is disabled", ghala.ErrReadOnly))
			return
		}
		var explainOpts []ghala.ExplainOption
		if !cfg.allowExplainAnalyze {
			explainOpts = append(explainOpts, ghala.WithExplainAnalyze(false))
		} else if req.Analyze {
			explainOpts = append(explainOpts, ghala.WithExplainAnalyze(true))
		}
		rep, err := d.Explain(r.Context(), req.Query, explainOpts...)
		if err != nil {
			writeMappedDBError(w, err)
			return
		}
		writeJSON(w, rep)
	}))

	return mux
}

func makeTelemetryPayloads(metrics []ghala.Metric) []telemetryMetricPayload {
	out := make([]telemetryMetricPayload, len(metrics))
	for i, m := range metrics {
		out[i] = telemetryMetricPayload{
			Name:  m.Name,
			Value: m.Value,
			Kind:  string(m.Kind),
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
	_, _ = w.Write([]byte{'\n'})
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	b, err := json.Marshal(errorResponse{Error: msg})
	if err != nil {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(b)
	_, _ = w.Write([]byte{'\n'})
}

func writeMappedDBError(w http.ResponseWriter, err error) {
	synErr, isSyn := errors.AsType[*ghala.SyntaxError](err)
	semErr, isSem := errors.AsType[*ghala.SemanticError](err)
	switch {
	case (isSyn && synErr != nil), (isSem && semErr != nil), errors.Is(err, ghala.ErrInvalidArgument):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ghala.ErrUnimplemented):
		writeJSONError(w, http.StatusNotImplemented, err.Error())
	case errors.Is(err, ghala.ErrReadOnly):
		writeJSONError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ghala.ErrClosed),
		errors.Is(err, ghala.ErrMemoryLimitExceeded),
		errors.Is(err, ghala.ErrBufferPoolExhausted),
		errors.Is(err, ghala.ErrLocked):
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeJSONError(w, http.StatusRequestTimeout, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

// UnixServer hosts the read-only diagnostic HTTP handler over a local Unix domain socket.
type UnixServer struct {
	sockPath     string
	baseCtx      context.Context
	baseCancel   context.CancelFunc
	ln           net.Listener
	srv          *http.Server
	done         chan struct{}
	stopWatch    chan struct{}
	closeOnce    sync.Once
	closeErr     error
	serveErrMu   sync.Mutex
	serveErr     error
	newConnsMu   sync.Mutex
	newConns     map[net.Conn]struct{}
	shuttingDown bool
}

// StartUnix removes any stale socket at sockPath, binds the Unix socket, applies socket permissions
// (default 0600), and begins serving diagnostics in the background until ctx is canceled or Close is called.
func StartUnix(ctx context.Context, db *ghala.DB, sockPath string, opts ...Option) (*UnixServer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return nil, fmt.Errorf("%w: nil database", ghala.ErrInvalidArgument)
	}
	if strings.TrimSpace(sockPath) == "" {
		return nil, fmt.Errorf("%w: empty socket path", ghala.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cfg := defaultConfig()
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&cfg)
		}
	}

	if fi, err := os.Lstat(sockPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%w: refusing to overwrite non-socket path %q", ghala.ErrAlreadyExists, sockPath)
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		conn, derr := (&net.Dialer{}).DialContext(probeCtx, "unix", sockPath)
		cancel()
		if derr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("%w: diagnostic socket %q is already active", ghala.ErrAlreadyExists, sockPath)
		}
		if !errors.Is(derr, os.ErrNotExist) {
			if !errors.Is(derr, syscall.ECONNREFUSED) {
				return nil, derr
			}
			if rerr := os.Remove(sockPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return nil, rerr
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", sockPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sockPath, cfg.socketMode); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, err
	}

	handler := NewHandler(db, opts...)
	baseCtx, baseCancel := context.WithCancel(context.WithoutCancel(ctx))
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: defaultShutdownTimeout,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return baseCtx
		},
	}

	s := &UnixServer{
		sockPath:   sockPath,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		ln:         ln,
		srv:        httpSrv,
		done:       make(chan struct{}),
		stopWatch:  make(chan struct{}),
		newConns:   make(map[net.Conn]struct{}),
	}
	httpSrv.ConnState = func(c net.Conn, state http.ConnState) {
		s.newConnsMu.Lock()
		switch state {
		case http.StateNew:
			if s.shuttingDown {
				s.newConnsMu.Unlock()
				_ = c.Close()
				return
			}
			s.newConns[c] = struct{}{}
		default:
			delete(s.newConns, c)
		}
		s.newConnsMu.Unlock()
	}

	go func() {
		defer close(s.done)
		err := httpSrv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErrMu.Lock()
			s.serveErr = err
			s.serveErrMu.Unlock()
		}
	}()

	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-s.stopWatch:
		case <-s.done:
		}
	}()

	return s, nil
}

// ListenUnix binds sockPath and serves diagnostics synchronously until ctx is canceled or an error occurs.
func ListenUnix(ctx context.Context, db *ghala.DB, sockPath string, opts ...Option) error {
	srv, err := StartUnix(ctx, db, sockPath, opts...)
	if err != nil {
		return err
	}
	defer func() { _ = srv.Close() }()
	return srv.Wait()
}

// Path returns the filesystem path of the bound Unix domain socket.
func (s *UnixServer) Path() string {
	if s == nil {
		return ""
	}
	return s.sockPath
}

// Wait blocks until the Unix diagnostic server stops serving and returns any fatal serve error.
func (s *UnixServer) Wait() error {
	if s == nil {
		return nil
	}
	<-s.done
	s.serveErrMu.Lock()
	defer s.serveErrMu.Unlock()
	return s.serveErr
}

func (s *UnixServer) closeNewConns() {
	s.newConnsMu.Lock()
	s.shuttingDown = true
	toClose := make([]net.Conn, 0, len(s.newConns))
	for c := range s.newConns {
		toClose = append(toClose, c)
	}
	clear(s.newConns)
	s.newConnsMu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

// Close shuts down the server, waits for active handlers up to 5s, and releases the socket listener.
func (s *UnixServer) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		close(s.stopWatch)
		defer s.baseCancel()
		s.closeNewConns()
		shutCtx, cancel := context.WithTimeout(s.baseCtx, defaultShutdownTimeout)
		defer cancel()
		err := s.srv.Shutdown(shutCtx)
		if err != nil {
			s.baseCancel()
			_ = s.srv.Close()
		}
		<-s.done
		s.closeErr = err
	})
	return s.closeErr
}
