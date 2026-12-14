package ghala

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/driver"
	"ghala.dev/internal/pager"
)

// DB is the primary handle to an open Ghala database.
type DB struct {
	eng    *db.Engine
	closed atomic.Bool
	sqlMu  sync.Mutex
	sqlDB  *sql.DB
}

// Session tracks persistent `let` bindings and interactive transactions across Execute calls.
type Session struct {
	s *db.Session
}

// ReadTx is a non-blocking MVCC snapshot read transaction.
type ReadTx struct {
	tx *db.ReadTx
}

// WriteTx is a serialized read-write database transaction.
type WriteTx struct {
	tx *db.WriteTx
}

// Stmt is a prepared PRQL statement bound to a DB.
type Stmt struct {
	ps *db.PreparedStmt
}

// Open opens or creates a database at path (or ":memory:" for an isolated in-memory database).
func Open(path string, opts ...Option) (*DB, error) {
	return OpenWithContext(context.Background(), path, opts...)
}

// OpenWithContext opens or creates a database at path using ctx.
func OpenWithContext(ctx context.Context, path string, opts ...Option) (*DB, error) {
	cfg, err := buildDBOptions(opts)
	defer clear(cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}
	eng, err := db.Open(ctx, path, cfg)
	if err != nil {
		return nil, mapError(err)
	}
	return &DB{eng: eng}, nil
}

// OpenReaderAt opens a read-only database backed by r with byte length size.
func OpenReaderAt(ctx context.Context, r io.ReaderAt, size int64, opts ...Option) (*DB, error) {
	cfg, err := buildDBOptions(opts)
	defer clear(cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}
	eng, err := db.OpenReaderAt(ctx, r, size, cfg)
	if err != nil {
		return nil, mapError(err)
	}
	return &DB{eng: eng}, nil
}

// OpenSQL opens a database/sql handle at path (with optional DSN query parameters and Option overrides).
func OpenSQL(path string, opts ...Option) (*sql.DB, error) {
	cleanPath, cfg, err := driver.ParseDSN(path)
	defer func() { clear(cfg.EncryptionKey) }()
	if err != nil {
		return nil, mapError(err)
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		prevKey := cfg.EncryptionKey
		if err := opt.apply(&cfg); err != nil {
			clear(prevKey)
			return nil, err
		}
		if len(prevKey) > 0 && (len(cfg.EncryptionKey) == 0 || &prevKey[0] != &cfg.EncryptionKey[0]) {
			clear(prevKey)
		}
	}
	eng, err := db.Open(context.Background(), cleanPath, cfg)
	if err != nil {
		return nil, mapError(err)
	}
	return sql.OpenDB(driver.NewEngineConnector(eng, true)), nil
}

// SQLDB returns a shared *sql.DB adapter backed by d without transferring ownership of d.
// The returned *sql.DB is lazily initialized once and closed automatically when d.Close() runs.
func (d *DB) SQLDB() *sql.DB {
	if d == nil {
		return nil
	}
	d.sqlMu.Lock()
	defer d.sqlMu.Unlock()
	if d.eng == nil || d.closed.Load() {
		sdb := sql.OpenDB(driver.NewEngineConnector(nil, false))
		_ = sdb.Close()
		return sdb
	}
	if d.sqlDB != nil {
		return d.sqlDB
	}
	d.sqlDB = sql.OpenDB(driver.NewEngineConnector(d.eng, false))
	return d.sqlDB
}

// VerifyFile opens path read-only and performs full-page-accounting structural verification,
// returning any partial VerifyReport counts collected before an error.
func VerifyFile(ctx context.Context, path string, opts ...Option) (VerifyReport, error) {
	cfg, err := buildDBOptions(opts)
	defer clear(cfg.EncryptionKey)
	if err != nil {
		return VerifyReport{}, err
	}
	rep, err := db.VerifyFile(ctx, path, cfg)
	if err != nil {
		return convertVerifyReport(rep), mapError(err)
	}
	return convertVerifyReport(rep), nil
}

func (d *DB) checkOpen() error {
	if d == nil || d.eng == nil || d.closed.Load() {
		return ErrClosed
	}
	return nil
}

func translateArgs(args []any) []any {
	for i, arg := range args {
		switch v := arg.(type) {
		case NamedParam, *NamedParam:
			out := make([]any, len(args))
			copy(out[:i], args[:i])
			for j := i; j < len(args); j++ {
				switch a := args[j].(type) {
				case NamedParam:
					out[j] = db.NamedParam{Name: a.Name, Value: a.Value}
				case *NamedParam:
					if a != nil {
						out[j] = db.NamedParam{Name: a.Name, Value: a.Value}
					}
				default:
					out[j] = args[j]
				}
			}
			_ = v
			return out
		}
	}
	return args
}

// Exec executes one or more PRQL statements autocommitted.
func (d *DB) Exec(ctx context.Context, prql string, args ...any) (ExecResult, error) {
	if err := d.checkOpen(); err != nil {
		return ExecResult{}, err
	}
	res, err := d.eng.Exec(ctx, prql, translateArgs(args)...)
	return convertExecResult(res), mapError(err)
}

// Query executes a row-producing PRQL query autocommitted.
func (d *DB) Query(ctx context.Context, prql string, args ...any) (*Rows, error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	rows, err := d.eng.Query(ctx, prql, translateArgs(args)...)
	if err != nil {
		return nil, mapError(err)
	}
	return &Rows{rows: rows}, nil
}

// QueryRow executes a row-producing PRQL query expected to return at most one row.
func (d *DB) QueryRow(ctx context.Context, prql string, args ...any) *Row {
	rows, err := d.Query(ctx, prql, args...)
	return &Row{rows: rows, err: err}
}

// Prepare compiles and binds prql to d for repeated execution.
func (d *DB) Prepare(ctx context.Context, prql string) (*Stmt, error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	ps, err := d.eng.Prepare(ctx, prql)
	if err != nil {
		return nil, mapError(err)
	}
	return &Stmt{ps: ps}, nil
}

// NewSession creates a stateful session tracking `let` bindings and interactive transactions.
func (d *DB) NewSession() *Session {
	if err := d.checkOpen(); err != nil {
		return &Session{}
	}
	return &Session{s: d.eng.NewSession()}
}

// BeginRead starts a non-blocking MVCC read-only snapshot transaction.
func (d *DB) BeginRead(ctx context.Context) (*ReadTx, error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	rtx, err := d.eng.BeginRead(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return &ReadTx{tx: rtx}, nil
}

// View executes fn inside a managed read-only snapshot transaction.
func (d *DB) View(ctx context.Context, fn func(*ReadTx) error) error {
	if err := d.checkOpen(); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("%w: nil View callback", ErrInvalidArgument)
	}
	return mapError(d.eng.View(ctx, func(rtx *db.ReadTx) error {
		return fn(&ReadTx{tx: rtx})
	}))
}

// BeginWrite starts an explicit serialized read-write transaction.
func (d *DB) BeginWrite(ctx context.Context) (*WriteTx, error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	wtx, err := d.eng.BeginWrite(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return &WriteTx{tx: wtx}, nil
}

// Update executes fn inside a group-commit-eligible write transaction.
func (d *DB) Update(ctx context.Context, fn func(*WriteTx) error) error {
	if err := d.checkOpen(); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("%w: nil Update callback", ErrInvalidArgument)
	}
	return mapError(d.eng.Update(ctx, func(wtx *db.WriteTx) error {
		return fn(&WriteTx{tx: wtx})
	}))
}

// Checkpoint flushes committed WAL frames to the base database file.
func (d *DB) Checkpoint(ctx context.Context, mode CheckpointMode) (CheckpointResult, error) {
	if err := d.checkOpen(); err != nil {
		return CheckpointResult{}, err
	}
	if !mode.Valid() {
		return CheckpointResult{}, fmt.Errorf("%w: invalid checkpoint mode %d", ErrInvalidArgument, mode)
	}
	res, err := d.eng.Checkpoint(ctx, pager.CheckpointMode(mode))
	if err != nil {
		return CheckpointResult{}, mapError(err)
	}
	return CheckpointResult{
		Mode:               CheckpointMode(res.Mode),
		SafeCommitLSN:      res.SafeCommitLSN,
		PagesCheckpointed:  res.PagesCheckpointed,
		WALReset:           res.WALReset,
		WALGeneration:      res.WALGeneration,
		WALSizeBytes:       res.WALSizeBytes,
		BlockedByReaderLSN: res.BlockedByReaderLSN,
		WALResetBytes:      res.WALResetBytes,
		SyncDuration:       res.SyncDuration,
	}, nil
}

// Backup writes an online consistent snapshot of the database to dstPath.
func (d *DB) Backup(ctx context.Context, dstPath string) error {
	if err := d.checkOpen(); err != nil {
		return err
	}
	return mapError(d.eng.Backup(ctx, dstPath))
}

// Vacuum online-compacts the database, reclaims unused pages, compacts FTS segments,
// rotates encryption salts, and bumps SchemaEpoch without blocking concurrent readers.
func (d *DB) Vacuum(ctx context.Context) error {
	if err := d.checkOpen(); err != nil {
		return err
	}
	return mapError(d.eng.Vacuum(ctx))
}

// Dump streams a deterministic, valid PRQL representation of schema and table data
// from a single non-blocking ReadTx snapshot in O(batch) memory.
func (d *DB) Dump(ctx context.Context, w io.Writer) error {
	if err := d.checkOpen(); err != nil {
		return err
	}
	return mapError(d.eng.Dump(ctx, w))
}

// DumpSchema streams deterministic, valid PRQL schema DDL statements from a
// single non-blocking ReadTx snapshot in O(schema) time and memory.
func (d *DB) DumpSchema(ctx context.Context, w io.Writer) error {
	if err := d.checkOpen(); err != nil {
		return err
	}
	return mapError(d.eng.DumpSchema(ctx, w))
}

// Restore executes a logical PRQL stream from r atomically inside a single WriteTx
// using O(statement) streaming memory.
func (d *DB) Restore(ctx context.Context, r io.Reader) error {
	if err := d.checkOpen(); err != nil {
		return err
	}
	return mapError(d.eng.Restore(ctx, r))
}

// Verify performs full-page-accounting structural verification of the database,
// returning any partial VerifyReport counts collected before an error.
func (d *DB) Verify(ctx context.Context) (VerifyReport, error) {
	if err := d.checkOpen(); err != nil {
		return VerifyReport{}, err
	}
	rep, err := d.eng.Verify(ctx, db.VerifyOptions{})
	if err != nil {
		return convertVerifyReport(rep), mapError(err)
	}
	return convertVerifyReport(rep), nil
}

// Stats returns live storage, plan-cache, and engine telemetry statistics.
func (d *DB) Stats() Stats {
	if d == nil || d.eng == nil || d.closed.Load() {
		return Stats{}
	}
	return convertStats(d.eng.Stats())
}

// ActiveReaderInfo describes one currently open ReadTx pinning a WAL snapshot.
type ActiveReaderInfo struct {
	ReaderID                 uint64
	SnapshotLSN              uint64
	Age                      time.Duration
	BlockingCheckpointStage1 bool
	BlockingWALReset         bool
	Stack                    string
}

// ActiveReaders returns metadata for every open ReadTx in oldest-to-newest order,
// or nil if closed or no snapshot readers are active.
func (d *DB) ActiveReaders() []ActiveReaderInfo {
	if d == nil || d.eng == nil || d.closed.Load() {
		return nil
	}
	raw := d.eng.ActiveReaders()
	if len(raw) == 0 {
		return nil
	}
	out := make([]ActiveReaderInfo, len(raw))
	for i, r := range raw {
		out[i] = ActiveReaderInfo{
			ReaderID:                 r.ReaderID,
			SnapshotLSN:              r.SnapshotLSN,
			Age:                      r.Age,
			BlockingCheckpointStage1: r.BlockingCheckpointStage1,
			BlockingWALReset:         r.BlockingWALReset,
			Stack:                    r.Stack,
		}
	}
	return out
}

// SlowQueryEntry summarizes one captured slow or errored statement from the slow-query ring buffer.
type SlowQueryEntry struct {
	TimestampUTC     time.Time
	ActiveDuration   time.Duration
	TotalLifetime    time.Duration
	StmtKind         string
	PlanCacheHit     bool
	Rows             int64
	PagesRead        int64
	PeakWorkMemBytes int64
	ErrorCode        string
	Query            string
}

// SlowQueries returns captured slow or errored statements in chronological order,
// or nil if closed, disabled, or empty.
func (d *DB) SlowQueries() []SlowQueryEntry {
	if d == nil || d.eng == nil || d.closed.Load() {
		return nil
	}
	raw := d.eng.SlowQueries()
	if len(raw) == 0 {
		return nil
	}
	out := make([]SlowQueryEntry, len(raw))
	for i, sq := range raw {
		out[i] = SlowQueryEntry{
			TimestampUTC:     sq.TimestampUTC,
			ActiveDuration:   sq.ActiveDuration,
			TotalLifetime:    sq.TotalLifetime,
			StmtKind:         sq.StmtKind,
			PlanCacheHit:     sq.PlanCacheHit,
			Rows:             sq.Rows,
			PagesRead:        sq.PagesRead,
			PeakWorkMemBytes: sq.PeakWorkMemBytes,
			ErrorCode:        sq.ErrorCode,
			Query:            sq.Query,
		}
	}
	return out
}

// StorageObjectStats describes per-object page and fill utilization returned by DB.StorageStats.
type StorageObjectStats struct {
	ObjectName     string
	TableName      string
	Kind           string
	RootPageID     uint32
	PageCount      int
	LeafPages      int
	InteriorPages  int
	TreeHeight     int
	ApproxFillPct  float64
	HasTreeMetrics bool
	Bytes          int64
}

// StorageStatsOption configures (*DB).StorageStats.
type StorageStatsOption interface {
	apply(*db.StorageStatsOptions)
}

type storageStatsOptionFunc func(*db.StorageStatsOptions)

func (f storageStatsOptionFunc) apply(o *db.StorageStatsOptions) {
	f(o)
}

// WithIncludeToast controls whether DB.StorageStats scans column TOAST pointers for per-table toast rollups.
func WithIncludeToast(include bool) StorageStatsOption {
	return storageStatsOptionFunc(func(o *db.StorageStatsOptions) {
		o.IncludeToast = include
	})
}

// StorageStats returns per-object page counts and fill metrics from a consistent read snapshot.
func (d *DB) StorageStats(ctx context.Context, opts ...StorageStatsOption) ([]StorageObjectStats, error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	cfg := db.StorageStatsOptions{IncludeToast: true}
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&cfg)
		}
	}
	raw, err := d.eng.StorageStats(ctx, cfg)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]StorageObjectStats, len(raw))
	for i, s := range raw {
		out[i] = StorageObjectStats{
			ObjectName:     s.ObjectName,
			TableName:      s.TableName,
			Kind:           s.Kind,
			RootPageID:     uint32(s.RootPageID),
			PageCount:      s.PageCount,
			LeafPages:      s.LeafPages,
			InteriorPages:  s.InteriorPages,
			TreeHeight:     s.TreeHeight,
			ApproxFillPct:  s.ApproxFillPct,
			HasTreeMetrics: s.HasTreeMetrics,
			Bytes:          s.Bytes,
		}
	}
	return out, nil
}

// ExplainOption configures (*DB).Explain.
type ExplainOption interface {
	apply(*db.ExplainOptions)
}

type explainOptionFunc func(*db.ExplainOptions)

func (f explainOptionFunc) apply(o *db.ExplainOptions) {
	f(o)
}

// WithExplainAnalyze executes the query during Explain to populate runtime operator metrics.
func WithExplainAnalyze(analyze bool) ExplainOption {
	return explainOptionFunc(func(o *db.ExplainOptions) {
		o.Analyze = analyze
	})
}

// WithExplainAllowAnalyze controls whether Explain permits executing runtime analyze pipelines.
func WithExplainAllowAnalyze(allow bool) ExplainOption {
	return explainOptionFunc(func(o *db.ExplainOptions) {
		o.DisallowAnalyze = !allow
	})
}

// WithExplainArgs binds positional or NamedParam values when planning or executing Explain.
func WithExplainArgs(args ...any) ExplainOption {
	return explainOptionFunc(func(o *db.ExplainOptions) {
		o.Args = args
	})
}

// ExplainOperatorStats holds per-operator execution counters returned by DB.Explain.
type ExplainOperatorStats struct {
	RowsIn       int64
	RowsOut      int64
	ChunksOut    int64
	PagesRead    int64
	AllocBytes   int64
	PeakMemBytes int64
	Duration     time.Duration
}

type explainOperatorStatsJSON struct {
	RowsIn       int64 `json:"rows_in"`
	RowsOut      int64 `json:"rows_out"`
	ChunksOut    int64 `json:"chunks_out"`
	PagesRead    int64 `json:"pages_read"`
	AllocBytes   int64 `json:"alloc_bytes"`
	PeakMemBytes int64 `json:"peak_mem_bytes"`
	DurationNs   int64 `json:"duration_ns"`
}

// MarshalJSON encodes s with Duration serialized as integer nanoseconds (`duration_ns`).
func (s ExplainOperatorStats) MarshalJSON() ([]byte, error) {
	return json.Marshal(explainOperatorStatsJSON{
		RowsIn:       s.RowsIn,
		RowsOut:      s.RowsOut,
		ChunksOut:    s.ChunksOut,
		PagesRead:    s.PagesRead,
		AllocBytes:   s.AllocBytes,
		PeakMemBytes: s.PeakMemBytes,
		DurationNs:   s.Duration.Nanoseconds(),
	})
}

// UnmarshalJSON decodes s, reading `duration_ns` into Duration.
func (s *ExplainOperatorStats) UnmarshalJSON(data []byte) error {
	var raw explainOperatorStatsJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = ExplainOperatorStats{
		RowsIn:       raw.RowsIn,
		RowsOut:      raw.RowsOut,
		ChunksOut:    raw.ChunksOut,
		PagesRead:    raw.PagesRead,
		AllocBytes:   raw.AllocBytes,
		PeakMemBytes: raw.PeakMemBytes,
		Duration:     time.Duration(raw.DurationNs) * time.Nanosecond,
	}
	return nil
}

// ExplainNode describes one operator node in the physical plan returned by DB.Explain.
type ExplainNode struct {
	Name     string                `json:"name"`
	Detail   string                `json:"detail,omitempty"`
	Children []ExplainNode         `json:"children,omitempty"`
	Stats    *ExplainOperatorStats `json:"stats,omitempty"`
}

// ExplainReport summarizes the structured plan and resource metrics produced by DB.Explain.
type ExplainReport struct {
	Plan              ExplainNode
	Text              string
	Analyze           bool
	PlanCacheHit      bool
	CompileDuration   time.Duration
	WorkMemLimitBytes int64
	WorkMemPeakBytes  int64
}

type explainReportJSON struct {
	Plan              ExplainNode `json:"plan"`
	Text              string      `json:"text"`
	Analyze           bool        `json:"analyze"`
	PlanCacheHit      bool        `json:"plan_cache_hit"`
	CompileDurationNs int64       `json:"compile_duration_ns"`
	WorkMemLimitBytes int64       `json:"work_mem_limit_bytes"`
	WorkMemPeakBytes  int64       `json:"work_mem_peak_bytes"`
}

// MarshalJSON encodes r with CompileDuration serialized as integer nanoseconds (`compile_duration_ns`).
func (r ExplainReport) MarshalJSON() ([]byte, error) {
	return json.Marshal(explainReportJSON{
		Plan:              r.Plan,
		Text:              r.Text,
		Analyze:           r.Analyze,
		PlanCacheHit:      r.PlanCacheHit,
		CompileDurationNs: r.CompileDuration.Nanoseconds(),
		WorkMemLimitBytes: r.WorkMemLimitBytes,
		WorkMemPeakBytes:  r.WorkMemPeakBytes,
	})
}

// UnmarshalJSON decodes r, reading `compile_duration_ns` into CompileDuration.
func (r *ExplainReport) UnmarshalJSON(data []byte) error {
	var raw explainReportJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = ExplainReport{
		Plan:              raw.Plan,
		Text:              raw.Text,
		Analyze:           raw.Analyze,
		PlanCacheHit:      raw.PlanCacheHit,
		CompileDuration:   time.Duration(raw.CompileDurationNs) * time.Nanosecond,
		WorkMemLimitBytes: raw.WorkMemLimitBytes,
		WorkMemPeakBytes:  raw.WorkMemPeakBytes,
	}
	return nil
}

// Explain compiles a single PRQL pipeline query under a read snapshot, optionally
// executing it to populate runtime operator metrics, without mutating plan-cache state.
func (d *DB) Explain(ctx context.Context, query string, opts ...ExplainOption) (*ExplainReport, error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	var cfg db.ExplainOptions
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&cfg)
		}
	}
	if len(cfg.Args) > 0 {
		cfg.Args = translateArgs(cfg.Args)
	}
	raw, err := d.eng.Explain(ctx, query, cfg)
	if err != nil {
		return nil, mapError(err)
	}
	return &ExplainReport{
		Plan:              convertDBExplainNode(raw.Plan),
		Text:              raw.Text,
		Analyze:           raw.Analyze,
		PlanCacheHit:      raw.PlanCacheHit,
		CompileDuration:   raw.CompileDuration,
		WorkMemLimitBytes: raw.WorkMemLimitBytes,
		WorkMemPeakBytes:  raw.WorkMemPeakBytes,
	}, nil
}

func convertDBExplainNode(n db.ExplainNode) ExplainNode {
	out := ExplainNode{
		Name:   n.Name,
		Detail: n.Detail,
	}
	if n.Stats != nil {
		out.Stats = &ExplainOperatorStats{
			RowsIn:       n.Stats.RowsIn,
			RowsOut:      n.Stats.RowsOut,
			ChunksOut:    n.Stats.ChunksOut,
			PagesRead:    n.Stats.PagesRead,
			AllocBytes:   n.Stats.AllocBytes,
			PeakMemBytes: n.Stats.PeakMemBytes,
			Duration:     n.Stats.Duration,
		}
	}
	if len(n.Children) > 0 {
		out.Children = make([]ExplainNode, len(n.Children))
		for i, ch := range n.Children {
			out.Children[i] = convertDBExplainNode(ch)
		}
	}
	return out
}

// ReadOnly reports whether the database was opened in read-only mode.
func (d *DB) ReadOnly() bool {
	return d != nil && d.eng != nil && !d.closed.Load() && d.eng.ReadOnly()
}

// IsClosed reports whether the database handle is nil or closed.
func (d *DB) IsClosed() bool {
	return d == nil || d.eng == nil || d.closed.Load()
}

// Close closes the database and releases its resources.
func (d *DB) Close() error {
	if d == nil || d.eng == nil {
		return nil
	}
	d.sqlMu.Lock()
	defer d.sqlMu.Unlock()
	if d.sqlDB != nil {
		_ = d.sqlDB.Close()
		d.sqlDB = nil
	}
	err := d.eng.Close()
	if err == nil {
		d.closed.Store(true)
	}
	return mapError(err)
}

// Execute runs one or more PRQL statements in the session environment and transaction state.
func (s *Session) Execute(ctx context.Context, prql string, args ...any) (*Rows, ExecResult, error) {
	if s == nil || s.s == nil {
		return nil, ExecResult{}, ErrClosed
	}
	rows, res, err := s.s.Execute(ctx, prql, translateArgs(args)...)
	if err != nil {
		return nil, convertExecResult(res), mapError(err)
	}
	if rows == nil {
		return nil, convertExecResult(res), nil
	}
	return &Rows{rows: rows}, convertExecResult(res), nil
}

// InTx reports whether the session has an open transaction and whether it is read-only.
func (s *Session) InTx() (inTx, readOnly bool) {
	if s == nil || s.s == nil {
		return false, false
	}
	return s.s.InTx()
}

// Close rolls back any dangling transaction and closes the session.
func (s *Session) Close() error {
	if s == nil || s.s == nil {
		return nil
	}
	return mapError(s.s.Close())
}

// Query executes a read query against the ReadTx snapshot.
func (tx *ReadTx) Query(ctx context.Context, prql string, args ...any) (*Rows, error) {
	if tx == nil || tx.tx == nil {
		return nil, ErrTxState
	}
	rows, err := tx.tx.Query(ctx, prql, translateArgs(args)...)
	if err != nil {
		return nil, mapError(err)
	}
	return &Rows{rows: rows}, nil
}

// QueryRow executes a single-row read query against the ReadTx snapshot.
func (tx *ReadTx) QueryRow(ctx context.Context, prql string, args ...any) *Row {
	rows, err := tx.Query(ctx, prql, args...)
	return &Row{rows: rows, err: err}
}

// Exec rejects mutating or transaction-control statements inside ReadTx.
func (tx *ReadTx) Exec(ctx context.Context, prql string, args ...any) (ExecResult, error) {
	if tx == nil || tx.tx == nil {
		return ExecResult{}, ErrTxState
	}
	res, err := tx.tx.Exec(ctx, prql, translateArgs(args)...)
	return convertExecResult(res), mapError(err)
}

// Verify verifies the database as of this ReadTx snapshot, returning any partial
// VerifyReport counts collected before an error.
func (tx *ReadTx) Verify(ctx context.Context) (VerifyReport, error) {
	if tx == nil || tx.tx == nil {
		return VerifyReport{}, ErrTxState
	}
	rep, err := tx.tx.Verify(ctx, db.VerifyOptions{})
	if err != nil {
		return convertVerifyReport(rep), mapError(err)
	}
	return convertVerifyReport(rep), nil
}

// Close finishes the read transaction and releases pins.
func (tx *ReadTx) Close() error {
	if tx == nil || tx.tx == nil {
		return nil
	}
	return mapError(tx.tx.Close())
}

// Query executes a read query or row-returning DML within this WriteTx.
func (tx *WriteTx) Query(ctx context.Context, prql string, args ...any) (*Rows, error) {
	if tx == nil || tx.tx == nil {
		return nil, ErrTxState
	}
	rows, err := tx.tx.Query(ctx, prql, translateArgs(args)...)
	if err != nil {
		return nil, mapError(err)
	}
	return &Rows{rows: rows}, nil
}

// QueryRow executes a single-row query within this WriteTx.
func (tx *WriteTx) QueryRow(ctx context.Context, prql string, args ...any) *Row {
	rows, err := tx.Query(ctx, prql, args...)
	return &Row{rows: rows, err: err}
}

// Exec executes DML, DDL, or savepoint statements within this WriteTx.
func (tx *WriteTx) Exec(ctx context.Context, prql string, args ...any) (ExecResult, error) {
	if tx == nil || tx.tx == nil {
		return ExecResult{}, ErrTxState
	}
	res, err := tx.tx.Exec(ctx, prql, translateArgs(args)...)
	return convertExecResult(res), mapError(err)
}

// Savepoint creates a named savepoint spanning storage and catalog state.
func (tx *WriteTx) Savepoint(ctx context.Context, name string) error {
	if tx == nil || tx.tx == nil {
		return ErrTxState
	}
	return mapError(tx.tx.Savepoint(ctx, name))
}

// RollbackTo rolls back storage and catalog state to savepoint name.
func (tx *WriteTx) RollbackTo(ctx context.Context, name string) error {
	if tx == nil || tx.tx == nil {
		return ErrTxState
	}
	return mapError(tx.tx.RollbackTo(ctx, name))
}

// ReleaseSavepoint discards savepoint name and any newer savepoints.
func (tx *WriteTx) ReleaseSavepoint(name string) error {
	if tx == nil || tx.tx == nil {
		return ErrTxState
	}
	return mapError(tx.tx.ReleaseSavepoint(name))
}

// Verify verifies the database as of this WriteTx's uncommitted state,
// returning any partial VerifyReport counts collected before an error.
func (tx *WriteTx) Verify(ctx context.Context) (VerifyReport, error) {
	if tx == nil || tx.tx == nil {
		return VerifyReport{}, ErrTxState
	}
	rep, err := tx.tx.Verify(ctx, db.VerifyOptions{})
	if err != nil {
		return convertVerifyReport(rep), mapError(err)
	}
	return convertVerifyReport(rep), nil
}

// Commit commits the write transaction durably to the WAL.
func (tx *WriteTx) Commit(ctx context.Context) error {
	if tx == nil || tx.tx == nil {
		return ErrTxState
	}
	return mapError(tx.tx.Commit(ctx))
}

// Rollback aborts the write transaction and releases writer serialization.
func (tx *WriteTx) Rollback() error {
	if tx == nil || tx.tx == nil {
		return ErrTxState
	}
	return mapError(tx.tx.Rollback())
}

// Exec executes the prepared statement autocommitted.
func (s *Stmt) Exec(ctx context.Context, args ...any) (ExecResult, error) {
	if s == nil || s.ps == nil {
		return ExecResult{}, ErrClosed
	}
	res, err := s.ps.Exec(ctx, translateArgs(args)...)
	return convertExecResult(res), mapError(err)
}

// Query executes the prepared statement and returns its result rows.
func (s *Stmt) Query(ctx context.Context, args ...any) (*Rows, error) {
	if s == nil || s.ps == nil {
		return nil, ErrClosed
	}
	rows, err := s.ps.Query(ctx, translateArgs(args)...)
	if err != nil {
		return nil, mapError(err)
	}
	return &Rows{rows: rows}, nil
}

// QueryRow executes the prepared statement and returns at most one row.
func (s *Stmt) QueryRow(ctx context.Context, args ...any) *Row {
	rows, err := s.Query(ctx, args...)
	return &Row{rows: rows, err: err}
}

// Close closes the prepared statement.
func (s *Stmt) Close() error {
	if s == nil || s.ps == nil {
		return nil
	}
	return mapError(s.ps.Close())
}
