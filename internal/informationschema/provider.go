// Package informationschema implements exec.VirtualTableProvider over *catalog.Catalog
// for all information_schema.* virtual tables.
package informationschema

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/telemetry"
)

const defaultBatchSize = 64

// SequenceReader resolves the live MVCC sequence watermark for tableName.
type SequenceReader func(ctx context.Context, tableName string) (int64, bool, error)

// LiveMetricsReader returns unified telemetry metrics combining storage, plan cache, and tx counters.
type LiveMetricsReader func() []telemetry.Metric

// StorageObjectStats describes per-object page utilization exposed via information_schema.storage.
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

// StorageStatsReader collects per-object storage stats against cat within the caller's snapshot.
type StorageStatsReader func(ctx context.Context, cat *catalog.Catalog) ([]StorageObjectStats, error)

// ActiveReaderInfo describes one active ReadTx snapshot exposed via information_schema.active_readers.
type ActiveReaderInfo struct {
	ReaderID                 uint64
	SnapshotLSN              uint64
	AgeMs                    int64
	BlockingCheckpointStage1 bool
	BlockingWALReset         bool
	IsSelf                   bool
	Stack                    string
}

// ActiveReadersGetter returns diagnostic metadata for all currently open snapshot readers.
type ActiveReadersGetter func() []ActiveReaderInfo

// SlowQueryEntry describes one captured slow or errored statement exposed via information_schema.slow_queries.
type SlowQueryEntry struct {
	TimestampUTC     string
	ActiveDurationMs int64
	TotalLifetimeMs  int64
	StmtKind         string
	PlanCacheHit     bool
	Rows             int64
	PagesRead        int64
	PeakWorkMemBytes int64
	ErrorCode        string
	Query            string
}

// SlowQueryReader returns captured slow and errored queries in chronological order.
type SlowQueryReader func() []SlowQueryEntry

// ProviderConfig configures an informationschema Provider.
type ProviderConfig struct {
	ReadSequence        SequenceReader
	LiveMetricsReader   LiveMetricsReader
	StorageStatsReader  StorageStatsReader
	ActiveReadersReader ActiveReadersGetter
	SlowQueryReader     SlowQueryReader
}

// Provider serves all information_schema.* virtual tables via exec.VirtualTableProvider.
type Provider struct {
	ReadSequence        SequenceReader
	LiveMetricsReader   LiveMetricsReader
	StorageStatsReader  StorageStatsReader
	ActiveReadersReader ActiveReadersGetter
	SlowQueryReader     SlowQueryReader
}

var _ exec.VirtualTableProvider = (*Provider)(nil)

// NewProvider returns a Provider configured from cfg.
func NewProvider(cfg ProviderConfig) *Provider {
	return &Provider{
		ReadSequence:        cfg.ReadSequence,
		LiveMetricsReader:   cfg.LiveMetricsReader,
		StorageStatsReader:  cfg.StorageStatsReader,
		ActiveReadersReader: cfg.ActiveReadersReader,
		SlowQueryReader:     cfg.SlowQueryReader,
	}
}

// OpenVirtual opens a vectorized VirtualCursor for an information_schema.* relation.
func (p *Provider) OpenVirtual(
	ctx context.Context,
	cat *catalog.Catalog,
	name string,
	cols []uint16,
) (exec.VirtualCursor, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if p == nil {
		return nil, fmt.Errorf("%w: nil informationschema provider", exec.ErrInvalidArgument)
	}
	vt, ok := catalog.LookupVirtualTable(name)
	if !ok {
		return nil, fmt.Errorf("%w: unknown virtual table %q", catalog.ErrNotFound, name)
	}
	for _, colIdx := range cols {
		if int(colIdx) >= len(vt.Columns) {
			return nil, fmt.Errorf(
				"%w: virtual table %s column index %d out of range [0, %d)",
				exec.ErrInvalidArgument,
				vt.Name,
				colIdx,
				len(vt.Columns),
			)
		}
	}

	rows, err := p.materializeRows(ctx, cat, vt.Name, cols)
	if err != nil {
		return nil, err
	}
	return &sliceCursor{
		rows: rows,
	}, nil
}

type sliceCursor struct {
	rows   [][]record.Value
	offset int
	closed bool
}

func (c *sliceCursor) Next(ctx context.Context, dst *exec.Chunk) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if c.closed || dst == nil || c.offset >= len(c.rows) {
		return false, nil
	}
	end := min(c.offset+defaultBatchSize, len(c.rows))
	for c.offset < end {
		if err := dst.AppendRow(c.rows[c.offset]); err != nil {
			return false, err
		}
		c.offset++
	}
	return c.offset < len(c.rows), nil
}

func (c *sliceCursor) Close() error {
	c.closed = true
	c.rows = nil
	return nil
}

func projectValues(cols []uint16, full []record.Value) []record.Value {
	if len(cols) == 0 {
		return nil
	}
	out := make([]record.Value, len(cols))
	for i, c := range cols {
		out[i] = full[c]
	}
	return out
}

func (p *Provider) materializeRows(
	ctx context.Context,
	cat *catalog.Catalog,
	tableName string,
	cols []uint16,
) ([][]record.Value, error) {
	switch tableName {
	case "information_schema.tables":
		return p.buildTablesRows(ctx, cat, cols)
	case "information_schema.columns":
		return buildColumnsRows(cat, cols), nil
	case "information_schema.indexes":
		return buildIndexesRows(cat, cols), nil
	case "information_schema.views":
		return buildViewsRows(cat, cols), nil
	case "information_schema.types":
		return buildTypesRows(cat, cols)
	case "information_schema.enum_values":
		return buildEnumValuesRows(cat, cols), nil
	case "information_schema.foreign_keys":
		return buildForeignKeysRows(cat, cols), nil
	case "information_schema.constraints":
		return buildConstraintsRows(cat, cols), nil
	case "information_schema.telemetry":
		return p.buildTelemetryRows(cols), nil
	case "information_schema.storage":
		return p.buildStorageRows(ctx, cat, cols)
	case "information_schema.active_readers":
		return p.buildActiveReadersRows(cols), nil
	case "information_schema.slow_queries":
		return p.buildSlowQueriesRows(cols), nil
	default:
		return nil, fmt.Errorf("%w: unknown virtual table %q", catalog.ErrNotFound, tableName)
	}
}

func (p *Provider) buildTablesRows(
	ctx context.Context,
	cat *catalog.Catalog,
	cols []uint16,
) ([][]record.Value, error) {
	if cat == nil {
		return nil, nil
	}
	needSeq := slices.Contains(cols, 5)
	tables := cat.Tables()
	views := cat.Views()
	out := make([][]record.Value, 0, len(tables)+len(views))

	var full [6]record.Value
	for _, tbl := range tables {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		seqVal := tbl.SequenceVal
		if needSeq && p.ReadSequence != nil {
			v, ok, err := p.ReadSequence(ctx, tbl.Name)
			if err != nil {
				return nil, err
			}
			if ok {
				seqVal = v
			}
		}
		full[0] = record.TextValue(tbl.Name)
		full[1] = record.TextValue("BASE TABLE")
		full[2] = record.TextValue("v1")
		full[3] = record.IntValue(int64(tbl.RootPageID))
		full[4] = record.IntValue(int64(len(tbl.Columns)))
		full[5] = record.IntValue(seqVal)
		out = append(out, projectValues(cols, full[:]))
	}
	for _, v := range views {
		full[0] = record.TextValue(v.Name)
		full[1] = record.TextValue("VIEW")
		full[2] = record.NullValue()
		full[3] = record.NullValue()
		full[4] = record.IntValue(int64(len(v.Columns)))
		full[5] = record.NullValue()
		out = append(out, projectValues(cols, full[:]))
	}
	return out, nil
}

func buildColumnsRows(cat *catalog.Catalog, cols []uint16) [][]record.Value {
	if cat == nil {
		return nil
	}
	var out [][]record.Value
	var full [9]record.Value
	for _, tbl := range cat.Tables() {
		for i, col := range tbl.Columns {
			dataType := col.TypeName
			if dataType == "" {
				dataType = col.Type.String()
			}
			defVal := record.NullValue()
			if col.HasDefault {
				defText := ""
				if col.DefaultExpr != nil {
					if formatted, err := prql.FormatExpr(col.DefaultExpr); err == nil {
						defText = formatted
					}
				}
				if defText == "" {
					defText = col.DefaultExprText
				}
				defVal = record.TextValue(defText)
			}
			full[0] = record.TextValue(tbl.Name)
			full[1] = record.TextValue(col.Name)
			full[2] = record.IntValue(int64(i + 1))
			full[3] = record.TextValue(dataType)
			full[4] = record.BoolValue(col.Nullable)
			full[5] = record.BoolValue(col.PrimaryKey)
			full[6] = record.BoolValue(col.AutoIncrement)
			full[7] = record.BoolValue(col.Unique)
			full[8] = defVal
			out = append(out, projectValues(cols, full[:]))
		}
	}
	return out
}

func formatIndexKeys(keys []catalog.IndexKeyDef) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		switch {
		case k.ExprText != "":
			parts[i] = k.ExprText
		case k.Expr != nil:
			if formatted, err := prql.FormatExpr(k.Expr); err == nil {
				parts[i] = formatted
			} else {
				parts[i] = k.ColumnName
			}
		case len(k.Segments) > 0:
			parts[i] = strings.Join(k.Segments, ".")
		default:
			parts[i] = k.ColumnName
		}
	}
	return strings.Join(parts, ", ")
}

func buildIndexesRows(cat *catalog.Catalog, cols []uint16) [][]record.Value {
	if cat == nil {
		return nil
	}
	var out [][]record.Value
	var full [8]record.Value
	for _, tbl := range cat.Tables() {
		for _, idx := range tbl.Indexes {
			incVal := record.NullValue()
			if len(idx.Include) > 0 {
				incVal = record.TextValue(strings.Join(idx.Include, ", "))
			}
			full[0] = record.TextValue(idx.Name)
			full[1] = record.TextValue(tbl.Name)
			full[2] = record.TextValue("btree")
			full[3] = record.BoolValue(idx.Unique)
			full[4] = record.NullValue()
			full[5] = record.TextValue(formatIndexKeys(idx.Keys))
			full[6] = incVal
			full[7] = record.IntValue(int64(idx.RootPageID))
			out = append(out, projectValues(cols, full[:]))
		}
		for _, tidx := range tbl.TextIndexes {
			full[0] = record.TextValue(tidx.Name)
			full[1] = record.TextValue(tbl.Name)
			full[2] = record.TextValue("text")
			full[3] = record.BoolValue(false)
			full[4] = record.TextValue(tidx.Tokenizer)
			full[5] = record.TextValue(strings.Join(tidx.Columns, ", "))
			full[6] = record.NullValue()
			full[7] = record.IntValue(int64(tidx.RootPageID))
			out = append(out, projectValues(cols, full[:]))
		}
	}
	return out
}

func buildViewsRows(cat *catalog.Catalog, cols []uint16) [][]record.Value {
	if cat == nil {
		return nil
	}
	views := cat.Views()
	out := make([][]record.Value, 0, len(views))
	var full [3]record.Value
	for _, v := range views {
		full[0] = record.TextValue(v.Name)
		full[1] = record.TextValue(v.CanonicalQuery)
		full[2] = record.IntValue(int64(len(v.Columns)))
		out = append(out, projectValues(cols, full[:]))
	}
	return out
}

func buildTypesRows(cat *catalog.Catalog, cols []uint16) ([][]record.Value, error) {
	if cat == nil {
		return nil, nil
	}
	enums := cat.Enums()
	types := cat.Types()
	out := make([][]record.Value, 0, len(enums)+len(types))
	var full [4]record.Value

	for _, e := range enums {
		def, err := prql.FormatCanonicalDDL(&prql.CreateEnumStmt{
			Name:    e.Name,
			Members: e.Members,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: format enum %q: %w", catalog.ErrCorruptCatalog, e.Name, err)
		}
		full[0] = record.TextValue(e.Name)
		full[1] = record.TextValue("enum")
		full[2] = record.TextValue(def)
		full[3] = record.IntValue(int64(len(e.Members)))
		out = append(out, projectValues(cols, full[:]))
	}
	for _, d := range types {
		fields := make([]prql.TypeField, len(d.Fields))
		for i, f := range d.Fields {
			fields[i] = prql.TypeField{
				Name:     f.Name,
				Type:     f.Type,
				TypeName: f.TypeName,
			}
		}
		def, err := prql.FormatCanonicalDDL(&prql.CreateTypeStmt{
			Name:   d.Name,
			Fields: fields,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: format composite %q: %w", catalog.ErrCorruptCatalog, d.Name, err)
		}
		full[0] = record.TextValue(d.Name)
		full[1] = record.TextValue("composite")
		full[2] = record.TextValue(def)
		full[3] = record.IntValue(int64(len(d.Fields)))
		out = append(out, projectValues(cols, full[:]))
	}
	return out, nil
}

func buildEnumValuesRows(cat *catalog.Catalog, cols []uint16) [][]record.Value {
	if cat == nil {
		return nil
	}
	var out [][]record.Value
	var full [4]record.Value
	for _, e := range cat.Enums() {
		for _, m := range e.Members {
			full[0] = record.TextValue(e.Name)
			full[1] = record.IntValue(int64(e.ID))
			full[2] = record.TextValue(m.Name)
			full[3] = record.IntValue(m.Value)
			out = append(out, projectValues(cols, full[:]))
		}
	}
	return out
}

func buildForeignKeysRows(cat *catalog.Catalog, cols []uint16) [][]record.Value {
	if cat == nil {
		return nil
	}
	var out [][]record.Value
	var full [5]record.Value
	for _, tbl := range cat.Tables() {
		for _, fk := range tbl.ForeignKeys {
			onDelete := fk.OnDelete
			if onDelete == "" {
				onDelete = "no action"
			}
			full[0] = record.TextValue(tbl.Name)
			full[1] = record.TextValue(fk.ColumnName)
			full[2] = record.TextValue(fk.ReferencedTable)
			full[3] = record.TextValue(fk.ReferencedColumn)
			full[4] = record.TextValue(onDelete)
			out = append(out, projectValues(cols, full[:]))
		}
	}
	return out
}

func buildConstraintsRows(cat *catalog.Catalog, cols []uint16) [][]record.Value {
	if cat == nil {
		return nil
	}
	var out [][]record.Value
	var full [4]record.Value
	for _, tbl := range cat.Tables() {
		if len(tbl.PKColumns) > 0 {
			full[0] = record.TextValue(tbl.Name)
			full[1] = record.TextValue("pk_" + tbl.Name)
			full[2] = record.TextValue("PRIMARY KEY")
			full[3] = record.TextValue(strings.Join(tbl.PKColumns, ", "))
			out = append(out, projectValues(cols, full[:]))
		}
		uniqueSingleCols := make(map[string]struct{}, len(tbl.Columns))
		for _, col := range tbl.Columns {
			if col.Unique && (len(tbl.PKColumns) != 1 || !col.PrimaryKey) {
				uniqueSingleCols[strings.ToLower(col.Name)] = struct{}{}
				full[0] = record.TextValue(tbl.Name)
				full[1] = record.TextValue("uq_" + tbl.Name + "_" + col.Name)
				full[2] = record.TextValue("UNIQUE")
				full[3] = record.TextValue(col.Name)
				out = append(out, projectValues(cols, full[:]))
			}
			if !col.Nullable && !col.PrimaryKey {
				full[0] = record.TextValue(tbl.Name)
				full[1] = record.TextValue("nn_" + tbl.Name + "_" + col.Name)
				full[2] = record.TextValue("NOT NULL")
				full[3] = record.TextValue(col.Name)
				out = append(out, projectValues(cols, full[:]))
			}
		}
		for _, idx := range tbl.Indexes {
			if !idx.Unique || idx.IsPKBacking {
				continue
			}
			if len(idx.Keys) == 1 && idx.Keys[0].Expr == nil && idx.Keys[0].ExprText == "" &&
				len(idx.Keys[0].Segments) <= 1 {
				colName := idx.Keys[0].ColumnName
				if len(idx.Keys[0].Segments) == 1 {
					colName = idx.Keys[0].Segments[0]
				}
				if _, already := uniqueSingleCols[strings.ToLower(colName)]; already {
					continue
				}
			}
			full[0] = record.TextValue(tbl.Name)
			full[1] = record.TextValue(idx.Name)
			full[2] = record.TextValue("UNIQUE")
			full[3] = record.TextValue(formatIndexKeys(idx.Keys))
			out = append(out, projectValues(cols, full[:]))
		}
		for _, chk := range tbl.Checks {
			name := chk.Name
			if name == "" {
				name = "chk_" + tbl.Name + "_" + chk.ColumnName
			}
			full[0] = record.TextValue(tbl.Name)
			full[1] = record.TextValue(name)
			full[2] = record.TextValue("CHECK")
			full[3] = record.TextValue(chk.ExprText)
			out = append(out, projectValues(cols, full[:]))
		}
		for _, fk := range tbl.ForeignKeys {
			name := fk.Name
			if name == "" {
				name = "fk_" + tbl.Name + "_" + fk.ColumnName
			}
			def := fmt.Sprintf("%s -> %s(%s)", fk.ColumnName, fk.ReferencedTable, fk.ReferencedColumn)
			if fk.OnDelete != "" {
				def += " on delete " + fk.OnDelete
			}
			full[0] = record.TextValue(tbl.Name)
			full[1] = record.TextValue(name)
			full[2] = record.TextValue("FOREIGN KEY")
			full[3] = record.TextValue(def)
			out = append(out, projectValues(cols, full[:]))
		}
	}
	return out
}

func (p *Provider) buildTelemetryRows(cols []uint16) [][]record.Value {
	if p.LiveMetricsReader == nil {
		return nil
	}
	snap := p.LiveMetricsReader()
	if len(snap) == 0 {
		return nil
	}
	out := make([][]record.Value, 0, len(snap))
	var full [2]record.Value
	for _, m := range snap {
		full[0] = record.TextValue(m.Name)
		full[1] = record.IntValue(m.Value)
		out = append(out, projectValues(cols, full[:]))
	}
	return out
}

func (p *Provider) buildStorageRows(
	ctx context.Context,
	cat *catalog.Catalog,
	cols []uint16,
) ([][]record.Value, error) {
	if p.StorageStatsReader == nil || cat == nil {
		return nil, nil
	}
	stats, err := p.StorageStatsReader(ctx, cat)
	if err != nil {
		return nil, err
	}
	if len(stats) == 0 {
		return nil, nil
	}
	out := make([][]record.Value, 0, len(stats))
	var full [10]record.Value
	for _, st := range stats {
		full[0] = record.TextValue(st.ObjectName)
		full[1] = record.TextValue(st.TableName)
		full[2] = record.TextValue(st.Kind)
		if st.Kind == "toast" || st.RootPageID == 0 {
			full[3] = record.NullValue()
		} else {
			full[3] = record.IntValue(int64(st.RootPageID))
		}
		full[4] = record.IntValue(int64(st.PageCount))
		if st.HasTreeMetrics {
			full[5] = record.IntValue(int64(st.LeafPages))
			full[6] = record.IntValue(int64(st.InteriorPages))
			full[7] = record.IntValue(int64(st.TreeHeight))
			full[8] = record.FloatValue(st.ApproxFillPct)
		} else {
			full[5] = record.NullValue()
			full[6] = record.NullValue()
			full[7] = record.NullValue()
			full[8] = record.NullValue()
		}
		full[9] = record.IntValue(st.Bytes)
		out = append(out, projectValues(cols, full[:]))
	}
	return out, nil
}

func (p *Provider) buildActiveReadersRows(cols []uint16) [][]record.Value {
	if p.ActiveReadersReader == nil {
		return nil
	}
	readers := p.ActiveReadersReader()
	if len(readers) == 0 {
		return nil
	}
	out := make([][]record.Value, 0, len(readers))
	var full [7]record.Value
	for _, r := range readers {
		full[0] = record.IntValue(telemetry.ClampUint64ToInt64(r.ReaderID))
		full[1] = record.IntValue(telemetry.ClampUint64ToInt64(r.SnapshotLSN))
		full[2] = record.IntValue(r.AgeMs)
		full[3] = record.BoolValue(r.BlockingCheckpointStage1)
		full[4] = record.BoolValue(r.BlockingWALReset)
		full[5] = record.BoolValue(r.IsSelf)
		full[6] = record.TextValue(r.Stack)
		out = append(out, projectValues(cols, full[:]))
	}
	return out
}

func (p *Provider) buildSlowQueriesRows(cols []uint16) [][]record.Value {
	if p.SlowQueryReader == nil {
		return nil
	}
	entries := p.SlowQueryReader()
	if len(entries) == 0 {
		return nil
	}
	out := make([][]record.Value, 0, len(entries))
	var full [10]record.Value
	for _, sq := range entries {
		full[0] = record.TextValue(sq.TimestampUTC)
		full[1] = record.IntValue(sq.ActiveDurationMs)
		full[2] = record.IntValue(sq.TotalLifetimeMs)
		full[3] = record.TextValue(sq.StmtKind)
		full[4] = record.BoolValue(sq.PlanCacheHit)
		full[5] = record.IntValue(sq.Rows)
		full[6] = record.IntValue(sq.PagesRead)
		full[7] = record.IntValue(sq.PeakWorkMemBytes)
		full[8] = record.TextValue(sq.ErrorCode)
		full[9] = record.TextValue(sq.Query)
		out = append(out, projectValues(cols, full[:]))
	}
	return out
}
