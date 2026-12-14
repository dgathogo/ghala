package exec_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func buildStartsWithExecDB(t *testing.T) *testDB {
	t.Helper()
	ctx := t.Context()
	p := openTestPager(t, 4*1024*1024)

	var tblRoot, pkRoot, nameIdxRoot, compIdxRoot, lowerIdxRoot page.ID
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tblRoot = tb.Root
		pkIdx, err := btree.CreateIndex(ctx, rw, true)
		if err != nil {
			return err
		}
		pkRoot = pkIdx.Root
		for _, dst := range []*page.ID{&nameIdxRoot, &compIdxRoot, &lowerIdxRoot} {
			idx, err := btree.CreateIndex(ctx, rw, false)
			if err != nil {
				return err
			}
			*dst = idx.Root
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "stations",
		RootPageID:  tblRoot,
		ClusteredPK: false,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeText, PrimaryKey: true, Nullable: false},
			{Name: "country", Type: ir.TypeText, Nullable: false},
			{Name: "name", Type: ir.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:        "pk_stations",
			TableName:   "stations",
			RootPageID:  pkRoot,
			Unique:      true,
			IsPKBacking: true,
			Keys:        []catalog.IndexKeyDef{{ColumnName: "id"}},
		},
		{
			Name:       "idx_stations_name",
			TableName:  "stations",
			RootPageID: nameIdxRoot,
			Keys:       []catalog.IndexKeyDef{{ColumnName: "name"}},
		},
		{
			Name:       "idx_stations_country_name",
			TableName:  "stations",
			RootPageID: compIdxRoot,
			Keys: []catalog.IndexKeyDef{
				{ColumnName: "country"},
				{ColumnName: "name"},
			},
		},
		{
			Name:       "idx_stations_lower_name",
			TableName:  "stations",
			RootPageID: lowerIdxRoot,
			Keys: []catalog.IndexKeyDef{{
				Expr: &ir.Call{
					Func: "std.text.lower",
					Args: []ir.CallArg{{Value: &ir.ColumnRef{Index: 2, Name: "name", Type: ir.TypeText}}},
					Type: ir.TypeText,
				},
				ExprText: "text.lower name",
			}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	tDef, _ := cat.Table("stations")

	longPfx := strings.Repeat("p", 1890)
	seedRows := []struct {
		id      string
		country string
		name    record.Value
	}{
		{"01", "US", record.TextValue("Station 10")},
		{"02", "US", record.TextValue("Station 1")},
		{"03", "US", record.TextValue("Station 2")},
		{"04", "FR", record.TextValue("Station 19")},
		{"05", "US", record.NullValue()},
		{"06", "US", record.TextValue("a\x7f")},
		{"07", "US", record.TextValue("a\x7fx")},
		{"08", "US", record.TextValue("a\u0080")},
		{"09", "US", record.TextValue("a\ud7ff")},
		{"10", "US", record.TextValue("a\ud7ffy")},
		{"11", "US", record.TextValue("a\ue000")},
		{"12", "US", record.TextValue("a\U0010ffff")},
		{"13", "US", record.TextValue("a\U0010ffffz")},
		{"14", "US", record.TextValue("b")},
		{"15", "US", record.TextValue("\U0010ffff\U0010ffff")},
		{"16", "US", record.TextValue("\U0010ffff\U0010ffffhi")},
		{"17", "US", record.TextValue("a\x00")},
		{"18", "US", record.TextValue("a\x00sub")},
		{"19", "US", record.TextValue("a\x01")},
		{"20", "US", record.TextValue(longPfx + "AA")},
		{"21", "US", record.TextValue(longPfx + "AB")},
		{"22", "DE", record.TextValue("station 1 lower")},
		{"23", "US", record.TextValue(longPfx + "BB")},
	}

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		tb := btree.Table{Root: tblRoot}
		pkIdx := btree.Index{Root: pkRoot}
		nameIdx := btree.Index{Root: nameIdxRoot}
		compIdx := btree.Index{Root: compIdxRoot}
		lowerIdx := btree.Index{Root: lowerIdxRoot}

		pkSpecs := []record.KeyColumnSpec{{Type: record.TypeText}}
		nameSpecs := []record.KeyColumnSpec{{Type: record.TypeText}}
		compSpecs := []record.KeyColumnSpec{{Type: record.TypeText}, {Type: record.TypeText}}
		lowerSpecs := []record.KeyColumnSpec{{Type: record.TypeText}}

		for i, sr := range seedRows {
			rk := int64(i + 1)
			row, err := record.EncodeRow(nil, tDef.RecordSchema(), []record.Value{
				record.TextValue(sr.id),
				record.TextValue(sr.country),
				sr.name,
			})
			if err != nil {
				return err
			}
			if err := tb.Insert(ctx, rw, rk, row); err != nil {
				return err
			}
			pkKey, err := record.EncodeKey(nil, pkSpecs, []record.Value{record.TextValue(sr.id)})
			if err != nil {
				return err
			}
			if err := pkIdx.Insert(ctx, rw, pkKey, false, rk, nil); err != nil {
				return err
			}
			nameKey, err := record.EncodeKey(nil, nameSpecs, []record.Value{sr.name})
			if err != nil {
				return err
			}
			if err := nameIdx.Insert(ctx, rw, nameKey, sr.name.IsNull(), rk, nil); err != nil {
				return err
			}
			compKey, err := record.EncodeKey(nil, compSpecs, []record.Value{record.TextValue(sr.country), sr.name})
			if err != nil {
				return err
			}
			if err := compIdx.Insert(ctx, rw, compKey, sr.name.IsNull(), rk, nil); err != nil {
				return err
			}
			lowerVal := record.NullValue()
			if !sr.name.IsNull() {
				lowerVal = record.TextValue(strings.ToLower(sr.name.Text()))
			}
			lk, err := record.EncodeKey(nil, lowerSpecs, []record.Value{lowerVal})
			if err != nil {
				return err
			}
			if err := lowerIdx.Insert(ctx, rw, lk, lowerVal.IsNull(), rk, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	return &testDB{pager: p, cat: cat}
}

func runAllStartsWithOracle(t *testing.T, db *testDB, prefix string, descSort bool) []string {
	t.Helper()
	tCols, err := db.cat.Schema("stations")
	if err != nil {
		t.Fatal(err)
	}
	pipe := &ir.Pipeline{
		Source:  "stations",
		Columns: tCols,
		Transforms: []ir.Transform{
			&ir.Filter{
				Predicate: &ir.Call{
					Func: "std.text.starts_with",
					Args: []ir.CallArg{
						{Value: &ir.Literal{Type: ir.TypeText, Value: prefix}},
						{Value: &ir.ColumnRef{Index: 2, Name: "name", Type: ir.TypeText}},
					},
					Type: ir.TypeBool,
				},
			},
			&ir.Sort{Fields: []ir.SortField{{
				Expr: &ir.ColumnRef{Index: 2, Name: "name", Type: ir.TypeText},
				Desc: descSort,
			}}},
			&ir.Select{
				Fields: []ir.Expr{&ir.ColumnRef{Index: 0, Name: "id", Type: ir.TypeText}},
				Names:  []string{"id"},
			},
		},
	}

	tblDef, _ := db.cat.Table("stations")
	tblCopy := *tblDef
	tblCopy.Indexes = nil
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(tblCopy); err != nil {
		t.Fatal(err)
	}
	for _, idx := range tblDef.Indexes {
		if idx.IsPKBacking {
			if err := b.AddIndex(idx); err != nil {
				t.Fatal(err)
			}
		}
	}
	noIdxCat, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}

	execPipe := func(cat *catalog.Catalog, expectIdx bool) []string {
		phys, err := plan.OptimizeQuery(pipe, plan.OptimizeOptions{Catalog: cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", prefix, err)
		}
		if expectIdx && !strings.Contains(phys.Explain(), "IndexScan") {
			t.Fatalf("expected IndexScan for %q, got:\n%s", prefix, phys.Explain())
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("exec.Build: %v", err)
		}
		var out []string
		err = db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
			mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
			op, err := cp.NewExecution(&exec.ExecContext{PageReader: rtx, Catalog: cat, Mem: mem})
			if err != nil {
				return err
			}
			for _, r := range collectAllRows(t, op) {
				out = append(out, r[0].Text())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	got := execPipe(db.cat, true)
	want := execPipe(noIdxCat, false)
	if !slices.Equal(got, want) {
		t.Fatalf("prefix %q (desc=%v) mismatch:\n got=%v\nwant=%v", prefix, descSort, got, want)
	}
	return got
}

func TestStartsWith_ExecOracle(t *testing.T) {
	longPfx := strings.Repeat("p", 1890)
	prefixes := []string{
		"Station 1",
		"a\x7f",
		"a\ud7ff",
		"a\ue000",
		"a\U0010ffff",
		"\U0010ffff\U0010ffff",
		"a\x00",
		longPfx + "AA",
		longPfx + "AA" + strings.Repeat("x", 20),
	}

	db := buildStartsWithExecDB(t)
	for _, desc := range []bool{false, true} {
		for _, pfx := range prefixes {
			runAllStartsWithOracle(t, db, pfx, desc)
		}
	}

	// Composite index country == "US" && starts_with "Station 1" name.
	rowsComp, _, physComp := runQuery(
		t, db,
		`from stations | filter country == "US" && (text.starts_with "Station 1" name) | sort { id } | select { id }`,
		nil,
	)
	if !strings.Contains(physComp.Explain(), "idx_stations_country_name") {
		t.Fatalf("expected composite idx_stations_country_name:\n%s", physComp.Explain())
	}
	if len(rowsComp) != 2 || rowsComp[0][0].Text() != "01" || rowsComp[1][0].Text() != "02" {
		t.Fatalf("composite starts_with = %v, want [[01] [02]]", rowsComp)
	}

	// Expression index (text.lower name).
	rowsExpr, _, physExpr := runQuery(
		t, db,
		`from stations | filter (text.starts_with "station 1" (text.lower name)) | sort { id } | select { id }`,
		nil,
	)
	if !strings.Contains(physExpr.Explain(), "idx_stations_lower_name") {
		t.Fatalf("expected idx_stations_lower_name:\n%s", physExpr.Explain())
	}
	if len(rowsExpr) != 4 ||
		rowsExpr[0][0].Text() != "01" ||
		rowsExpr[1][0].Text() != "02" ||
		rowsExpr[2][0].Text() != "04" ||
		rowsExpr[3][0].Text() != "22" {
		t.Fatalf("expr starts_with = %v, want [[01] [02] [04] [22]]", rowsExpr)
	}

	// Parameterized prefix must retain Filter and support rebinding.
	cp, physParam := compileAndBuild(
		t, db.cat,
		`from stations | filter (text.starts_with $1 name) | sort { id } | select { id }`,
	)
	if !strings.Contains(physParam.Explain(), "Filter(") {
		t.Fatalf("param starts_with must keep Filter:\n%s", physParam.Explain())
	}
	for _, pVal := range []string{"Station 1", "a\x7f", "NoSuchPrefix"} {
		var gotIDs []string
		err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
			mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
			op, err := cp.NewExecution(&exec.ExecContext{
				PageReader: rtx,
				Catalog:    db.cat,
				Mem:        mem,
				Params:     eval.Params{record.TextValue(pVal)},
			})
			if err != nil {
				return err
			}
			for _, r := range collectAllRows(t, op) {
				gotIDs = append(gotIDs, r[0].Text())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if pVal == "Station 1" && !slices.Equal(gotIDs, []string{"01", "02", "04"}) {
			t.Fatalf("rebind Station 1 = %v", gotIDs)
		}
		if pVal == "a\x7f" && !slices.Equal(gotIDs, []string{"06", "07"}) {
			t.Fatalf("rebind a\\x7f = %v", gotIDs)
		}
		if pVal == "NoSuchPrefix" && len(gotIDs) != 0 {
			t.Fatalf("rebind NoSuchPrefix = %v", gotIDs)
		}
	}
}

func makeInCall(items []ir.Expr, needle ir.Expr) *ir.Call {
	return &ir.Call{
		Func: "std.in",
		Args: []ir.CallArg{
			{Value: &ir.Array{Items: items}},
			{Value: needle},
		},
		Type: ir.TypeBool,
	}
}

func evalScalarAndBatchSingleRow(
	t *testing.T,
	expr ir.Expr,
	colType eval.ColumnType,
	val record.Value,
	allNull bool,
) (record.Value, error) {
	t.Helper()
	ev, err := eval.NewExprEvaluator(expr, []eval.ColumnType{colType}, nil)
	if err != nil {
		return record.Value{}, err
	}
	scVal, scErr := ev.EvalRow(&eval.EvalContext{Row: eval.SliceRowView{val}})

	ch, err := eval.NewChunk([]eval.ColumnType{colType}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	if allNull {
		if err := ch.Cols[0].AppendNull(); err != nil {
			t.Fatal(err)
		}
		if err := ch.Cols[0].AppendNull(); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := ch.Cols[0].AppendNull(); err != nil {
			t.Fatal(err)
		}
		if err := ch.Cols[0].AppendValue(val); err != nil {
			t.Fatal(err)
		}
	}
	ch.Len = 2
	ch.HasSel = true
	ch.Sel = []uint32{1}
	bVec, bErr := ev.EvalBatch(context.Background(), ch, nil, nil)
	if bErr == nil {
		defer bVec.Close()
	}
	if scErr != nil || bErr != nil {
		if (scErr == nil) != (bErr == nil) {
			t.Fatalf("scalar vs batch error mismatch: scalar=%v batch=%v", scErr, bErr)
		}
		return record.Value{}, scErr
	}
	bv := bVec.GetValue(0)
	eq, err := valcmp.CompareOrder(scVal, bv, valcmp.OrderOptions{})
	if err != nil || eq != 0 || scVal.IsNull() != bv.IsNull() {
		t.Fatalf("scalar=%v vs batch=%v mismatch", scVal, bv)
	}
	return scVal, nil
}

func TestInHashSet_3VLAndAllTypes(t *testing.T) {
	colInt := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeInt}
	colFloat := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeFloat}
	colText := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeText}
	colBool := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeBool}
	colBlob := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeBlob}
	colDate := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeDate}
	colTime := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeTime}
	colTS := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeTimestamp}
	colUUID := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeUUID}
	colEnum1 := &ir.ColumnRef{Index: 0, Name: "x", Type: ir.TypeEnum, EnumID: 1}

	t.Run("empty array always false even on NULL or wrong type", func(t *testing.T) {
		e := makeInCall(nil, colInt)
		for _, v := range []record.Value{record.NullValue(), record.IntValue(5)} {
			got, err := evalScalarAndBatchSingleRow(
				t, e, eval.ColumnType{Type: record.TypeInt, Nullable: true}, v, v.IsNull(),
			)
			if err != nil || got.Type() != record.TypeBool || got.Bool() {
				t.Fatalf("v=%v: got (%v, %v), want false", v, got, err)
			}
		}
		got, err := evalScalarAndBatchSingleRow(
			t,
			makeInCall(nil, colText),
			eval.ColumnType{Type: record.TypeText, Nullable: true},
			record.TextValue("abc"),
			false,
		)
		if err != nil || got.Bool() {
			t.Fatalf("empty array wrong type got (%v, %v), want false", got, err)
		}
	})

	t.Run("all-null array always NULL even on wrong type", func(t *testing.T) {
		items := []ir.Expr{
			&ir.Literal{Type: ir.TypeNull},
			&ir.Literal{Type: ir.TypeNull},
		}
		got, err := evalScalarAndBatchSingleRow(
			t,
			makeInCall(items, colText),
			eval.ColumnType{Type: record.TypeText, Nullable: true},
			record.TextValue("abc"),
			false,
		)
		if err != nil || !got.IsNull() {
			t.Fatalf("all-null got (%v, %v), want NULL", got, err)
		}
	})

	t.Run("hasNull hit=true miss=NULL null-needle=NULL", func(t *testing.T) {
		items := []ir.Expr{
			&ir.Literal{Type: ir.TypeText, Value: "US"},
			&ir.Literal{Type: ir.TypeNull},
			&ir.Literal{Type: ir.TypeText, Value: "DE"},
		}
		expr := makeInCall(items, colText)
		ct := eval.ColumnType{Type: record.TypeText, Nullable: true}

		hit, err := evalScalarAndBatchSingleRow(t, expr, ct, record.TextValue("US"), false)
		if err != nil || hit.IsNull() || !hit.Bool() {
			t.Fatalf("hit = (%v, %v), want true", hit, err)
		}
		miss, err := evalScalarAndBatchSingleRow(t, expr, ct, record.TextValue("JP"), false)
		if err != nil || !miss.IsNull() {
			t.Fatalf("miss with null item = (%v, %v), want NULL", miss, err)
		}
		nul, err := evalScalarAndBatchSingleRow(t, expr, ct, record.NullValue(), true)
		if err != nil || !nul.IsNull() {
			t.Fatalf("null needle = (%v, %v), want NULL", nul, err)
		}
	})

	t.Run("cross-type numeric edge cases including >2^53 and NaN and -0.0", func(t *testing.T) {
		items := []ir.Expr{
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Literal{Type: ir.TypeFloat, Value: math.Copysign(0, -1)},
			&ir.Literal{Type: ir.TypeInt, Value: int64(math.MinInt64)},
			&ir.Literal{Type: ir.TypeFloat, Value: float64(int64(1 << 53))},
			&ir.Literal{Type: ir.TypeInt, Value: int64((1 << 53) + 1)},
			&ir.Literal{Type: ir.TypeFloat, Value: math.NaN()},
			&ir.Literal{Type: ir.TypeFloat, Value: math.Inf(1)},
		}
		eInt := makeInCall(items, colInt)
		eFlt := makeInCall(items, colFloat)
		ctI := eval.ColumnType{Type: record.TypeInt, Nullable: true}
		ctF := eval.ColumnType{Type: record.TypeFloat, Nullable: true}

		check := func(expr ir.Expr, ct eval.ColumnType, v record.Value, want bool) {
			t.Helper()
			got, err := evalScalarAndBatchSingleRow(t, expr, ct, v, false)
			if err != nil || got.IsNull() || got.Bool() != want {
				t.Fatalf("needle %v: got (%v, %v), want %v", v, got, err, want)
			}
		}
		check(eFlt, ctF, record.FloatValue(1.0), true)
		check(eInt, ctI, record.IntValue(0), true)
		check(eFlt, ctF, record.FloatValue(0.0), true)
		check(eFlt, ctF, record.FloatValue(-0x1p63), true)
		check(eInt, ctI, record.IntValue(1<<53), true)
		check(eFlt, ctF, record.FloatValue(float64(int64(1<<53))), true)
		check(eInt, ctI, record.IntValue((1<<53)+3), false)
		check(eFlt, ctF, record.FloatValue(math.NaN()), true)
		check(eFlt, ctF, record.FloatValue(math.Inf(1)), true)
		check(eFlt, ctF, record.FloatValue(math.Inf(-1)), false)
		check(eInt, ctI, record.IntValue(math.MinInt64), true)
		check(eInt, ctI, record.IntValue(999), false)

		// +0x1p63 != math.MaxInt64, and -Inf == -Inf != +Inf.
		edgeNums := makeInCall([]ir.Expr{
			&ir.Literal{Type: ir.TypeFloat, Value: float64(0x1p63)},
			&ir.Literal{Type: ir.TypeFloat, Value: math.Inf(-1)},
		}, colInt)
		check(edgeNums, ctI, record.IntValue(math.MaxInt64), false)
		check(makeInCall([]ir.Expr{
			&ir.Literal{Type: ir.TypeFloat, Value: float64(0x1p63)},
			&ir.Literal{Type: ir.TypeFloat, Value: math.Inf(-1)},
		}, colFloat), ctF, record.FloatValue(math.Inf(-1)), true)
		check(makeInCall([]ir.Expr{
			&ir.Literal{Type: ir.TypeFloat, Value: float64(0x1p63)},
			&ir.Literal{Type: ir.TypeFloat, Value: math.Inf(-1)},
		}, colFloat), ctF, record.FloatValue(math.Inf(1)), false)

		if _, err := evalScalarAndBatchSingleRow(
			t, makeInCall(items, colText),
			eval.ColumnType{Type: record.TypeText, Nullable: true},
			record.TextValue("1"), false,
		); !errors.Is(err, record.ErrTypeMismatch) {
			t.Fatalf("text in numeric err = %v, want ErrTypeMismatch", err)
		}
		gotAllNull, err := evalScalarAndBatchSingleRow(
			t, makeInCall(items, colText),
			eval.ColumnType{Type: record.TypeText, Nullable: true},
			record.NullValue(), true,
		)
		if err != nil || !gotAllNull.IsNull() {
			t.Fatalf("all-NULL wrong-type column got (%v, %v), want NULL", gotAllNull, err)
		}
	})

	t.Run("enum mismatch vs NULL, same-EnumID hit/miss, and mixed enum items fallback", func(t *testing.T) {
		sameEnum := makeInCall([]ir.Expr{
			&ir.EnumRef{EnumID: 1, Value: 5, Type: ir.TypeEnum},
			&ir.EnumRef{EnumID: 1, Value: 8, Type: ir.TypeEnum},
		}, colEnum1)
		ctEnum := eval.ColumnType{Type: record.TypeEnum, Nullable: true}
		sameHit, err := evalScalarAndBatchSingleRow(t, sameEnum, ctEnum, record.EnumValue(5), false)
		if err != nil || !sameHit.Bool() {
			t.Fatalf("same enum hit = (%v, %v)", sameHit, err)
		}
		sameMiss, err := evalScalarAndBatchSingleRow(t, sameEnum, ctEnum, record.EnumValue(9), false)
		if err != nil || sameMiss.Bool() {
			t.Fatalf("same enum miss = (%v, %v)", sameMiss, err)
		}

		items := []ir.Expr{
			&ir.EnumRef{EnumID: 2, Value: 7, Type: ir.TypeEnum},
		}
		exprMismatch := makeInCall(items, colEnum1)
		if _, err := evalScalarAndBatchSingleRow(t, exprMismatch, ctEnum, record.EnumValue(7), false); !errors.Is(
			err, record.ErrTypeMismatch,
		) {
			t.Fatalf("enum mismatch non-null err = %v, want ErrTypeMismatch", err)
		}
		gotNull, err := evalScalarAndBatchSingleRow(t, exprMismatch, ctEnum, record.NullValue(), true)
		if err != nil || !gotNull.IsNull() {
			t.Fatalf("enum mismatch NULL got (%v, %v), want NULL", gotNull, err)
		}

		mixedExpr := makeInCall([]ir.Expr{
			&ir.EnumRef{EnumID: 1, Value: 5, Type: ir.TypeEnum},
			&ir.EnumRef{EnumID: 2, Value: 7, Type: ir.TypeEnum},
		}, colEnum1)
		hit, err := evalScalarAndBatchSingleRow(t, mixedExpr, ctEnum, record.EnumValue(5), false)
		if err != nil || !hit.Bool() {
			t.Fatalf("mixed enum hit = (%v, %v)", hit, err)
		}
		if _, err := evalScalarAndBatchSingleRow(t, mixedExpr, ctEnum, record.EnumValue(9), false); !errors.Is(
			err, record.ErrTypeMismatch,
		) {
			t.Fatalf("mixed enum miss err = %v, want ErrTypeMismatch", err)
		}
	})

	t.Run("heterogeneous, param, and faulting short-circuit preservation", func(t *testing.T) {
		hetero := makeInCall([]ir.Expr{
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Literal{Type: ir.TypeText, Value: "bad"},
		}, colInt)
		ctInt := eval.ColumnType{Type: record.TypeInt, Nullable: true}
		hit, err := evalScalarAndBatchSingleRow(t, hetero, ctInt, record.IntValue(1), false)
		if err != nil || !hit.Bool() {
			t.Fatalf("hetero short-circuit hit = (%v, %v)", hit, err)
		}
		if _, err := evalScalarAndBatchSingleRow(t, hetero, ctInt, record.IntValue(2), false); !errors.Is(
			err, record.ErrTypeMismatch,
		) {
			t.Fatalf("hetero miss err = %v, want ErrTypeMismatch", err)
		}

		faultItem := makeInCall([]ir.Expr{
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Call{
				Func: "std.div_i",
				Args: []ir.CallArg{
					{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
					{Value: &ir.Literal{Type: ir.TypeInt, Value: int64(0)}},
				},
				Type: ir.TypeInt,
			},
		}, colInt)
		hit2, err := evalScalarAndBatchSingleRow(t, faultItem, ctInt, record.IntValue(1), false)
		if err != nil || !hit2.Bool() {
			t.Fatalf("fault short-circuit hit = (%v, %v)", hit2, err)
		}
		if _, err := evalScalarAndBatchSingleRow(t, faultItem, ctInt, record.IntValue(2), false); !errors.Is(
			err, eval.ErrDivisionByZero,
		) {
			t.Fatalf("fault miss err = %v, want ErrDivisionByZero", err)
		}

		paramItem := makeInCall([]ir.Expr{
			&ir.Literal{Type: ir.TypeInt, Value: int64(1)},
			&ir.Param{Index: 1, Type: ir.TypeInt},
		}, colInt)
		res, err := eval.EvalScalar(
			paramItem,
			&eval.EvalContext{Row: eval.SliceRowView{record.IntValue(9)}, Params: eval.Params{record.IntValue(9)}},
		)
		if err != nil || !res.Bool() {
			t.Fatalf("param item match = (%v, %v)", res, err)
		}

		// TOAST needle rejection on compiled IN set.
		toastExpr := makeInCall([]ir.Expr{&ir.Literal{Type: ir.TypeText, Value: "abc"}}, colText)
		tv, err := record.ToastValue(record.TypeText, record.ToastPointer{
			FirstPageID:  page.ID(99),
			TotalByteLen: 2048,
			ChunkCount:   1,
			PlainCRC32C:  1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eval.EvalScalar(toastExpr, &eval.EvalContext{Row: eval.SliceRowView{tv}}); !errors.Is(
			err, record.ErrInvalidArgument,
		) {
			t.Fatalf("toast needle err = %v, want ErrInvalidArgument", err)
		}
	})

	t.Run("batch sub-expr, dynamic TypeNull json.get, and n=0 empty sel", func(t *testing.T) {
		subExpr := makeInCall(
			[]ir.Expr{
				&ir.Literal{Type: ir.TypeText, Value: "us"},
				&ir.Literal{Type: ir.TypeText, Value: "de"},
			},
			&ir.Call{Func: "std.text.lower", Args: []ir.CallArg{{Value: colText}}, Type: ir.TypeText},
		)
		ctText := eval.ColumnType{Type: record.TypeText, Nullable: true}
		gotHit, err := evalScalarAndBatchSingleRow(t, subExpr, ctText, record.TextValue("US"), false)
		if err != nil || !gotHit.Bool() {
			t.Fatalf("sub-expr hit = (%v, %v)", gotHit, err)
		}
		gotMiss, err := evalScalarAndBatchSingleRow(t, subExpr, ctText, record.TextValue("JP"), false)
		if err != nil || gotMiss.Bool() {
			t.Fatalf("sub-expr miss = (%v, %v)", gotMiss, err)
		}

		// Empty selection (n == 0) returns 0-row vector even with invalid column index.
		ctInt := eval.ColumnType{Type: record.TypeInt, Nullable: true}
		evEmptySel, err := eval.NewExprEvaluator(
			makeInCall(
				[]ir.Expr{&ir.Literal{Type: ir.TypeInt, Value: int64(1)}},
				&ir.ColumnRef{Index: 99, Type: ir.TypeInt},
			),
			[]eval.ColumnType{ctInt},
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		emptyCh, err := eval.NewChunk([]eval.ColumnType{ctInt}, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer emptyCh.Close()
		emptyCh.HasSel = true
		emptyCh.Sel = []uint32{}
		emptyVec, err := evEmptySel.EvalBatch(context.Background(), emptyCh, nil, nil)
		if err != nil {
			t.Fatalf("empty sel EvalBatch: %v", err)
		}
		emptyVec.Close()

		// Dynamic json.get needle exercises TypeNull batch fallback.
		colJSON := &ir.ColumnRef{Index: 0, Name: "doc", Type: ir.TypeJSON}
		jsonIn := makeInCall(
			[]ir.Expr{
				&ir.Literal{Type: ir.TypeText, Value: "go"},
				&ir.Literal{Type: ir.TypeText, Value: "rust"},
			},
			&ir.Call{
				Func: "std.json.get",
				Args: []ir.CallArg{{Value: &ir.Literal{Type: ir.TypeText, Value: "$.tag"}}, {Value: colJSON}},
				Type: ir.TypeUnknown,
			},
		)
		jb, err := jsonb.Encode([]byte(`{"tag":"go"}`))
		if err != nil {
			t.Fatal(err)
		}
		ctJSON := eval.ColumnType{Type: record.TypeJSON, Nullable: true}
		gotJSON, err := evalScalarAndBatchSingleRow(t, jsonIn, ctJSON, mustJSONBVal(t, jb), false)
		if err != nil || !gotJSON.Bool() {
			t.Fatalf("dynamic json.get IN = (%v, %v)", gotJSON, err)
		}
	})

	t.Run("all scalar types", func(t *testing.T) {
		var u1, u2 [16]byte
		u1[0], u2[0] = 1, 2
		dt1 := int32(19000)
		tm1 := int64(3600 * 1e9)
		ts1 := time.Unix(1700000000, 123456000).UTC()

		checks := []struct {
			expr ir.Expr
			ct   eval.ColumnType
			hit  record.Value
			miss record.Value
		}{
			{
				makeInCall([]ir.Expr{&ir.Literal{Type: ir.TypeBool, Value: true}}, colBool),
				eval.ColumnType{Type: record.TypeBool, Nullable: true},
				record.BoolValue(true), record.BoolValue(false),
			},
			{
				makeInCall([]ir.Expr{&ir.BlobLit{Data: []byte{1, 2, 3}}}, colBlob),
				eval.ColumnType{Type: record.TypeBlob, Nullable: true},
				record.BlobValue([]byte{1, 2, 3}), record.BlobValue([]byte{4}),
			},
			{
				makeInCall([]ir.Expr{&ir.Literal{Type: ir.TypeDate, Value: dt1}}, colDate),
				eval.ColumnType{Type: record.TypeDate, Nullable: true},
				record.DateValue(dt1), record.DateValue(dt1 + 1),
			},
			{
				makeInCall([]ir.Expr{&ir.Literal{Type: ir.TypeTime, Value: tm1}}, colTime),
				eval.ColumnType{Type: record.TypeTime, Nullable: true},
				mustTimeVal(t, tm1), mustTimeVal(t, tm1+1),
			},
			{
				makeInCall(
					[]ir.Expr{&ir.Literal{Type: ir.TypeTimestamp, Value: ts1.Format(time.RFC3339Nano)}},
					colTS,
				),
				eval.ColumnType{Type: record.TypeTimestamp, Nullable: true},
				mustTSVal(t, ts1.Unix(), uint32(ts1.Nanosecond())), mustTSVal(t, ts1.Unix()+1, 0),
			},
			{
				makeInCall([]ir.Expr{&ir.Literal{Type: ir.TypeUUID, Value: u1}}, colUUID),
				eval.ColumnType{Type: record.TypeUUID, Nullable: true},
				record.UUIDValue(u1), record.UUIDValue(u2),
			},
		}
		for _, tc := range checks {
			h, err := evalScalarAndBatchSingleRow(t, tc.expr, tc.ct, tc.hit, false)
			if err != nil || !h.Bool() {
				t.Fatalf("hit %v: (%v, %v)", tc.hit, h, err)
			}
			m, err := evalScalarAndBatchSingleRow(t, tc.expr, tc.ct, tc.miss, false)
			if err != nil || m.Bool() {
				t.Fatalf("miss %v: (%v, %v)", tc.miss, m, err)
			}
		}
	})

	t.Run("batch TypeText IN zero per-row allocs and concurrent -race", func(t *testing.T) {
		items := []ir.Expr{
			&ir.Literal{Type: ir.TypeText, Value: "US"},
			&ir.Literal{Type: ir.TypeText, Value: "DE"},
			&ir.Literal{Type: ir.TypeText, Value: "FR"},
			&ir.Literal{Type: ir.TypeText, Value: "GB"},
			&ir.Literal{Type: ir.TypeText, Value: "BR"},
			&ir.Literal{Type: ir.TypeText, Value: "JP"},
		}
		expr := makeInCall(items, colText)
		ct := eval.ColumnType{Type: record.TypeText, Nullable: true}
		ev, err := eval.NewExprEvaluator(expr, []eval.ColumnType{ct}, nil)
		if err != nil {
			t.Fatal(err)
		}

		ch, err := eval.NewChunk([]eval.ColumnType{ct}, 1000, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ch.Close()
		vals := []string{"US", "CA", "DE", "IT", "FR", "ES"}
		for i := range 1000 {
			if err := ch.Cols[0].AppendValue(record.TextValue(vals[i%len(vals)])); err != nil {
				t.Fatal(err)
			}
		}
		ch.Len = 1000

		var dstSel []uint32
		allocs := testing.AllocsPerRun(20, func() {
			var err error
			dstSel, err = ev.EvalFilter(context.Background(), ch, dstSel[:0], nil)
			if err != nil {
				t.Fatal(err)
			}
		})
		if len(dstSel) != 500 {
			t.Fatalf("matched = %d, want 500", len(dstSel))
		}
		if allocs > 10 {
			t.Fatalf("TypeText IN EvalFilter allocs/run = %.1f, want <= 10 (no per-row string allocs)", allocs)
		}

		var wg sync.WaitGroup
		for g := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				localSel := make([]uint32, 0, 500)
				for range 20 {
					var err error
					localSel, err = ev.EvalFilter(context.Background(), ch, localSel[:0], nil)
					if err != nil || len(localSel) != 500 {
						t.Errorf("goroutine %d err=%v len=%d", id, err, len(localSel))
						return
					}
				}
			}(g)
		}
		wg.Wait()
	})
}

func mustTimeVal(t *testing.T, nanos int64) record.Value {
	t.Helper()
	v, err := record.TimeValue(nanos)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustTSVal(t *testing.T, sec int64, nsec uint32) record.Value {
	t.Helper()
	v, err := record.TimestampValue(sec, nsec)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustJSONBVal(t *testing.T, bin []byte) record.Value {
	t.Helper()
	v, err := record.JSONBValue(bin)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
