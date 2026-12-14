package informationschema_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/informationschema"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
	"ghala.dev/internal/telemetry"
)

func buildRichCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()

	b := catalog.NewBuilder(7, page.ID(2))
	if err := b.AddEnum(catalog.EnumDef{
		ID:   1,
		Name: "Role",
		Members: []prql.EnumMember{
			{Name: "admin", Value: 0},
			{Name: "member", Value: 1},
		},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddType(catalog.CompositeDef{
		Name: "Address",
		Fields: []catalog.CompositeFieldDef{
			{FieldID: 1, Name: "city", Type: prql.TypeText},
			{FieldID: 2, Name: "zip", Type: prql.TypeInt},
		},
	}); err != nil {
		t.Fatalf("AddType: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "orgs",
		RootPageID:  page.ID(3),
		SequenceCol: "id",
		SequenceVal: 5,
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, AutoIncrement: true},
			{Name: "slug", Type: prql.TypeText, Unique: true, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable(orgs): %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  page.ID(4),
		SequenceCol: "id",
		SequenceVal: 12,
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, AutoIncrement: true, CheckText: "id > 0"},
			{Name: "org_id", Type: prql.TypeInt, Nullable: true},
			{Name: "email", Type: prql.TypeText, Unique: true, Nullable: false},
			{Name: "role", Type: prql.TypeEnum, TypeName: "Role", HasDefault: true, DefaultExprText: `"member"`},
			{Name: "addr", Type: prql.TypeComposite, TypeName: "Address", Nullable: true},
		},
		ForeignKeys: []catalog.ForeignKeyDef{
			{
				Name:             "fk_users_org",
				TableName:        "users",
				ColumnName:       "org_id",
				ReferencedTable:  "orgs",
				ReferencedColumn: "id",
				OnDelete:         "set null",
			},
		},
		Indexes: []catalog.IndexDef{
			{
				Name:       "idx_users_email",
				TableName:  "users",
				RootPageID: page.ID(5),
				Unique:     true,
				Keys:       []catalog.IndexKeyDef{{ColumnName: "email", Segments: []string{"email"}}},
				Include:    []string{"role"},
			},
		},
		TextIndexes: []catalog.TextIndexDef{
			{
				Name:       "fts_users_email",
				TableName:  "users",
				RootPageID: page.ID(6),
				Columns:    []string{"email"},
				Tokenizer:  "words",
			},
		},
	}); err != nil {
		t.Fatalf("AddTable(users): %v", err)
	}
	if err := b.AddView(catalog.ViewDef{
		Name:           "active_users",
		CanonicalQuery: "from users | select { id, email }",
	}); err != nil {
		t.Fatalf("AddView: %v", err)
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return cat
}

func runVirtualQuery(
	t *testing.T,
	cat *catalog.Catalog,
	prov exec.VirtualTableProvider,
	query string,
) [][]record.Value {
	t.Helper()
	ctx := t.Context()
	p, err := prql.CompileQuery(query, cat)
	if err != nil {
		t.Fatalf("CompileQuery(%q): %v", query, err)
	}
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat})
	if err != nil {
		t.Fatalf("plan.OptimizeQuery(%q): %v", query, err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("exec.Build(%q): %v", query, err)
	}
	op, err := cp.NewExecution(&exec.ExecContext{
		Catalog:       cat,
		VirtualTables: prov,
	})
	if err != nil {
		t.Fatalf("NewExecution(%q): %v", query, err)
	}
	if err := op.Open(ctx); err != nil {
		t.Fatalf("Open(%q): %v", query, err)
	}
	defer func() { _ = op.Close() }()

	var rows [][]record.Value
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			t.Fatalf("Next(%q): %v", query, err)
		}
		if ch == nil {
			break
		}
		for i := range ch.LogicalLen() {
			row := make([]record.Value, len(ch.Cols))
			if err := ch.GetRow(i, row); err != nil {
				t.Fatalf("GetRow: %v", err)
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func TestProvider_AllNineTablesAndQueries(t *testing.T) {
	cat := buildRichCatalog(t)
	prov := informationschema.NewProvider(informationschema.ProviderConfig{
		ReadSequence: func(_ context.Context, tableName string) (int64, bool, error) {
			if tableName == "users" {
				return 99, true, nil
			}
			return 0, false, nil
		},
		LiveMetricsReader: func() []telemetry.Metric {
			return []telemetry.Metric{
				{Name: "tx_committed_total", Value: 1, Kind: telemetry.KindCounter},
			}
		},
	})

	// 1. information_schema.tables (including live sequence override and view row).
	tblRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.tables | sort { table_name } | select { table_name, table_type, row_format, root_page_id, column_count, sequence_val }`,
	)
	if len(tblRows) != 3 {
		t.Fatalf("tables row count = %d, want 3: %+v", len(tblRows), tblRows)
	}
	if tblRows[0][0].Text() != "active_users" || tblRows[0][1].Text() != "VIEW" {
		t.Fatalf("view row = %+v", tblRows[0])
	}
	if tblRows[1][0].Text() != "orgs" || tblRows[1][1].Text() != "BASE TABLE" || tblRows[1][5].Int64() != 5 {
		t.Fatalf("orgs row = %+v", tblRows[1])
	}
	if tblRows[2][0].Text() != "users" || tblRows[2][3].Int64() != 4 ||
		tblRows[2][4].Int64() != 5 || tblRows[2][5].Int64() != 99 {
		t.Fatalf("users row = %+v", tblRows[2])
	}

	// 2. information_schema.columns.
	colRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.columns | filter table_name == "users" | sort { ordinal_position } | select { column_name, ordinal_position, data_type, is_nullable, is_primary_key, is_autoincrement, is_unique, default_expr }`,
	)
	if len(colRows) != 5 {
		t.Fatalf("users columns count = %d, want 5", len(colRows))
	}
	if colRows[0][0].Text() != "id" || colRows[0][1].Int64() != 1 || colRows[0][2].Text() != "int" ||
		colRows[0][3].Bool() || !colRows[0][4].Bool() || !colRows[0][5].Bool() {
		t.Fatalf("id column row = %+v", colRows[0])
	}
	if colRows[3][0].Text() != "role" || colRows[3][2].Text() != "Role" ||
		colRows[3][7].IsNull() || colRows[3][7].Text() != "`Role`.member" {
		t.Fatalf("role column row = %+v", colRows[3])
	}
	if !colRows[0][7].IsNull() {
		t.Fatalf("expected NULL default_expr for id, got %+v", colRows[0][7])
	}

	// 3. information_schema.indexes (btree + text).
	idxRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.indexes | sort { index_name } | select { index_name, table_name, index_type, is_unique, tokenizer, columns, include_columns, root_page_id }`,
	)
	if len(idxRows) != 2 {
		t.Fatalf("indexes count = %d, want 2: %+v", len(idxRows), idxRows)
	}
	if idxRows[0][0].Text() != "fts_users_email" || idxRows[0][2].Text() != "text" ||
		idxRows[0][4].Text() != "words" || idxRows[0][5].Text() != "email" || idxRows[0][7].Int64() != 6 {
		t.Fatalf("text index row = %+v", idxRows[0])
	}
	if idxRows[1][0].Text() != "idx_users_email" || idxRows[1][2].Text() != "btree" ||
		!idxRows[1][3].Bool() || !idxRows[1][4].IsNull() ||
		idxRows[1][5].Text() != "email" || idxRows[1][6].Text() != "role" || idxRows[1][7].Int64() != 5 {
		t.Fatalf("btree index row = %+v", idxRows[1])
	}

	// 4. information_schema.views.
	viewRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.views | select { view_name, definition, column_count }`,
	)
	if len(viewRows) != 1 || viewRows[0][0].Text() != "active_users" || viewRows[0][2].Int64() != 2 {
		t.Fatalf("views rows = %+v", viewRows)
	}

	// 5. information_schema.types.
	typeRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.types | sort { type_name } | select { type_name, kind, definition, field_count }`,
	)
	if len(typeRows) != 2 || typeRows[0][0].Text() != "Address" || typeRows[0][1].Text() != "composite" ||
		typeRows[0][3].Int64() != 2 || typeRows[1][0].Text() != "Role" || typeRows[1][1].Text() != "enum" ||
		typeRows[1][3].Int64() != 2 {
		t.Fatalf("types rows = %+v", typeRows)
	}

	// 6. information_schema.enum_values.
	enumRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.enum_values | sort { ordinal } | select { enum_name, enum_id, member_name, ordinal }`,
	)
	if len(enumRows) != 2 || enumRows[0][2].Text() != "admin" || enumRows[0][3].Int64() != 0 ||
		enumRows[1][2].Text() != "member" || enumRows[1][3].Int64() != 1 {
		t.Fatalf("enum_values rows = %+v", enumRows)
	}

	// 7. information_schema.foreign_keys.
	fkRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.foreign_keys | select { table_name, column_name, referenced_table, referenced_column, on_delete }`,
	)
	if len(fkRows) != 1 || fkRows[0][0].Text() != "users" || fkRows[0][1].Text() != "org_id" ||
		fkRows[0][2].Text() != "orgs" || fkRows[0][3].Text() != "id" || fkRows[0][4].Text() != "set null" {
		t.Fatalf("foreign_keys rows = %+v", fkRows)
	}

	// 8. information_schema.constraints.
	conRows := runVirtualQuery(
		t,
		cat,
		prov,
		`from information_schema.constraints | filter table_name == "users" | sort { constraint_type, constraint_name } | select { constraint_name, constraint_type, definition }`,
	)
	if len(conRows) < 4 {
		t.Fatalf("constraints rows = %+v, want >= 4", conRows)
	}
	var types []string
	for _, r := range conRows {
		types = append(types, r[1].Text())
	}
	for _, want := range []string{"PRIMARY KEY", "UNIQUE", "CHECK", "FOREIGN KEY"} {
		if !slices.Contains(types, want) {
			t.Fatalf("constraints missing %q in %v", want, types)
		}
	}

	// 9. information_schema.telemetry + nil LiveMetricsReader.
	telRows := runVirtualQuery(t, cat, prov, `from information_schema.telemetry | select { metric, value }`)
	if len(telRows) != 1 || telRows[0][0].Text() != "tx_committed_total" || telRows[0][1].Int64() != 1 {
		t.Fatalf("telemetry rows = %+v", telRows)
	}
	nilTelRows := runVirtualQuery(
		t,
		cat,
		informationschema.NewProvider(informationschema.ProviderConfig{}),
		`from information_schema.telemetry | select { metric, value }`,
	)
	if len(nilTelRows) != 0 {
		t.Fatalf("nil telemetry rows = %d, want 0", len(nilTelRows))
	}

	// Custom LiveMetricsReader.
	liveProv := informationschema.NewProvider(informationschema.ProviderConfig{
		LiveMetricsReader: func() []telemetry.Metric {
			return []telemetry.Metric{
				{Name: "custom_live_metric", Value: 777, Kind: telemetry.KindGauge},
			}
		},
	})
	liveRows := runVirtualQuery(t, cat, liveProv, `from information_schema.telemetry | select { metric, value }`)
	if len(liveRows) != 1 || liveRows[0][0].Text() != "custom_live_metric" || liveRows[0][1].Int64() != 777 {
		t.Fatalf("LiveMetricsReader rows = %+v", liveRows)
	}

	// 10. Empty column projection (`count this`) and case-insensitive lookup.
	cntRows := runVirtualQuery(t, cat, prov, `from INFORMATION_SCHEMA.TABLES | aggregate { n = count this }`)
	if len(cntRows) != 1 || cntRows[0][0].Int64() != 3 {
		t.Fatalf("count this = %+v, want 3", cntRows)
	}
}

func TestProvider_BatchingErrorsCancellationAndRace(t *testing.T) {
	b := catalog.NewBuilder(1, page.ID(2))
	for i := range 75 {
		if err := b.AddTable(catalog.TableDef{
			Name:       fmt.Sprintf("t_%03d", i),
			RootPageID: page.ID(10 + i),
			Columns: []catalog.ColumnDef{
				{Name: "id", Type: prql.TypeInt, PrimaryKey: true},
			},
		}); err != nil {
			t.Fatalf("AddTable(%d): %v", i, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	prov := informationschema.NewProvider(informationschema.ProviderConfig{})

	// Multi-batch read (> 64 rows).
	cntRows := runVirtualQuery(t, cat, prov, `from information_schema.tables | aggregate { n = count this }`)
	if len(cntRows) != 1 || cntRows[0][0].Int64() != 75 {
		t.Fatalf("batched count = %+v, want 75", cntRows)
	}

	// Error cases: unknown table, bad col index, canceled context, SequenceReader error, idempotent Close.
	ctx := t.Context()
	if _, err := prov.OpenVirtual(ctx, cat, "information_schema.missing", nil); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown table err = %v, want catalog.ErrNotFound", err)
	}
	if _, err := prov.OpenVirtual(ctx, cat, "information_schema.tables", []uint16{99}); !errors.Is(
		err,
		exec.ErrInvalidArgument,
	) {
		t.Fatalf("bad col index err = %v, want exec.ErrInvalidArgument", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := prov.OpenVirtual(cctx, cat, "information_schema.tables", []uint16{0}); !errors.Is(
		err,
		context.Canceled,
	) {
		t.Fatalf("canceled OpenVirtual err = %v, want context.Canceled", err)
	}

	seqBoom := errors.New("seq boom")
	badProv := informationschema.NewProvider(informationschema.ProviderConfig{
		ReadSequence: func(_ context.Context, _ string) (int64, bool, error) {
			return 0, false, seqBoom
		},
	})
	cur, err := badProv.OpenVirtual(ctx, cat, "information_schema.tables", []uint16{0, 5})
	if err == nil {
		vt, _ := catalog.LookupVirtualTable("information_schema.tables")
		ch, err := exec.NewChunk([]exec.ColumnType{
			{Type: record.TypeText, Nullable: true},
			{Type: record.TypeInt, Nullable: true},
		}, 64, nil)
		if err != nil {
			t.Fatalf("NewChunk: %v", err)
		}
		_, nextErr := cur.Next(ctx, ch)
		if !errors.Is(nextErr, seqBoom) {
			t.Fatalf("SequenceReader error = %v, want seqBoom", nextErr)
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		_ = vt
	} else if !errors.Is(err, seqBoom) {
		t.Fatalf("OpenVirtual seq error = %v, want seqBoom", err)
	}

	// Concurrent -race execution across goroutines.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 5 {
				rows := runVirtualQuery(t, cat, prov, `from information_schema.tables | select { table_name }`)
				if len(rows) != 75 {
					t.Errorf("goroutine %d got %d rows, want 75", id, len(rows))
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestProvider_StorageStats(t *testing.T) {
	cat := buildRichCatalog(t)
	prov := informationschema.NewProvider(informationschema.ProviderConfig{
		StorageStatsReader: func(_ context.Context, c *catalog.Catalog) ([]informationschema.StorageObjectStats, error) {
			if c == nil {
				return nil, errors.New("nil catalog")
			}
			return []informationschema.StorageObjectStats{
				{
					ObjectName:     "users",
					TableName:      "users",
					Kind:           "table",
					RootPageID:     4,
					PageCount:      5,
					LeafPages:      4,
					InteriorPages:  1,
					TreeHeight:     2,
					ApproxFillPct:  75.5,
					HasTreeMetrics: true,
					Bytes:          5 * page.PageSize,
				},
				{
					ObjectName:     "users:toast",
					TableName:      "users",
					Kind:           "toast",
					RootPageID:     0,
					PageCount:      2,
					HasTreeMetrics: false,
					Bytes:          2 * page.PageSize,
				},
			}, nil
		},
	})

	rows := runVirtualQuery(t, cat, prov, `from information_schema.storage | sort { object_name }`)
	if len(rows) != 2 {
		t.Fatalf("storage rows = %d, want 2: %+v", len(rows), rows)
	}
	if rows[0][0].Text() != "users" ||
		rows[0][3].Int64() != 4 ||
		rows[0][5].Int64() != 4 ||
		rows[0][8].Float64() != 75.5 {
		t.Fatalf("unexpected table row: %+v", rows[0])
	}
	if rows[1][2].Text() != "toast" ||
		!rows[1][3].IsNull() ||
		!rows[1][5].IsNull() ||
		!rows[1][8].IsNull() {
		t.Fatalf("expected NULL root_page_id and tree metrics on toast row: %+v", rows[1])
	}
}

func TestProvider_ActiveReaders(t *testing.T) {
	cat := buildRichCatalog(t)
	prov := informationschema.NewProvider(informationschema.ProviderConfig{
		ActiveReadersReader: func() []informationschema.ActiveReaderInfo {
			return []informationschema.ActiveReaderInfo{
				{
					ReaderID:                 7,
					SnapshotLSN:              42,
					AgeMs:                    150,
					BlockingCheckpointStage1: true,
					BlockingWALReset:         true,
					IsSelf:                   false,
					Stack:                    "main.leak\n\tmain.go:10",
				},
				{
					ReaderID:                 8,
					SnapshotLSN:              45,
					AgeMs:                    0,
					BlockingCheckpointStage1: false,
					BlockingWALReset:         true,
					IsSelf:                   true,
					Stack:                    "",
				},
			}
		},
	})

	rows := runVirtualQuery(t, cat, prov, `from information_schema.active_readers | sort { reader_id }`)
	if len(rows) != 2 {
		t.Fatalf("active_readers rows = %d, want 2: %+v", len(rows), rows)
	}
	if rows[0][0].Int64() != 7 ||
		rows[0][1].Int64() != 42 ||
		rows[0][2].Int64() != 150 ||
		!rows[0][3].Bool() ||
		!rows[0][4].Bool() ||
		rows[0][5].Bool() ||
		rows[0][6].Text() != "main.leak\n\tmain.go:10" {
		t.Fatalf("unexpected row[0]: %+v", rows[0])
	}
	if rows[1][0].Int64() != 8 || !rows[1][5].Bool() || rows[1][3].Bool() || rows[1][6].Text() != "" {
		t.Fatalf("unexpected row[1]: %+v", rows[1])
	}
}

func TestProvider_SlowQueries(t *testing.T) {
	cat := buildRichCatalog(t)
	prov := informationschema.NewProvider(informationschema.ProviderConfig{
		SlowQueryReader: func() []informationschema.SlowQueryEntry {
			return []informationschema.SlowQueryEntry{
				{
					TimestampUTC:     "2026-06-01T12:00:00Z",
					ActiveDurationMs: 120,
					TotalLifetimeMs:  350,
					StmtKind:         "query",
					PlanCacheHit:     true,
					Rows:             42,
					PagesRead:        18,
					PeakWorkMemBytes: 4096,
					ErrorCode:        "",
					Query:            "from items | filter id == ?",
				},
				{
					TimestampUTC:     "2026-06-01T12:00:01Z",
					ActiveDurationMs: 5,
					TotalLifetimeMs:  5,
					StmtKind:         "exec",
					PlanCacheHit:     false,
					Rows:             0,
					PagesRead:        1,
					PeakWorkMemBytes: 0,
					ErrorCode:        "timeout",
					Query:            "insert items [{ id = ? }]",
				},
			}
		},
	})

	rows := runVirtualQuery(t, cat, prov, `from information_schema.slow_queries | sort { timestamp_utc }`)
	if len(rows) != 2 {
		t.Fatalf("slow_queries rows = %d, want 2: %+v", len(rows), rows)
	}
	if rows[0][0].Text() != "2026-06-01T12:00:00Z" ||
		rows[0][1].Int64() != 120 ||
		rows[0][2].Int64() != 350 ||
		rows[0][3].Text() != "query" ||
		!rows[0][4].Bool() ||
		rows[0][5].Int64() != 42 ||
		rows[0][6].Int64() != 18 ||
		rows[0][7].Int64() != 4096 ||
		rows[0][8].Text() != "" ||
		rows[0][9].Text() != "from items | filter id == ?" {
		t.Fatalf("unexpected row[0]: %+v", rows[0])
	}
	if rows[1][8].Text() != "timeout" || rows[1][4].Bool() {
		t.Fatalf("unexpected row[1]: %+v", rows[1])
	}
}
