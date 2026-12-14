package exec

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

// Re-exported runtime sentinels from internal/eval for callers handling execution errors.
var (
	ErrInvalidArgument     = eval.ErrInvalidArgument
	ErrMemoryLimitExceeded = eval.ErrMemoryLimitExceeded
	ErrUnimplemented       = eval.ErrUnimplemented
	ErrRowOutOfBounds      = eval.ErrRowOutOfBounds
)

// OperatorStats tracks per-operator execution counters and resource usage.
type OperatorStats struct {
	RowsIn       int64         `json:"rows_in"`
	RowsOut      int64         `json:"rows_out"`
	ChunksOut    int64         `json:"chunks_out"`
	PagesRead    int64         `json:"pages_read"`
	AllocBytes   int64         `json:"alloc_bytes"`
	PeakMemBytes int64         `json:"peak_mem_bytes"`
	Duration     time.Duration `json:"-"`
}

type operatorStatsJSON struct {
	RowsIn       int64 `json:"rows_in"`
	RowsOut      int64 `json:"rows_out"`
	ChunksOut    int64 `json:"chunks_out"`
	PagesRead    int64 `json:"pages_read"`
	AllocBytes   int64 `json:"alloc_bytes"`
	PeakMemBytes int64 `json:"peak_mem_bytes"`
	DurationNs   int64 `json:"duration_ns"`
}

// MarshalJSON serializes s with duration formatted as integer nanoseconds (`duration_ns`).
func (s OperatorStats) MarshalJSON() ([]byte, error) {
	return json.Marshal(operatorStatsJSON{
		RowsIn:       s.RowsIn,
		RowsOut:      s.RowsOut,
		ChunksOut:    s.ChunksOut,
		PagesRead:    s.PagesRead,
		AllocBytes:   s.AllocBytes,
		PeakMemBytes: s.PeakMemBytes,
		DurationNs:   s.Duration.Nanoseconds(),
	})
}

// ExplainNode describes one operator in an execution plan tree, optionally annotated with runtime stats.
type ExplainNode struct {
	Name     string         `json:"name"`
	Detail   string         `json:"detail,omitempty"`
	Children []ExplainNode  `json:"children,omitempty"`
	Stats    *OperatorStats `json:"stats,omitempty"`
}

// Format renders n and its descendants deterministically; when analyze is true, runtime Stats are included.
func (n ExplainNode) Format(analyze bool) string {
	var b strings.Builder
	writeExplainNode(&b, n, 0, analyze)
	return strings.TrimSuffix(b.String(), "\n")
}

// String renders n without runtime analyze stats.
func (n ExplainNode) String() string {
	return n.Format(false)
}

func writeExplainNode(b *strings.Builder, node ExplainNode, depth int, analyze bool) {
	for range depth {
		b.WriteString("  ")
	}
	b.WriteString(node.Name)
	if node.Detail != "" {
		b.WriteByte('(')
		b.WriteString(node.Detail)
		b.WriteByte(')')
	}
	if analyze && node.Stats != nil {
		fmt.Fprintf(
			b,
			" [rows_in=%d, rows_out=%d, chunks=%d, pages=%d, alloc=%d, peak_mem=%d, time=%s]",
			node.Stats.RowsIn,
			node.Stats.RowsOut,
			node.Stats.ChunksOut,
			node.Stats.PagesRead,
			node.Stats.AllocBytes,
			node.Stats.PeakMemBytes,
			node.Stats.Duration,
		)
	}
	b.WriteByte('\n')
	for _, ch := range node.Children {
		writeExplainNode(b, ch, depth+1, analyze)
	}
}

// VirtualCursor streams columnar batches from a virtual table (e.g. information_schema.*).
type VirtualCursor interface {
	Next(ctx context.Context, dst *eval.Chunk) (bool, error)
	Close() error
}

// VirtualTableProvider opens VirtualCursors for information_schema.* relations.
type VirtualTableProvider interface {
	OpenVirtual(ctx context.Context, cat *catalog.Catalog, name string, cols []uint16) (VirtualCursor, error)
}

// ExecContext supplies per-execution storage, catalog, memory, parameter, and clock state.
//
//nolint:revive // matches execution context API naming
type ExecContext struct {
	PageReader    pager.PageReader
	Catalog       *catalog.Catalog
	Mem           *eval.MemoryAccount
	Params        eval.Params
	VirtualTables VirtualTableProvider
	Now           time.Time
	MaxValueBytes uint32
	FTSCache      *ftsindex.SegmentCache
	CollectStats  bool
}

// Operator is a Volcano-style vectorized execution operator instantiated for a single query run.
// Next returns (nil, nil) at EOF; non-nil errors are always propagated.
// Close is idempotent and releases all MemoryAccount reservations and B+Tree page pins.
type Operator interface {
	Open(ctx context.Context) error
	Next(ctx context.Context) (*eval.Chunk, error)
	Close() error
	Schema() []eval.ColumnType
	Children() []Operator
	Explain() ExplainNode
	Stats() OperatorStats
	Rebind(params eval.Params) error
}

type execEnv struct {
	pageReader    pager.PageReader
	cat           *catalog.Catalog
	rootMem       *eval.MemoryAccount
	virtualTables VirtualTableProvider
	now           time.Time
	maxValueBytes uint32
	ftsCache      *ftsindex.SegmentCache
	collectStats  bool
}

type compiledNode interface {
	schema() []eval.ColumnType
	prqlSchema() []ir.Column
	instantiate(env *execEnv, params eval.Params) (Operator, error)
}

// CompiledPlan is an immutable, goroutine-safe physical execution template built from a plan.PhysicalPlan.
type CompiledPlan struct {
	root        compiledNode
	schema      []eval.ColumnType
	prqlCols    []ir.Column
	explainText string
	isExplain   bool
	isAnalyze   bool
}

// Build validates and compiles p into an immutable, cacheable *CompiledPlan.
func Build(p *plan.PhysicalPlan) (*CompiledPlan, error) {
	if p == nil || p.Root == nil {
		return nil, fmt.Errorf("%w: nil physical plan", eval.ErrInvalidArgument)
	}
	root, err := compilePhysicalNode(p.Root)
	if err != nil {
		return nil, err
	}
	var outCols []ir.Column
	if len(p.Schema) > 0 {
		outCols = clonePRQLCols(p.Schema)
	} else {
		outCols = clonePRQLCols(root.prqlSchema())
	}
	return &CompiledPlan{
		root:        root,
		schema:      cloneColumnTypes(root.schema()),
		prqlCols:    outCols,
		explainText: p.Explain(),
		isExplain:   p.IsExplain,
		isAnalyze:   p.IsAnalyze,
	}, nil
}

// NewExecution instantiates an isolated per-run Operator tree from cp using ectx.
func (cp *CompiledPlan) NewExecution(ectx *ExecContext) (Operator, error) {
	if cp == nil || cp.root == nil {
		return nil, fmt.Errorf("%w: nil compiled plan", eval.ErrInvalidArgument)
	}
	var src ExecContext
	if ectx != nil {
		src = *ectx
	}
	now := src.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	maxValBytes := src.MaxValueBytes
	if maxValBytes == 0 {
		maxValBytes = record.DefaultMaxValueBytes
	} else if maxValBytes > record.MaxAllowedValueBytes {
		return nil, fmt.Errorf(
			"%w: maxValueBytes %d exceeds %d",
			eval.ErrInvalidArgument,
			maxValBytes,
			record.MaxAllowedValueBytes,
		)
	}
	rootMem := src.Mem
	if rootMem == nil {
		rootMem = eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	}
	var ftsCache *ftsindex.SegmentCache
	if _, isReadTx := src.PageReader.(*pager.ReadTx); isReadTx {
		ftsCache = src.FTSCache
	}
	env := &execEnv{
		pageReader:    src.PageReader,
		cat:           src.Catalog,
		rootMem:       rootMem,
		virtualTables: src.VirtualTables,
		now:           now,
		maxValueBytes: maxValBytes,
		ftsCache:      ftsCache,
		collectStats:  cp.isAnalyze || src.CollectStats,
	}
	return cp.root.instantiate(env, slices.Clone(src.Params))
}

// Schema returns a copy of the output ColumnTypes produced by cp.
func (cp *CompiledPlan) Schema() []eval.ColumnType {
	if cp == nil || len(cp.schema) == 0 {
		return nil
	}
	return cloneColumnTypes(cp.schema)
}

// PRQLSchema returns the PRQL output columns associated with cp.
func (cp *CompiledPlan) PRQLSchema() []ir.Column {
	if cp == nil || len(cp.prqlCols) == 0 {
		return nil
	}
	return clonePRQLCols(cp.prqlCols)
}

// Explain returns the static physical plan representation captured when cp was built.
func (cp *CompiledPlan) Explain() string {
	if cp == nil {
		return "<nil>"
	}
	return cp.explainText
}

// IsExplain reports whether the source pipeline requested EXPLAIN output.
func (cp *CompiledPlan) IsExplain() bool {
	return cp != nil && cp.isExplain
}

// IsAnalyze reports whether the source pipeline requested EXPLAIN ANALYZE output.
func (cp *CompiledPlan) IsAnalyze() bool {
	return cp != nil && cp.isAnalyze
}

func cloneColumnTypes(cols []eval.ColumnType) []eval.ColumnType {
	if len(cols) == 0 {
		return nil
	}
	out := make([]eval.ColumnType, len(cols))
	for i := range cols {
		out[i] = cols[i].Clone()
	}
	return out
}

func clonePRQLCols(cols []ir.Column) []ir.Column {
	if len(cols) == 0 {
		return nil
	}
	out := make([]ir.Column, len(cols))
	for i, c := range cols {
		c.Segments = slices.Clone(c.Segments)
		c.Fields = clonePRQLCols(c.Fields)
		out[i] = c
	}
	return out
}

func columnTypesFromPRQL(cols []ir.Column) []eval.ColumnType {
	if len(cols) == 0 {
		return nil
	}
	out := make([]eval.ColumnType, len(cols))
	for i, c := range cols {
		out[i] = prqlColumnToColumnType(c)
	}
	return out
}

func prqlColumnToColumnType(c ir.Column) eval.ColumnType {
	rt := eval.IRTypeToRecordType(c.Type)
	if rt == record.TypeStruct {
		fields := columnTypesFromPRQL(c.Fields)
		if len(fields) == 0 {
			return eval.ColumnType{Type: record.TypeBool, Nullable: true}
		}
		return eval.ColumnType{
			Type:         record.TypeStruct,
			Nullable:     true,
			StructFields: fields,
		}
	}
	if !rt.ValidColumnType() {
		return eval.ColumnType{Type: record.TypeBool, Nullable: true}
	}
	return eval.ColumnType{
		Type:     rt,
		Nullable: true,
		EnumID:   c.EnumID,
	}
}

func addChunkAllocDelta(ch *eval.Chunk, prevBytes int64, stats *OperatorStats) {
	if ch == nil || stats == nil {
		return
	}
	if curBytes := ch.EstimatedBytes(); curBytes > prevBytes {
		stats.AllocBytes += curBytes - prevBytes
	}
}
