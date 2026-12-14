package exec_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

func runPipeline(
	t *testing.T,
	p *ir.Pipeline,
	cat *catalog.Catalog,
	pr pager.PageReader,
	ectx *exec.ExecContext,
) ([][]record.Value, *exec.CompiledPlan) {
	t.Helper()
	phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: cat, Folder: execPlanFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery: %v", err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("exec.Build: %v", err)
	}
	if ectx == nil {
		ectx = &exec.ExecContext{PageReader: pr, Catalog: cat}
	} else {
		cpCtx := *ectx
		if cpCtx.PageReader == nil {
			cpCtx.PageReader = pr
		}
		if cpCtx.Catalog == nil {
			cpCtx.Catalog = cat
		}
		ectx = &cpCtx
	}
	op, err := cp.NewExecution(ectx)
	if err != nil {
		t.Fatalf("NewExecution: %v", err)
	}
	rows := collectAllRows(t, op)
	return rows, cp
}

func openReadTx(t *testing.T, p *pager.Pager) pager.PageReader {
	t.Helper()
	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	t.Cleanup(func() { _ = rtx.Close() })
	return rtx
}

func drainAggRows(t *testing.T, op exec.Operator) [][]record.Value {
	t.Helper()
	ctx := t.Context()
	if err := op.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}
	var rows [][]record.Value
	numCols := len(op.Schema())
	rowBuf := make([]record.Value, numCols)
	for {
		ch, err := op.Next(ctx)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ch == nil {
			break
		}
		for i := range ch.LogicalLen() {
			if err := ch.GetRow(i, rowBuf); err != nil {
				t.Fatalf("GetRow: %v", err)
			}
			row := make([]record.Value, numCols)
			for c := range numCols {
				row[c] = rowBuf[c].Clone()
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func TestExecAggregate_AllFunctionsAndNullSemantics(t *testing.T) {
	ctx := t.Context()

	// Relation with ints, floats, NULLs, -0.0, +0.0, and text.
	pRel := func(exprs []ir.Assignment, cols []ir.Column) *ir.Pipeline {
		return &ir.Pipeline{
			Relation: &ir.Relation{
				Columns: []ir.Column{
					{Name: "grp", Type: ir.TypeText},
					{Name: "xi", Type: ir.TypeInt},
					{Name: "xf", Type: ir.TypeFloat},
					{Name: "flag", Type: ir.TypeBool},
					{Name: "txt", Type: ir.TypeText},
				},
				Rows: [][]ir.Expr{
					{
						&ir.Literal{Value: "a", Type: ir.TypeText},
						&ir.Literal{Value: int64(10), Type: ir.TypeInt},
						&ir.Literal{Value: math.Copysign(0, -1), Type: ir.TypeFloat},
						&ir.Literal{Value: true, Type: ir.TypeBool},
						&ir.Literal{Value: "beta", Type: ir.TypeText},
					},
					{
						&ir.Literal{Value: "a", Type: ir.TypeText},
						&ir.Literal{Value: int64(20), Type: ir.TypeInt},
						&ir.Literal{Value: +0.0, Type: ir.TypeFloat},
						&ir.Literal{Value: false, Type: ir.TypeBool},
						&ir.Literal{Value: "alpha", Type: ir.TypeText},
					},
					{
						&ir.Literal{Value: "a", Type: ir.TypeText},
						&ir.Literal{Value: nil, Type: ir.TypeNull},
						&ir.Literal{Value: nil, Type: ir.TypeNull},
						&ir.Literal{Value: nil, Type: ir.TypeNull},
						&ir.Literal{Value: nil, Type: ir.TypeNull},
					},
					{
						&ir.Literal{Value: "a", Type: ir.TypeText},
						&ir.Literal{Value: int64(30), Type: ir.TypeInt},
						&ir.Literal{Value: 20.0, Type: ir.TypeFloat},
						&ir.Literal{Value: true, Type: ir.TypeBool},
						&ir.Literal{Value: "gamma", Type: ir.TypeText},
					},
				},
			},
			Columns: cols,
			Transforms: []ir.Transform{
				&ir.Aggregate{Assignments: exprs},
			},
		}
	}

	p := pRel([]ir.Assignment{
		{Name: "c_all", Value: &ir.Call{Func: "std.count", Type: ir.TypeInt}},
		{
			Name: "c_this",
			Value: &ir.Call{
				Func: "std.count",
				Args: []ir.CallArg{
					{Value: &ir.RowRef{Which: "this", Offset: 0, Names: []string{"grp", "xi", "xf", "flag", "txt"}}},
				},
				Type: ir.TypeInt,
			},
		},
		{
			Name: "c_col",
			Value: &ir.Call{
				Func: "std.count",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Name: "xi", Type: ir.TypeInt}}},
				Type: ir.TypeInt,
			},
		},
		{
			Name: "c_dist",
			Value: &ir.Call{
				Func: "std.count_distinct",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 2, Name: "xf", Type: ir.TypeFloat}}},
				Type: ir.TypeInt,
			},
		},
		{
			Name: "s_int",
			Value: &ir.Call{
				Func: "std.sum",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Name: "xi", Type: ir.TypeInt}}},
				Type: ir.TypeInt,
			},
		},
		{
			Name: "avg_i",
			Value: &ir.Call{
				Func: "std.average",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Name: "xi", Type: ir.TypeInt}}},
				Type: ir.TypeFloat,
			},
		},
		{
			Name: "sd_i",
			Value: &ir.Call{
				Func: "std.stddev",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Name: "xi", Type: ir.TypeInt}}},
				Type: ir.TypeFloat,
			},
		},
		{
			Name: "min_t",
			Value: &ir.Call{
				Func: "std.min",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 4, Name: "txt", Type: ir.TypeText}}},
				Type: ir.TypeText,
			},
		},
		{
			Name: "max_t",
			Value: &ir.Call{
				Func: "std.max",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 4, Name: "txt", Type: ir.TypeText}}},
				Type: ir.TypeText,
			},
		},
		{
			Name: "any_f",
			Value: &ir.Call{
				Func: "std.any",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 3, Name: "flag", Type: ir.TypeBool}}},
				Type: ir.TypeBool,
			},
		},
		{
			Name: "all_f",
			Value: &ir.Call{
				Func: "std.all",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 3, Name: "flag", Type: ir.TypeBool}}},
				Type: ir.TypeBool,
			},
		},
		{
			Name: "arr_i",
			Value: &ir.Call{
				Func: "std.concat_array",
				Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Name: "xi", Type: ir.TypeInt}}},
				Type: ir.TypeJSON,
			},
		},
	}, []ir.Column{
		{Name: "c_all", Type: ir.TypeInt},
		{Name: "c_this", Type: ir.TypeInt},
		{Name: "c_col", Type: ir.TypeInt},
		{Name: "c_dist", Type: ir.TypeInt},
		{Name: "s_int", Type: ir.TypeInt},
		{Name: "avg_i", Type: ir.TypeFloat},
		{Name: "sd_i", Type: ir.TypeFloat},
		{Name: "min_t", Type: ir.TypeText},
		{Name: "max_t", Type: ir.TypeText},
		{Name: "any_f", Type: ir.TypeBool},
		{Name: "all_f", Type: ir.TypeBool},
		{Name: "arr_i", Type: ir.TypeJSON},
	})

	rows, _ := runPipeline(t, p, nil, nil, nil)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r[0].Int64() != 4 || r[1].Int64() != 4 {
		t.Fatalf("count/count_this = (%d, %d), want (4, 4)", r[0].Int64(), r[1].Int64())
	}
	if r[2].Int64() != 3 {
		t.Fatalf("count(col) = %d, want 3 (skips NULL)", r[2].Int64())
	}
	if r[3].Int64() != 2 {
		t.Fatalf("count_distinct(-0.0, +0.0, null, 20.0) = %d, want 2", r[3].Int64())
	}
	if r[4].Int64() != 60 {
		t.Fatalf("sum = %d, want 60", r[4].Int64())
	}
	if r[5].Float64() != 20.0 {
		t.Fatalf("average = %v, want 20.0", r[5].Float64())
	}
	// Sample stddev of {10, 20, 30} = sqrt(((10-20)^2 + 0 + (30-20)^2) / 2) = 10.0.
	if math.Abs(r[6].Float64()-10.0) > 1e-12 {
		t.Fatalf("stddev = %v, want 10.0", r[6].Float64())
	}
	if r[7].Text() != "alpha" || r[8].Text() != "gamma" {
		t.Fatalf("min/max text = (%q, %q), want (alpha, gamma)", r[7].Text(), r[8].Text())
	}
	if !r[9].Bool() || r[10].Bool() {
		t.Fatalf("any/all = (%v, %v), want (true, false)", r[9].Bool(), r[10].Bool())
	}
	jsonText, err := jsonb.ToJSON(r[11].Bytes())
	if err != nil {
		t.Fatalf("concat_array ToJSON: %v", err)
	}
	if string(jsonText) != "[10, 20, 30]" {
		t.Fatalf("concat_array = %s, want [10, 20, 30]", string(jsonText))
	}

	// Verify stddev n=1 -> NULL, all-NULL -> 0 for count/count_distinct and NULL for others,
	// and Welford stability on huge offsets.
	pWelford := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{
				{Name: "big", Type: ir.TypeFloat},
				{Name: "one", Type: ir.TypeInt},
				{Name: "allnull", Type: ir.TypeInt},
				{Name: "bigi", Type: ir.TypeInt},
			},
			Rows: [][]ir.Expr{
				{
					&ir.Literal{Value: 1e9 + 4.0, Type: ir.TypeFloat},
					&ir.Literal{Value: int64(42), Type: ir.TypeInt},
					&ir.Literal{Value: nil, Type: ir.TypeNull},
					&ir.Literal{Value: int64(math.MaxInt64), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: 1e9 + 7.0, Type: ir.TypeFloat},
					&ir.Literal{Value: nil, Type: ir.TypeNull},
					&ir.Literal{Value: nil, Type: ir.TypeNull},
					&ir.Literal{Value: int64(math.MaxInt64), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: 1e9 + 13.0, Type: ir.TypeFloat},
					&ir.Literal{Value: nil, Type: ir.TypeNull},
					&ir.Literal{Value: nil, Type: ir.TypeNull},
					&ir.Literal{Value: int64(math.MaxInt64), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: 1e9 + 16.0, Type: ir.TypeFloat},
					&ir.Literal{Value: nil, Type: ir.TypeNull},
					&ir.Literal{Value: nil, Type: ir.TypeNull},
					&ir.Literal{Value: int64(math.MaxInt64), Type: ir.TypeInt},
				},
			},
		},
		Columns: []ir.Column{
			{Name: "sd_big", Type: ir.TypeFloat},
			{Name: "sd_one", Type: ir.TypeFloat},
			{Name: "s_null", Type: ir.TypeInt},
			{Name: "avg_bigi", Type: ir.TypeFloat},
			{Name: "arr_null", Type: ir.TypeJSON},
		},
		Transforms: []ir.Transform{
			&ir.Aggregate{Assignments: []ir.Assignment{
				{
					Name: "sd_big",
					Value: &ir.Call{
						Func: "std.stddev",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeFloat}}},
						Type: ir.TypeFloat,
					},
				},
				{
					Name: "sd_one",
					Value: &ir.Call{
						Func: "std.stddev",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeFloat,
					},
				},
				{
					Name: "s_null",
					Value: &ir.Call{
						Func: "std.sum",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 2, Type: ir.TypeInt}}},
						Type: ir.TypeInt,
					},
				},
				{
					Name: "avg_bigi",
					Value: &ir.Call{
						Func: "std.average",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 3, Type: ir.TypeInt}}},
						Type: ir.TypeFloat,
					},
				},
				{
					Name: "arr_null",
					Value: &ir.Call{
						Func: "std.concat_array",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 2, Type: ir.TypeInt}}},
						Type: ir.TypeJSON,
					},
				},
			}},
		},
	}
	wRows, _ := runPipeline(t, pWelford, nil, nil, nil)
	if len(wRows) != 1 {
		t.Fatalf("welford rows = %d, want 1", len(wRows))
	}
	// {4, 7, 13, 16}: mean=10, sumSqDiff=(36+9+9+36)=90, sample var=30, stddev=sqrt(30).
	wantSD := math.Sqrt(30.0)
	if math.Abs(wRows[0][0].Float64()-wantSD) > 1e-9 {
		t.Fatalf("Welford stddev(1e9+{4,7,13,16}) = %v, want %v", wRows[0][0].Float64(), wantSD)
	}
	if !wRows[0][1].IsNull() {
		t.Fatalf("stddev(n=1) = %v, want NULL", wRows[0][1])
	}
	if !wRows[0][2].IsNull() || !wRows[0][4].IsNull() {
		t.Fatalf("all-null sum/concat_array = (%v, %v), want (NULL, NULL)", wRows[0][2], wRows[0][4])
	}
	if wRows[0][3].Float64() != float64(math.MaxInt64) {
		t.Fatalf("average(MaxInt64 x 4) = %v, want %v", wRows[0][3].Float64(), float64(math.MaxInt64))
	}

	// Empty table scalar agg (1 row) vs empty table grouped agg (0 rows).
	_ = ctx
	emptyScalar := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{
				{Name: "k", Type: ir.TypeInt},
				{Name: "v", Type: ir.TypeInt},
				{Name: "b", Type: ir.TypeBool},
			},
			Rows: nil,
		},
		Columns: []ir.Column{
			{Name: "c", Type: ir.TypeInt},
			{Name: "cd", Type: ir.TypeInt},
			{Name: "s", Type: ir.TypeInt},
			{Name: "mn", Type: ir.TypeInt},
			{Name: "mx", Type: ir.TypeInt},
			{Name: "av", Type: ir.TypeFloat},
			{Name: "sd", Type: ir.TypeFloat},
			{Name: "ay", Type: ir.TypeBool},
			{Name: "al", Type: ir.TypeBool},
			{Name: "ca", Type: ir.TypeJSON},
		},
		Transforms: []ir.Transform{
			&ir.Aggregate{Assignments: []ir.Assignment{
				{Name: "c", Value: &ir.Call{Func: "std.count", Type: ir.TypeInt}},
				{
					Name: "cd",
					Value: &ir.Call{
						Func: "std.count_distinct",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeInt,
					},
				},
				{
					Name: "s",
					Value: &ir.Call{
						Func: "std.sum",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeInt,
					},
				},
				{
					Name: "mn",
					Value: &ir.Call{
						Func: "std.min",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeInt,
					},
				},
				{
					Name: "mx",
					Value: &ir.Call{
						Func: "std.max",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeInt,
					},
				},
				{
					Name: "av",
					Value: &ir.Call{
						Func: "std.average",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeFloat,
					},
				},
				{
					Name: "sd",
					Value: &ir.Call{
						Func: "std.stddev",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeFloat,
					},
				},
				{
					Name: "ay",
					Value: &ir.Call{
						Func: "std.any",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}}},
						Type: ir.TypeBool,
					},
				},
				{
					Name: "al",
					Value: &ir.Call{
						Func: "std.all",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 2, Type: ir.TypeBool}}},
						Type: ir.TypeBool,
					},
				},
				{
					Name: "ca",
					Value: &ir.Call{
						Func: "std.concat_array",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
						Type: ir.TypeJSON,
					},
				},
			}},
		},
	}
	esRows, _ := runPipeline(t, emptyScalar, nil, nil, nil)
	if len(esRows) != 1 {
		t.Fatalf("empty scalar agg rows = %d, want 1", len(esRows))
	}
	if esRows[0][0].Int64() != 0 || esRows[0][1].Int64() != 0 {
		t.Fatalf("empty count/count_distinct = (%d, %d), want (0, 0)", esRows[0][0].Int64(), esRows[0][1].Int64())
	}
	for col := 2; col < 10; col++ {
		if !esRows[0][col].IsNull() {
			t.Fatalf("empty scalar col %d = %v, want NULL", col, esRows[0][col])
		}
	}

	// Empty table grouped agg (0 rows).
	emptyGrouped := &ir.Pipeline{
		Relation: emptyScalar.Relation,
		Columns:  []ir.Column{{Name: "k", Type: ir.TypeInt}, {Name: "c", Type: ir.TypeInt}},
		Transforms: []ir.Transform{
			&ir.Group{
				Keys: []ir.Assignment{{Name: "k", Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}},
				Body: &ir.Aggregate{
					Assignments: []ir.Assignment{
						{Name: "c", Value: &ir.Call{Func: "std.count", Type: ir.TypeInt}},
					},
				},
			},
		},
	}
	egRows, _ := runPipeline(t, emptyGrouped, nil, nil, nil)
	if len(egRows) != 0 {
		t.Fatalf("empty grouped agg rows = %d, want 0", len(egRows))
	}
}

func TestExecAggregate_SumOverflowAndMinMaxMultiBatchTypes(t *testing.T) {
	// 1. Integer sum overflow -> exec.ErrOverflow.
	ovPipe := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{Name: "x", Type: ir.TypeInt}},
			Rows: [][]ir.Expr{
				{&ir.Literal{Value: int64(math.MaxInt64 - 5), Type: ir.TypeInt}},
				{&ir.Literal{Value: int64(10), Type: ir.TypeInt}},
			},
		},
		Columns: []ir.Column{{Name: "s", Type: ir.TypeInt}},
		Transforms: []ir.Transform{
			&ir.Aggregate{Assignments: []ir.Assignment{
				{
					Name: "s",
					Value: &ir.Call{
						Func: "std.sum",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}},
						Type: ir.TypeInt,
					},
				},
			}},
		},
	}
	phys, err := plan.OptimizeQuery(ovPipe, plan.OptimizeOptions{Folder: execPlanFolder{}})
	if err != nil {
		t.Fatal(err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatal(err)
	}
	op, err := cp.NewExecution(&exec.ExecContext{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = op.Close() }()
	if err := op.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := op.Next(t.Context()); !errors.Is(err, eval.ErrOverflow) {
		t.Fatalf("sum overflow err = %v, want ErrOverflow", err)
	}

	// 2. Multi-batch (>1024 rows) min/max across text, blob, date, time, timestamp, uuid, enum, bool
	// ensuring stored bytes are safely cloned across chunk resets!
	ctx := t.Context()
	p := openTestPager(t, 64*4096)
	var tblRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tbl, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = tbl.Root
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		Name: "Role",
		Members: []ir.EnumMember{
			{Name: "guest", Value: 0},
			{Name: "admin", Value: 2},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "items",
		RootPageID:  tblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "txt", Type: ir.TypeText, Nullable: false},
			{Name: "bin", Type: ir.TypeBlob, Nullable: false},
			{Name: "d", Type: ir.TypeDate, Nullable: false},
			{Name: "tm", Type: ir.TypeTime, Nullable: false},
			{Name: "ts", Type: ir.TypeTimestamp, Nullable: false},
			{Name: "uid", Type: ir.TypeUUID, Nullable: false},
			{Name: "role", Type: ir.TypeEnum, TypeName: "Role", Nullable: false},
			{Name: "ok", Type: ir.TypeBool, Nullable: false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	tDef, _ := cat.Table("items")

	const totalRows = 1500 // spans 2 chunks (>1024)
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tbl := btree.Table{Root: tblRoot}
		for i := 1; i <= totalRows; i++ {
			// Make row 10 have the global min text/blob and row 500 have global max text/blob
			// so subsequent chunk 2 (rows 1025..1500) overwrites chunk arena!
			txt := fmt.Sprintf("m-%04d", i)
			blob := []byte{0x50, byte(i >> 8), byte(i)}
			switch i {
			case 10:
				txt = "aaa-min"
				blob = []byte{0x01, 0x02, 0x03}
			case 500:
				txt = "zzz-max"
				blob = []byte{0xff, 0xfe, 0xfd}
			}
			tmv, _ := record.TimeValue(int64(i) * 1_000_000)
			tsv, _ := record.TimestampValue(int64(1700000000+i), uint32(i))
			var u [16]byte
			u[0] = byte(i >> 8)
			u[15] = byte(i)
			enumVal := int16(0)
			if i%2 == 0 {
				enumVal = 2
			}
			rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, tDef.RecordSchema(), []record.Value{
				record.IntValue(int64(i)),
				record.TextValue(txt),
				record.BlobValue(blob),
				record.DateValue(int32(19000 + i)),
				tmv,
				tsv,
				record.UUIDValue(u),
				record.EnumValue(enumVal),
				record.BoolValue(i%3 == 0),
			}, record.DefaultInlineTargetBytes, nil)
			if err != nil {
				return err
			}
			if err := tbl.Insert(ctx, rw, int64(i), rb); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	q := `from items | aggregate {
		c = count this,
		mn_txt = min txt, mx_txt = max txt,
		mn_bin = min bin, mx_bin = max bin,
		mn_d = min d, mx_d = max d,
		mn_tm = min tm, mx_tm = max tm,
		mn_ts = min ts, mx_ts = max ts,
		mn_u = min uid, mx_u = max uid,
		mn_r = min role, mx_r = max role,
		mn_b = min ok, mx_b = max ok
	}`
	prqlPipe, err := prql.CompileQuery(q, cat)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := runPipeline(t, prqlPipe, cat, openReadTx(t, p), nil)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r[0].Int64() != totalRows {
		t.Fatalf("count = %d, want %d", r[0].Int64(), totalRows)
	}
	if r[1].Text() != "aaa-min" || r[2].Text() != "zzz-max" {
		t.Fatalf("min/max text = (%q, %q), want (aaa-min, zzz-max)", r[1].Text(), r[2].Text())
	}
	if !slices.Equal(r[3].Bytes(), []byte{0x01, 0x02, 0x03}) || !slices.Equal(r[4].Bytes(), []byte{0xff, 0xfe, 0xfd}) {
		t.Fatalf("min/max blob = (%x, %x), want (010203, fffefd)", r[3].Bytes(), r[4].Bytes())
	}
	if r[5].DateDays() != 19001 || r[6].DateDays() != 19000+totalRows {
		t.Fatalf("min/max date = (%d, %d)", r[5].DateDays(), r[6].DateDays())
	}
	if r[7].TimeNanos() != 1_000_000 || r[8].TimeNanos() != int64(totalRows)*1_000_000 {
		t.Fatalf("min/max time = (%d, %d)", r[7].TimeNanos(), r[8].TimeNanos())
	}
	s0, _ := r[9].Timestamp()
	s1, _ := r[10].Timestamp()
	if s0 != 1700000001 || s1 != 1700000000+totalRows {
		t.Fatalf("min/max ts = (%d, %d)", s0, s1)
	}
	if r[13].Enum() != 0 || r[14].Enum() != 2 {
		t.Fatalf("min/max enum = (%d, %d), want (0, 2)", r[13].Enum(), r[14].Enum())
	}
	if r[15].Bool() || !r[16].Bool() {
		t.Fatalf("min/max bool = (%v, %v), want (false, true)", r[15].Bool(), r[16].Bool())
	}
}

func TestExecAggregate_NullAndFloatGroupingAndHasSel(t *testing.T) {
	// NULLs group together into 1 group; -0.0 and +0.0 group together; NaN groups with NaN!
	// Also verify HasSel filtering before both SimpleAggregate and HashAggregate.
	pGroup := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{
				{Name: "k", Type: ir.TypeFloat},
				{Name: "v", Type: ir.TypeInt},
			},
			Rows: [][]ir.Expr{
				{&ir.Literal{Value: nil, Type: ir.TypeNull}, &ir.Literal{Value: int64(1), Type: ir.TypeInt}},
				{&ir.Literal{Value: nil, Type: ir.TypeNull}, &ir.Literal{Value: int64(2), Type: ir.TypeInt}},
				{
					&ir.Literal{Value: math.Copysign(0, -1), Type: ir.TypeFloat},
					&ir.Literal{Value: int64(3), Type: ir.TypeInt},
				},
				{&ir.Literal{Value: +0.0, Type: ir.TypeFloat}, &ir.Literal{Value: int64(4), Type: ir.TypeInt}},
				{
					&ir.Literal{Value: math.NaN(), Type: ir.TypeFloat},
					&ir.Literal{Value: int64(5), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: math.NaN(), Type: ir.TypeFloat},
					&ir.Literal{Value: int64(6), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: 1.0, Type: ir.TypeFloat},
					&ir.Literal{Value: int64(100), Type: ir.TypeInt},
				}, // filtered out by HasSel!
			},
		},
		Columns: []ir.Column{
			{Name: "k", Type: ir.TypeFloat},
			{Name: "s", Type: ir.TypeInt},
		},
		Transforms: []ir.Transform{
			&ir.Filter{Predicate: &ir.Binary{
				Op:    token.TokenLt,
				Left:  &ir.ColumnRef{Index: 1, Type: ir.TypeInt},
				Right: &ir.Literal{Value: int64(50), Type: ir.TypeInt},
				Type:  ir.TypeBool,
			}},
			&ir.Group{
				Keys: []ir.Assignment{{Name: "k", Value: &ir.ColumnRef{Index: 0, Type: ir.TypeFloat}}},
				Body: &ir.Aggregate{Assignments: []ir.Assignment{
					{
						Name: "s",
						Value: &ir.Call{
							Func: "std.sum",
							Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeInt}}},
							Type: ir.TypeInt,
						},
					},
				}},
			},
		},
	}

	rows, _ := runPipeline(t, pGroup, nil, nil, nil)
	if len(rows) != 3 {
		t.Fatalf("got %d groups, want 3 (NULL, 0.0, NaN)", len(rows))
	}
	var nullSum, zeroSum, nanSum int64
	for _, r := range rows {
		switch {
		case r[0].IsNull():
			nullSum = r[1].Int64()
		case math.IsNaN(r[0].Float64()):
			nanSum = r[1].Int64()
		case r[0].Float64() == 0:
			zeroSum = r[1].Int64()
		default:
			t.Fatalf("unexpected group key: %v", r[0])
		}
	}
	if nullSum != 3 || zeroSum != 7 || nanSum != 11 {
		t.Fatalf("group sums = (null:%d, zero:%d, nan:%d), want (3, 7, 11)", nullSum, zeroSum, nanSum)
	}
}

func TestExecAggregate_TOASTSkippingEndToEndAndCompositePostExpr(t *testing.T) {
	db := buildExecTestDB(t, 64*4096, 200, true)
	rtx := openReadTx(t, db.pager)

	// 1. `count this` over 200 users with 18KB TOAST `bio`: reads minimal pages (skips all TOAST!).
	pCount, err := prql.CompileQuery(`from users | aggregate { n = count this }`, db.cat)
	if err != nil {
		t.Fatal(err)
	}
	rowsCount, _ := runPipeline(t, pCount, db.cat, rtx, nil)
	if len(rowsCount) != 1 || rowsCount[0][0].Int64() != 200 {
		t.Fatalf("count this = %v, want 200", rowsCount)
	}

	// Verify Stats.PagesRead on TableScan didn't touch 200*3=600 TOAST pages!
	physCount, _ := plan.OptimizeQuery(pCount, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
	cpCount, _ := exec.Build(physCount)
	opCount, _ := cpCount.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat})
	_ = drainAggRows(t, opCount)
	_ = opCount.Close()
	scanPages := opCount.Children()[0].Stats().PagesRead
	if scanPages > 20 {
		t.Fatalf("count this TableScan PagesRead = %d, expected <= 20 (must skip 18KB TOAST pages)", scanPages)
	}

	// 2. Grouped composite post-agg expression + HAVING pushdown + TOAST skipping!
	qGroup := `from users | group { org_id } (aggregate { ratio = (sum id) / count, n = count } | filter (org_id <= 3 && n > 0)) | sort org_id`
	pGroup, err := prql.CompileQuery(qGroup, db.cat)
	if err != nil {
		t.Fatal(err)
	}
	rowsGroup, _ := runPipeline(t, pGroup, db.cat, rtx, nil)
	if len(rowsGroup) != 3 {
		t.Fatalf("got %d groups, want 3 (org_id 1..3)", len(rowsGroup))
	}
	for i, r := range rowsGroup {
		if r[0].Int64() != int64(i+1) {
			t.Fatalf("row %d org_id = %d, want %d", i, r[0].Int64(), i+1)
		}
		if r[1].Float64() <= 0 || r[2].Int64() == 0 {
			t.Fatalf("row %d unexpected ratio/count: %v", i, r)
		}
	}
}

func TestExecAggregate_WorkMemLimitRebindAndRace(t *testing.T) {
	db := buildExecTestDB(t, 64*4096, 120, false)
	rtx := openReadTx(t, db.pager)

	// 1. Tight WorkMem in HashAggregate -> ErrMemoryLimitExceeded, and mem.Used() == 0 after Close!
	qGroup := `from users | group { id } (aggregate { mx = max email, cd = count_distinct org_id })`
	pGroup, err := prql.CompileQuery(qGroup, db.cat)
	if err != nil {
		t.Fatal(err)
	}
	phys, err := plan.OptimizeQuery(pGroup, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
	if err != nil {
		t.Fatal(err)
	}
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatal(err)
	}

	tightMem := eval.NewMemoryAccount(4096, nil)
	opTight, err := cp.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Mem: tightMem})
	if err != nil {
		t.Fatal(err)
	}
	if err := opTight.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, nextErr := opTight.Next(t.Context())
	if !errors.Is(nextErr, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("tight WorkMem HashAggregate err = %v, want ErrMemoryLimitExceeded", nextErr)
	}
	if err := opTight.Close(); err != nil {
		t.Fatal(err)
	}
	if tightMem.Used() != 0 {
		t.Fatalf("tightMem.Used() after error+Close = %d, want 0", tightMem.Used())
	}

	// 2. Tight WorkMem in SimpleAggregate (`count_distinct`) -> ErrMemoryLimitExceeded + mem.Used() == 0!
	pSimpleDist, err := prql.CompileQuery(`from users | aggregate { cd = count_distinct email }`, db.cat)
	if err != nil {
		t.Fatal(err)
	}
	physSD, _ := plan.OptimizeQuery(pSimpleDist, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
	cpSD, _ := exec.Build(physSD)
	tightSDMem := eval.NewMemoryAccount(4096, nil)
	opSD, err := cpSD.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Mem: tightSDMem})
	if err != nil {
		t.Fatal(err)
	}
	_ = opSD.Open(t.Context())
	_, sdErr := opSD.Next(t.Context())
	if !errors.Is(sdErr, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("tight WorkMem SimpleAggregate count_distinct err = %v, want ErrMemoryLimitExceeded", sdErr)
	}
	_ = opSD.Close()
	if tightSDMem.Used() != 0 {
		t.Fatalf("tightSDMem.Used() after error+Close = %d, want 0", tightSDMem.Used())
	}

	// 3. Rebind with parameterized HAVING filter and verify mem.Used() == 0 after Close/Rebind!
	qParam := `from users | group { org_id } (aggregate { n = count } | filter org_id == $1)`
	pParam, err := prql.CompileQuery(qParam, db.cat)
	if err != nil {
		t.Fatal(err)
	}
	physParam, _ := plan.OptimizeQuery(pParam, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
	cpParam, _ := exec.Build(physParam)

	rebindMem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	opParam, err := cpParam.NewExecution(&exec.ExecContext{
		PageReader: rtx,
		Catalog:    db.cat,
		Mem:        rebindMem,
		Params:     eval.Params{record.IntValue(1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rows1 := drainAggRows(t, opParam)
	if len(rows1) != 1 || rows1[0][0].Int64() != 1 {
		t.Fatalf("run 1 rows = %v, want org_id=1", rows1)
	}
	if err := opParam.Rebind(eval.Params{record.IntValue(2)}); err != nil {
		t.Fatal(err)
	}
	if rebindMem.Used() != 0 {
		t.Fatalf("rebindMem.Used() after Rebind = %d, want 0", rebindMem.Used())
	}
	rows2 := drainAggRows(t, opParam)
	if len(rows2) != 1 || rows2[0][0].Int64() != 2 {
		t.Fatalf("run 2 rows = %v, want org_id=2", rows2)
	}
	if err := opParam.Close(); err != nil {
		t.Fatal(err)
	}
	if rebindMem.Used() != 0 {
		t.Fatalf("rebindMem.Used() after Close = %d, want 0", rebindMem.Used())
	}

	// 4. Concurrent -race execution reusing a single *CompiledPlan across 4 goroutines!
	qRace := `from users | group { org_id } (aggregate { n = count, s = sum id, cd = count_distinct email }) | sort org_id`
	pRace, err := prql.CompileQuery(qRace, db.cat)
	if err != nil {
		t.Fatal(err)
	}
	physRace, _ := plan.OptimizeQuery(pRace, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
	cpRace, _ := exec.Build(physRace)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for g := range 4 {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			tx, err := db.pager.BeginRead()
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = tx.Close() }()
			mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
			op, err := cpRace.NewExecution(&exec.ExecContext{PageReader: tx, Catalog: db.cat, Mem: mem})
			if err != nil {
				errs <- err
				return
			}
			if err := op.Open(context.Background()); err != nil {
				_ = op.Close()
				errs <- err
				return
			}
			var count int
			for {
				ch, err := op.Next(context.Background())
				if err != nil {
					_ = op.Close()
					errs <- err
					return
				}
				if ch == nil {
					break
				}
				count += ch.LogicalLen()
			}
			if err := op.Close(); err != nil {
				errs <- err
				return
			}
			if count != 5 || mem.Used() != 0 {
				errs <- fmt.Errorf("goroutine %d: groups=%d memUsed=%d", gid, count, mem.Used())
				return
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	_ = strings.Builder{}
}

func TestExecAggregate_MultiBatchHashCloseNestedCountAndMixedCountDistinct(t *testing.T) {
	// 1. Multi-batch HashAggregate (>1024 groups) + early Close() after 1st chunk releases 100% WorkMem.
	db := buildExecTestDB(t, 64*4096, 1200, false)
	rtx := openReadTx(t, db.pager)

	pMulti, err := prql.CompileQuery(
		`from users | group { id } (aggregate { mx = max email, cd = count_distinct org_id })`,
		db.cat,
	)
	if err != nil {
		t.Fatal(err)
	}
	physMulti, _ := plan.OptimizeQuery(pMulti, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
	cpMulti, _ := exec.Build(physMulti)

	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	op, err := cpMulti.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: db.cat, Mem: mem})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	ch1, err := op.Next(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if ch1 == nil || ch1.LogicalLen() != eval.DefaultBatchSize {
		t.Fatalf("first chunk len = %v, want %d", ch1, eval.DefaultBatchSize)
	}
	// Early close before consuming chunk 2.
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
	if err := op.Close(); err != nil { // idempotent
		t.Fatal(err)
	}
	if mem.Used() != 0 {
		t.Fatalf("mem.Used() after early Close = %d, want 0", mem.Used())
	}
	exp := op.Explain().String()
	if !strings.Contains(exp, "HashAggregate(") {
		t.Fatalf("Explain missing HashAggregate: %s", exp)
	}

	// 2. Nested aggregation: group by org_id (5 groups), then scalar count (0-column output from inner HashAggregate!).
	pNested, err := prql.CompileQuery(
		`from users | group { org_id } (aggregate { n = count }) | aggregate { num_orgs = count this }`,
		db.cat,
	)
	if err != nil {
		t.Fatal(err)
	}
	nestedRows, _ := runPipeline(t, pNested, db.cat, rtx, nil)
	if len(nestedRows) != 1 || nestedRows[0][0].Int64() != 5 {
		t.Fatalf("nested group+count = %v, want 5", nestedRows)
	}

	// 3. Mixed int/float across batches (chunk 1 TypeInt -> chunk 2 TypeFloat) + 2^53+1 + NaN in count_distinct.
	mixRowsInput := make([][]ir.Expr, 0, eval.DefaultBatchSize+2)
	for range eval.DefaultBatchSize / 2 {
		mixRowsInput = append(
			mixRowsInput,
			[]ir.Expr{
				&ir.Literal{Value: int64(42), Type: ir.TypeInt},
				&ir.Literal{Value: math.NaN(), Type: ir.TypeFloat},
			},
			[]ir.Expr{
				&ir.Literal{Value: int64((1 << 53) + 1), Type: ir.TypeInt},
				&ir.Literal{Value: math.Copysign(0, -1), Type: ir.TypeFloat},
			},
		)
	}
	mixRowsInput = append(
		mixRowsInput,
		[]ir.Expr{
			&ir.Literal{Value: 42.0, Type: ir.TypeFloat},
			&ir.Literal{Value: math.NaN(), Type: ir.TypeFloat},
		},
		[]ir.Expr{
			&ir.Literal{Value: float64(1 << 53), Type: ir.TypeFloat},
			&ir.Literal{Value: +0.0, Type: ir.TypeFloat},
		},
	)
	mixPipe := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{
				{Name: "x", Type: ir.TypeUnknown},
				{Name: "y", Type: ir.TypeFloat},
			},
			Rows: mixRowsInput,
		},
		Columns: []ir.Column{
			{Name: "cdx", Type: ir.TypeInt},
			{Name: "cdy", Type: ir.TypeInt},
		},
		Transforms: []ir.Transform{
			&ir.Aggregate{Assignments: []ir.Assignment{
				{
					Name: "cdx",
					Value: &ir.Call{
						Func: "std.count_distinct",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeUnknown}}},
						Type: ir.TypeInt,
					},
				},
				{
					Name: "cdy",
					Value: &ir.Call{
						Func: "std.count_distinct",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeFloat}}},
						Type: ir.TypeInt,
					},
				},
			}},
		},
	}
	mixRows, _ := runPipeline(t, mixPipe, nil, nil, nil)
	if len(mixRows) != 1 || mixRows[0][0].Int64() != 3 || mixRows[0][1].Int64() != 2 {
		t.Fatalf("mixed count_distinct = %v, want (3, 2)", mixRows)
	}

	// 4. Filter (HasSel) -> SimpleAggregate.
	pSelSimple, err := prql.CompileQuery(
		`from users | filter org_id == 1 | aggregate { c = count this, s = sum id }`,
		db.cat,
	)
	if err != nil {
		t.Fatal(err)
	}
	selRows, _ := runPipeline(t, pSelSimple, db.cat, rtx, nil)
	if len(selRows) != 1 || selRows[0][0].Int64() != 240 {
		t.Fatalf("filtered SimpleAggregate count = %v, want 240", selRows)
	}
}

func TestExecAggregate_ReviewRegressions(t *testing.T) {
	// 1. HAVING short-circuit: org_id == 0 has count 1 (<= 2), so (1 / org_id) == 0 MUST NOT
	// be pushed below HashAggregate and trigger ErrDivisionByZero.
	havingPipe := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{
				{Name: "org_id", Type: ir.TypeInt},
				{Name: "val", Type: ir.TypeInt},
			},
			Rows: [][]ir.Expr{
				{
					&ir.Literal{Value: int64(0), Type: ir.TypeInt},
					&ir.Literal{Value: int64(1), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: int64(2), Type: ir.TypeInt},
					&ir.Literal{Value: int64(10), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: int64(2), Type: ir.TypeInt},
					&ir.Literal{Value: int64(20), Type: ir.TypeInt},
				},
				{
					&ir.Literal{Value: int64(2), Type: ir.TypeInt},
					&ir.Literal{Value: int64(30), Type: ir.TypeInt},
				},
			},
		},
		Columns: []ir.Column{
			{Name: "org_id", Type: ir.TypeInt},
			{Name: "n", Type: ir.TypeInt},
		},
		Transforms: []ir.Transform{
			&ir.Group{
				Keys: []ir.Assignment{{Name: "org_id", Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}},
				Body: &ir.Aggregate{Assignments: []ir.Assignment{{
					Name:  "n",
					Value: &ir.Call{Func: "std.count", Type: ir.TypeInt},
				}}},
			},
			&ir.Filter{
				Predicate: &ir.Binary{
					Op:   token.TokenAnd,
					Type: ir.TypeBool,
					Left: &ir.Binary{
						Op:    token.TokenGt,
						Left:  &ir.ColumnRef{Index: 1, Name: "n", Type: ir.TypeInt},
						Right: &ir.Literal{Value: int64(2), Type: ir.TypeInt},
						Type:  ir.TypeBool,
					},
					Right: &ir.Binary{
						Op: token.TokenEq,
						Left: &ir.Binary{
							Op:    token.TokenIntDiv,
							Left:  &ir.Literal{Value: int64(1), Type: ir.TypeInt},
							Right: &ir.ColumnRef{Index: 0, Name: "org_id", Type: ir.TypeInt},
							Type:  ir.TypeInt,
						},
						Right: &ir.Literal{Value: int64(0), Type: ir.TypeInt},
						Type:  ir.TypeBool,
					},
				},
			},
		},
	}
	havingRows, _ := runPipeline(t, havingPipe, nil, nil, nil)
	if len(havingRows) != 1 || havingRows[0][0].Int64() != 2 || havingRows[0][1].Int64() != 3 {
		t.Fatalf("HAVING short-circuit rows = %v, want [[2 3]]", havingRows)
	}

	// 2. Scalar aggregate over Empty with PostExprs (`coalesce (sum age) 0`) returns 1 row with 0.
	emptyCoalescePipe := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{Name: "age", Type: ir.TypeInt}},
			Rows:    nil,
		},
		Columns: []ir.Column{{Name: "total", Type: ir.TypeInt}},
		Transforms: []ir.Transform{
			&ir.Aggregate{Assignments: []ir.Assignment{
				{
					Name: "__agg_0",
					Value: &ir.Call{
						Func: "std.sum",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}},
						Type: ir.TypeInt,
					},
				},
			}},
			&ir.Select{
				Fields: []ir.Expr{&ir.Binary{
					Op:    token.TokenCoalesce,
					Left:  &ir.ColumnRef{Index: 0, Name: "__agg_0", Type: ir.TypeInt},
					Right: &ir.Literal{Value: int64(0), Type: ir.TypeInt},
					Type:  ir.TypeInt,
				}},
				Names:    []string{"total"},
				Segments: [][]string{{"total"}},
			},
		},
	}
	emptyCoalesceRows, _ := runPipeline(t, emptyCoalescePipe, nil, nil, nil)
	if len(emptyCoalesceRows) != 1 || emptyCoalesceRows[0][0].Int64() != 0 {
		t.Fatalf("empty scalar coalesce(sum, 0) = %v, want [[0]]", emptyCoalesceRows)
	}

	// 3. >1024-row cross-chunk TypeInt -> TypeFloat dynamic widening for min/max over TypeUnknown
	// in BOTH SimpleAggregate and HashAggregate.
	dynRows := make([][]ir.Expr, 0, eval.DefaultBatchSize+4)
	for range eval.DefaultBatchSize {
		dynRows = append(dynRows, []ir.Expr{
			&ir.Literal{Value: int64(1), Type: ir.TypeInt},
			&ir.Literal{Value: int64(10), Type: ir.TypeInt},
		})
	}
	dynRows = append(
		dynRows,
		[]ir.Expr{
			&ir.Literal{Value: int64(1), Type: ir.TypeInt},
			&ir.Literal{Value: 2.5, Type: ir.TypeFloat},
		},
		[]ir.Expr{
			&ir.Literal{Value: int64(1), Type: ir.TypeInt},
			&ir.Literal{Value: 99.5, Type: ir.TypeFloat},
		},
	)

	dynSimple := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{Name: "g", Type: ir.TypeInt}, {Name: "v", Type: ir.TypeUnknown}},
			Rows:    dynRows,
		},
		Columns: []ir.Column{{Name: "mn", Type: ir.TypeUnknown}, {Name: "mx", Type: ir.TypeUnknown}},
		Transforms: []ir.Transform{
			&ir.Aggregate{Assignments: []ir.Assignment{
				{
					Name: "mn",
					Value: &ir.Call{
						Func: "std.min",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeUnknown}}},
						Type: ir.TypeUnknown,
					},
				},
				{
					Name: "mx",
					Value: &ir.Call{
						Func: "std.max",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeUnknown}}},
						Type: ir.TypeUnknown,
					},
				},
			}},
		},
	}
	dsRows, _ := runPipeline(t, dynSimple, nil, nil, nil)
	if len(dsRows) != 1 || dsRows[0][0].Float64() != 2.5 || dsRows[0][1].Float64() != 99.5 {
		t.Fatalf("SimpleAggregate dynamic int->float min/max = %v, want (2.5, 99.5)", dsRows)
	}

	dynHash := &ir.Pipeline{
		Relation: dynSimple.Relation,
		Columns: []ir.Column{
			{Name: "g", Type: ir.TypeInt},
			{Name: "mn", Type: ir.TypeUnknown},
			{Name: "mx", Type: ir.TypeUnknown},
		},
		Transforms: []ir.Transform{
			&ir.Group{
				Keys: []ir.Assignment{{Name: "g", Value: &ir.ColumnRef{Index: 0, Type: ir.TypeInt}}},
				Body: &ir.Aggregate{Assignments: []ir.Assignment{
					{
						Name: "mn",
						Value: &ir.Call{
							Func: "std.min",
							Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeUnknown}}},
							Type: ir.TypeUnknown,
						},
					},
					{
						Name: "mx",
						Value: &ir.Call{
							Func: "std.max",
							Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 1, Type: ir.TypeUnknown}}},
							Type: ir.TypeUnknown,
						},
					},
				}},
			},
		},
	}
	dhRows, _ := runPipeline(t, dynHash, nil, nil, nil)
	if len(dhRows) != 1 || dhRows[0][1].Float64() != 2.5 || dhRows[0][2].Float64() != 99.5 {
		t.Fatalf("HashAggregate dynamic int->float min/max = %v, want (2.5, 99.5)", dhRows)
	}

	// 4. min/max over TypeStruct with non-contiguous FieldIDs (10, 20) + post-agg field access.
	structPipe := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: []ir.Column{{
				Name: "s",
				Type: ir.TypeComposite,
				Fields: []ir.Column{
					{Name: "rank", Type: ir.TypeInt, FieldID: 10},
					{Name: "tag", Type: ir.TypeText, FieldID: 20},
				},
			}},
			Rows: [][]ir.Expr{
				{&ir.Tuple{Type: ir.TypeTuple, Fields: []ir.TupleField{
					{Name: "rank", Value: &ir.Literal{Value: int64(2), Type: ir.TypeInt}, Type: ir.TypeInt},
					{Name: "tag", Value: &ir.Literal{Value: "b", Type: ir.TypeText}, Type: ir.TypeText},
				}}},
				{&ir.Tuple{Type: ir.TypeTuple, Fields: []ir.TupleField{
					{Name: "rank", Value: &ir.Literal{Value: int64(1), Type: ir.TypeInt}, Type: ir.TypeInt},
					{Name: "tag", Value: &ir.Literal{Value: "a", Type: ir.TypeText}, Type: ir.TypeText},
				}}},
			},
		},
		Columns: []ir.Column{{Name: "min_tag", Type: ir.TypeText}},
		Transforms: []ir.Transform{
			&ir.Aggregate{Assignments: []ir.Assignment{
				{
					Name: "__agg_0",
					Value: &ir.Call{
						Func: "std.min",
						Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 0, Type: ir.TypeComposite}}},
						Type: ir.TypeComposite,
					},
				},
			}},
			&ir.Select{
				Fields: []ir.Expr{&ir.ColumnRef{
					Index:    0,
					Path:     []int{20},
					Name:     "tag",
					Segments: []string{"__agg_0", "tag"},
					Type:     ir.TypeText,
				}},
				Names:    []string{"min_tag"},
				Segments: [][]string{{"min_tag"}},
			},
		},
	}
	structRows, _ := runPipeline(t, structPipe, nil, nil, nil)
	if len(structRows) != 1 || structRows[0][0].Text() != "a" {
		t.Fatalf("min(struct).tag = %v, want [[\"a\"]]", structRows)
	}
}
