package exec_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

func TestExecWindow_RankingAndNavigation(t *testing.T) {
	cat := buildExecTestDB(t, 64*4096, 0, false).cat
	cols := []prql.Column{
		{Name: "grp", Type: prql.TypeText},
		{Name: "ord", Type: prql.TypeInt},
		{Name: "val", Type: prql.TypeInt},
	}
	litText := func(s string) prql.Expr { return &prql.Literal{Value: s, Type: prql.TypeText} }
	litInt := func(n int64) prql.Expr { return &prql.Literal{Value: n, Type: prql.TypeInt} }
	litNull := func() prql.Expr { return &prql.Literal{Value: nil, Type: prql.TypeNull} }

	rows := [][]prql.Expr{
		{litNull(), litInt(2), litInt(20)},
		{litText("a"), litInt(1), litInt(10)},
		{litText("a"), litInt(1), litInt(15)},
		{litText("a"), litInt(3), litInt(30)},
		{litNull(), litInt(1), litInt(5)},
	}

	p := &prql.Pipeline{
		Relation: &prql.Relation{Columns: cols, Rows: rows},
		Columns: append(append([]prql.Column(nil), cols...),
			prql.Column{Name: "rn", Type: prql.TypeInt},
			prql.Column{Name: "rk", Type: prql.TypeInt},
			prql.Column{Name: "drk", Type: prql.TypeInt},
			prql.Column{Name: "fst", Type: prql.TypeInt},
			prql.Column{Name: "lst", Type: prql.TypeInt},
			prql.Column{Name: "prev", Type: prql.TypeInt},
			prql.Column{Name: "nxt", Type: prql.TypeInt},
			prql.Column{Name: "lag2def", Type: prql.TypeInt},
		),
		Transforms: []prql.Transform{
			&prql.Group{
				Keys: []prql.Assignment{
					{Name: "grp", Value: &prql.ColumnRef{Index: 0, Name: "grp", Type: prql.TypeText}},
				},
				Body: &prql.Window{
					Order: []prql.SortField{
						{Expr: &prql.ColumnRef{Index: 1, Name: "ord", Type: prql.TypeInt}},
					},
					Assignments: []prql.Assignment{
						{Name: "rn", Value: &prql.Call{Func: "std.row_number", Type: prql.TypeInt}},
						{Name: "rk", Value: &prql.Call{Func: "std.rank", Type: prql.TypeInt}},
						{Name: "drk", Value: &prql.Call{Func: "std.rank_dense", Type: prql.TypeInt}},
						{
							Name: "fst",
							Value: &prql.Call{
								Func: "std.first",
								Args: []prql.CallArg{
									{Value: &prql.ColumnRef{Index: 2, Name: "val", Type: prql.TypeInt}},
								},
								Type: prql.TypeInt,
							},
						},
						{
							Name: "lst",
							Value: &prql.Call{
								Func: "std.last",
								Args: []prql.CallArg{
									{Value: &prql.ColumnRef{Index: 2, Name: "val", Type: prql.TypeInt}},
								},
								Type: prql.TypeInt,
							},
						},
						{
							Name: "prev",
							Value: &prql.Call{
								Func: "std.lag",
								Args: []prql.CallArg{
									{Value: &prql.ColumnRef{Index: 2, Name: "val", Type: prql.TypeInt}},
								},
								Type: prql.TypeInt,
							},
						},
						{
							Name: "nxt",
							Value: &prql.Call{
								Func: "std.lead",
								Args: []prql.CallArg{
									{Value: &prql.ColumnRef{Index: 2, Name: "val", Type: prql.TypeInt}},
								},
								Type: prql.TypeInt,
							},
						},
						{Name: "lag2def", Value: &prql.Call{
							Func: "std.lag",
							Args: []prql.CallArg{
								{Value: &prql.ColumnRef{Index: 2, Name: "val", Type: prql.TypeInt}},
								{Value: litInt(2)},
								{Value: litInt(-1)},
							},
							Type: prql.TypeInt,
						}},
					},
				},
			},
		},
	}

	got, _ := runPipeline(t, p, cat, nil, nil)
	if len(got) != 5 {
		t.Fatalf("got %d rows, want 5", len(got))
	}
	// First seen partition is NULL (rows with ord 1 -> val 5, ord 2 -> val 20).
	if !got[0][0].IsNull() || got[0][2].Int64() != 5 || got[0][3].Int64() != 1 || got[0][6].Int64() != 5 ||
		got[0][7].Int64() != 20 ||
		!got[0][8].IsNull() ||
		got[0][9].Int64() != 20 ||
		got[0][10].Int64() != -1 {
		t.Fatalf("row 0 (NULL part) = %+v", got[0])
	}
	// Partition "a": ord=(1,1,3), val=(10,15,30) -> rn=(1,2,3), rk=(1,1,3), drk=(1,1,2)
	if got[2][0].Text() != "a" || got[2][3].Int64() != 1 || got[2][4].Int64() != 1 || got[2][5].Int64() != 1 ||
		got[2][9].Int64() != 15 {
		t.Fatalf("row 2 = %+v", got[2])
	}
	if got[4][3].Int64() != 3 || got[4][4].Int64() != 3 || got[4][5].Int64() != 2 || got[4][8].Int64() != 15 ||
		!got[4][9].IsNull() ||
		got[4][10].Int64() != 10 {
		t.Fatalf("row 4 = %+v", got[4])
	}
}

func TestExecWindow_FrameRowsAndAllAggregates(t *testing.T) {
	cat := buildExecTestDB(t, 64*4096, 0, false).cat
	cols := []prql.Column{
		{Name: "id", Type: prql.TypeInt},
		{Name: "x", Type: prql.TypeInt},
		{Name: "flag", Type: prql.TypeBool},
	}
	litInt := func(n int64) prql.Expr { return &prql.Literal{Value: n, Type: prql.TypeInt} }
	litBool := func(b bool) prql.Expr { return &prql.Literal{Value: b, Type: prql.TypeBool} }
	rows := [][]prql.Expr{
		{litInt(1), litInt(10), litBool(true)},
		{litInt(2), litInt(10), litBool(false)},
		{litInt(3), litInt(20), litBool(true)},
		{litInt(4), litInt(30), litBool(true)},
	}

	colX := &prql.ColumnRef{Index: 1, Name: "x", Type: prql.TypeInt}
	colFlag := &prql.ColumnRef{Index: 2, Name: "flag", Type: prql.TypeBool}

	// rolling:2 (rows:-1..0)
	sMinus1, eZero := -1.0, 0.0
	pRoll := &prql.Pipeline{
		Relation: &prql.Relation{Columns: cols, Rows: rows},
		Columns: append(append([]prql.Column(nil), cols...),
			prql.Column{Name: "cnt", Type: prql.TypeInt},
			prql.Column{Name: "cd", Type: prql.TypeInt},
			prql.Column{Name: "sm", Type: prql.TypeInt},
			prql.Column{Name: "mn", Type: prql.TypeInt},
			prql.Column{Name: "mx", Type: prql.TypeInt},
			prql.Column{Name: "avg", Type: prql.TypeFloat},
			prql.Column{Name: "sd", Type: prql.TypeFloat},
			prql.Column{Name: "anyf", Type: prql.TypeBool},
			prql.Column{Name: "allf", Type: prql.TypeBool},
			prql.Column{Name: "arr", Type: prql.TypeJSON},
			prql.Column{Name: "fst", Type: prql.TypeInt},
			prql.Column{Name: "lst", Type: prql.TypeInt},
		),
		Transforms: []prql.Transform{
			&prql.Window{
				Order: []prql.SortField{{Expr: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}}},
				Frame: &prql.WindowFrame{Kind: prql.FrameRows, Start: &sMinus1, End: &eZero},
				Assignments: []prql.Assignment{
					{
						Name:  "cnt",
						Value: &prql.Call{Func: "std.count", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name: "cd",
						Value: &prql.Call{
							Func: "std.count_distinct",
							Args: []prql.CallArg{{Value: colX}},
							Type: prql.TypeInt,
						},
					},
					{
						Name:  "sm",
						Value: &prql.Call{Func: "std.sum", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name:  "mn",
						Value: &prql.Call{Func: "std.min", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name:  "mx",
						Value: &prql.Call{Func: "std.max", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name: "avg",
						Value: &prql.Call{
							Func: "std.average",
							Args: []prql.CallArg{{Value: colX}},
							Type: prql.TypeFloat,
						},
					},
					{
						Name: "sd",
						Value: &prql.Call{
							Func: "std.stddev",
							Args: []prql.CallArg{{Value: colX}},
							Type: prql.TypeFloat,
						},
					},
					{
						Name:  "anyf",
						Value: &prql.Call{Func: "std.any", Args: []prql.CallArg{{Value: colFlag}}, Type: prql.TypeBool},
					},
					{
						Name:  "allf",
						Value: &prql.Call{Func: "std.all", Args: []prql.CallArg{{Value: colFlag}}, Type: prql.TypeBool},
					},
					{
						Name: "arr",
						Value: &prql.Call{
							Func: "std.concat_array",
							Args: []prql.CallArg{{Value: colX}},
							Type: prql.TypeJSON,
						},
					},
					{
						Name:  "fst",
						Value: &prql.Call{Func: "std.first", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name:  "lst",
						Value: &prql.Call{Func: "std.last", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
				},
			},
		},
	}

	got, _ := runPipeline(t, pRoll, cat, nil, nil)
	if len(got) != 4 {
		t.Fatalf("got %d rows, want 4", len(got))
	}
	// Row 1 (frame rows 0..1: x=[10,10], flag=[true,false]): cnt=2, cd=1, sm=20, avg=10, sd=0, any=true, all=false
	if got[1][3].Int64() != 2 || got[1][4].Int64() != 1 || got[1][5].Int64() != 20 ||
		got[1][8].Float64() != 10.0 || got[1][9].Float64() != 0.0 || !got[1][10].Bool() || got[1][11].Bool() {
		t.Fatalf("rolling row 1 = %+v", got[1])
	}

	// Out-of-bounds positive frame: rows:1..2 on last row -> empty frame (cnt=0, sm=NULL, fst=NULL, lst=NULL).
	p1, p2 := 1.0, 2.0
	pOOB := &prql.Pipeline{
		Relation: &prql.Relation{Columns: cols, Rows: rows},
		Columns: append(append([]prql.Column(nil), cols...),
			prql.Column{Name: "cnt", Type: prql.TypeInt},
			prql.Column{Name: "sm", Type: prql.TypeInt},
			prql.Column{Name: "fst", Type: prql.TypeInt},
			prql.Column{Name: "lst", Type: prql.TypeInt},
		),
		Transforms: []prql.Transform{
			&prql.Window{
				Order: []prql.SortField{{Expr: &prql.ColumnRef{Index: 0, Name: "id", Type: prql.TypeInt}}},
				Frame: &prql.WindowFrame{Kind: prql.FrameRows, Start: &p1, End: &p2},
				Assignments: []prql.Assignment{
					{
						Name:  "cnt",
						Value: &prql.Call{Func: "std.count", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name:  "sm",
						Value: &prql.Call{Func: "std.sum", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name:  "fst",
						Value: &prql.Call{Func: "std.first", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
					{
						Name:  "lst",
						Value: &prql.Call{Func: "std.last", Args: []prql.CallArg{{Value: colX}}, Type: prql.TypeInt},
					},
				},
			},
		},
	}
	gotOOB, _ := runPipeline(t, pOOB, cat, nil, nil)
	last := gotOOB[3]
	if last[3].Int64() != 0 || !last[4].IsNull() || !last[5].IsNull() || !last[6].IsNull() {
		t.Fatalf("last row OOB frame = %+v, want cnt=0 and NULLs", last)
	}
}

func TestExecWindow_FrameRangePeersNullsAndDesc(t *testing.T) {
	cat := buildExecTestDB(t, 64*4096, 0, false).cat
	cols := []prql.Column{
		{Name: "k", Type: prql.TypeFloat},
		{Name: "v", Type: prql.TypeInt},
	}
	litF := func(f float64) prql.Expr { return &prql.Literal{Value: f, Type: prql.TypeFloat} }
	litI := func(n int64) prql.Expr { return &prql.Literal{Value: n, Type: prql.TypeInt} }
	litN := func() prql.Expr { return &prql.Literal{Value: nil, Type: prql.TypeNull} }

	rows := [][]prql.Expr{
		{litF(1.0), litI(10)},
		{litF(2.0), litI(20)},
		{litF(2.0), litI(30)},
		{litF(5.0), litI(50)},
		{litN(), litI(100)},
		{litN(), litI(200)},
	}
	// ASC range:-1..1 (both Start and End non-zero, exercising searchRangeLower + searchRangeUpper):
	sM1, e0, sP1 := -1.0, 0.0, 1.0
	pAscRange := &prql.Pipeline{
		Relation: &prql.Relation{Columns: cols, Rows: rows},
		Columns:  append(append([]prql.Column(nil), cols...), prql.Column{Name: "sm", Type: prql.TypeInt}),
		Transforms: []prql.Transform{
			&prql.Window{
				Order: []prql.SortField{
					{Expr: &prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeFloat}, Desc: false},
				},
				Frame: &prql.WindowFrame{Kind: prql.FrameRange, Start: &sM1, End: &sP1},
				Assignments: []prql.Assignment{
					{
						Name: "sm",
						Value: &prql.Call{
							Func: "std.sum",
							Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 1, Name: "v", Type: prql.TypeInt}}},
							Type: prql.TypeInt,
						},
					},
				},
			},
		},
	}
	gotAscRange, _ := runPipeline(t, pAscRange, cat, nil, nil)
	// k=1.0 -> [1,2,2]=60; k=2.0 -> [1,2,2]=60; k=5.0 -> [5]=50; NULL -> 300
	wantAscRange := []int64{60, 60, 60, 50, 300, 300}
	for i, w := range wantAscRange {
		if gotAscRange[i][2].Int64() != w {
			t.Fatalf("ASC range:-1..1 row %d sum = %d, want %d", i, gotAscRange[i][2].Int64(), w)
		}
	}

	// ASC range:-1..0:
	// k=1.0 -> [1.0] -> sum=10
	// k=2.0 -> [1.0, 2.0, 2.0] -> sum=60 (both peers included!)
	// k=5.0 -> [5.0] -> sum=50
	// k=NULL -> [NULL, NULL] -> sum=300 (NULL only matches NULL peers!)
	pAsc := &prql.Pipeline{
		Relation: &prql.Relation{Columns: cols, Rows: rows},
		Columns:  append(append([]prql.Column(nil), cols...), prql.Column{Name: "sm", Type: prql.TypeInt}),
		Transforms: []prql.Transform{
			&prql.Window{
				Order: []prql.SortField{
					{Expr: &prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeFloat}, Desc: false},
				},
				Frame: &prql.WindowFrame{Kind: prql.FrameRange, Start: &sM1, End: &e0},
				Assignments: []prql.Assignment{
					{
						Name: "sm",
						Value: &prql.Call{
							Func: "std.sum",
							Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 1, Name: "v", Type: prql.TypeInt}}},
							Type: prql.TypeInt,
						},
					},
				},
			},
		},
	}
	gotAsc, _ := runPipeline(t, pAsc, cat, nil, nil)
	wantAsc := []int64{10, 60, 60, 50, 300, 300}
	for i, w := range wantAsc {
		if gotAsc[i][2].Int64() != w {
			t.Fatalf("ASC range row %d sum = %d, want %d (row=%+v)", i, gotAsc[i][2].Int64(), w, gotAsc[i])
		}
	}

	// DESC range:-1..0 on [5.0, 2.0, 2.0, 1.0, NULL, NULL]:
	// k=5.0 -> [5.0] -> 50
	// k=2.0 -> [2.0, 2.0] -> 50 (5.0 is 3 away)
	// k=1.0 -> [2.0, 2.0, 1.0] -> 60 (1.0+1 = 2.0)
	// k=NULL -> [NULL, NULL] -> 300
	pDesc := &prql.Pipeline{
		Relation: &prql.Relation{Columns: cols, Rows: rows},
		Columns:  append(append([]prql.Column(nil), cols...), prql.Column{Name: "sm", Type: prql.TypeInt}),
		Transforms: []prql.Transform{
			&prql.Window{
				Order: []prql.SortField{{Expr: &prql.ColumnRef{Index: 0, Name: "k", Type: prql.TypeFloat}, Desc: true}},
				Frame: &prql.WindowFrame{Kind: prql.FrameRange, Start: &sM1, End: &e0},
				Assignments: []prql.Assignment{
					{
						Name: "sm",
						Value: &prql.Call{
							Func: "std.sum",
							Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 1, Name: "v", Type: prql.TypeInt}}},
							Type: prql.TypeInt,
						},
					},
				},
			},
		},
	}
	gotDesc, _ := runPipeline(t, pDesc, cat, nil, nil)
	wantDesc := []int64{50, 50, 50, 60, 300, 300}
	for i, w := range wantDesc {
		if gotDesc[i][2].Int64() != w {
			t.Fatalf("DESC range row %d sum = %d, want %d (row=%+v)", i, gotDesc[i][2].Int64(), w, gotDesc[i])
		}
	}

	// expanding:true (rows:..0) and Date FrameRange (range:-2..0 days).
	dCols := []prql.Column{{Name: "d", Type: prql.TypeDate}, {Name: "v", Type: prql.TypeInt}}
	dRows := [][]prql.Expr{
		{&prql.Literal{Value: int32(10), Type: prql.TypeDate}, litI(1)},
		{&prql.Literal{Value: int32(12), Type: prql.TypeDate}, litI(2)},
		{&prql.Literal{Value: int32(15), Type: prql.TypeDate}, litI(4)},
	}
	sM2 := -2.0
	pDate := &prql.Pipeline{
		Relation: &prql.Relation{Columns: dCols, Rows: dRows},
		Columns:  append(append([]prql.Column(nil), dCols...), prql.Column{Name: "sm", Type: prql.TypeInt}),
		Transforms: []prql.Transform{
			&prql.Window{
				Order: []prql.SortField{{Expr: &prql.ColumnRef{Index: 0, Name: "d", Type: prql.TypeDate}}},
				Frame: &prql.WindowFrame{Kind: prql.FrameRange, Start: &sM2, End: &e0},
				Assignments: []prql.Assignment{
					{
						Name: "sm",
						Value: &prql.Call{
							Func: "std.sum",
							Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 1, Name: "v", Type: prql.TypeInt}}},
							Type: prql.TypeInt,
						},
					},
				},
			},
		},
	}
	gotDate, _ := runPipeline(t, pDate, cat, nil, nil)
	if gotDate[0][2].Int64() != 1 || gotDate[1][2].Int64() != 3 || gotDate[2][2].Int64() != 4 {
		t.Fatalf("Date FrameRange sums = %+v, want [1, 3, 4]", gotDate)
	}

	pExp := &prql.Pipeline{
		Relation: &prql.Relation{Columns: dCols, Rows: dRows},
		Columns:  append(append([]prql.Column(nil), dCols...), prql.Column{Name: "sm", Type: prql.TypeInt}),
		Transforms: []prql.Transform{
			&prql.Window{
				Order: []prql.SortField{{Expr: &prql.ColumnRef{Index: 0, Name: "d", Type: prql.TypeDate}}},
				Frame: &prql.WindowFrame{Kind: prql.FrameRows, Start: nil, End: &e0},
				Assignments: []prql.Assignment{
					{
						Name: "sm",
						Value: &prql.Call{
							Func: "std.sum",
							Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 1, Name: "v", Type: prql.TypeInt}}},
							Type: prql.TypeInt,
						},
					},
				},
			},
		},
	}
	gotExp, _ := runPipeline(t, pExp, cat, nil, nil)
	if gotExp[0][2].Int64() != 1 || gotExp[1][2].Int64() != 3 || gotExp[2][2].Int64() != 7 {
		t.Fatalf("expanding sums = %+v, want [1, 3, 7]", gotExp)
	}
}

func TestExecWindow_CompositePostExprFilterAndLargeHasSel(t *testing.T) {
	db := buildExecTestDB(t, 64*4096, 1500, false)
	pr := openReadTx(t, db.pager)

	// Composite post-window expression: diff = age - lag age, filtered > 0 on > 1024 rows with HasSel!
	p, err := prql.CompileQuery(
		`from users | filter id > 100 | sort { id } | derive { diff = age - (lag age) } | filter diff != null`,
		db.cat,
	)
	if err != nil {
		t.Fatalf("CompileQuery: %v", err)
	}
	rows, _ := runPipeline(t, p, db.cat, pr, nil)
	// users has id 1..1500; id > 100 gives 1400 rows; lag age is null on row 0 -> 1399 rows.
	if len(rows) != 1399 {
		t.Fatalf("got %d rows, want 1399", len(rows))
	}
}

func TestExecSetOp_AppendAndByNameStreaming(t *testing.T) {
	db := buildExecTestDB(t, 64*4096, 1500, false)
	pr := openReadTx(t, db.pager)

	// Streaming Append > 1024 rows (1500 + 1500 = 3000 rows) inside tight WorkMem (128 KiB)!
	// Must succeed because Append streams in O(batch) memory without materializing all rows.
	pStream, err := prql.CompileQuery(
		`from users | select { id, bio, score } | append (from users | select { id, bio, score })`,
		db.cat,
	)
	if err != nil {
		t.Fatalf("CompileQuery: %v", err)
	}
	tightMem := exec.NewMemoryAccount(128<<10, nil)
	rows, _ := runPipeline(t, pStream, db.cat, pr, &exec.ExecContext{Mem: tightMem})
	if len(rows) != 3000 {
		t.Fatalf("got %d rows, want 3000", len(rows))
	}
	if tightMem.Used() != 0 {
		t.Fatalf("Mem.Used() = %d, want 0 after Close", tightMem.Used())
	}

	// append by:name with missing columns (NULL) and int -> float widening.
	pByName := &prql.Pipeline{
		Relation: &prql.Relation{
			Columns: []prql.Column{
				{Name: "id", Type: prql.TypeInt},
				{Name: "v", Type: prql.TypeInt},
			},
			Rows: [][]prql.Expr{
				{
					&prql.Literal{Value: int64(1), Type: prql.TypeInt},
					&prql.Literal{Value: int64(10), Type: prql.TypeInt},
				},
			},
		},
		Columns: []prql.Column{
			{Name: "id", Type: prql.TypeInt},
			{Name: "v", Type: prql.TypeFloat},
			{Name: "extra", Type: prql.TypeText},
		},
		Transforms: []prql.Transform{
			&prql.SetOp{
				Kind:   "append",
				ByName: true,
				Relation: &prql.Pipeline{
					Relation: &prql.Relation{
						Columns: []prql.Column{
							{Name: "extra", Type: prql.TypeText},
							{Name: "v", Type: prql.TypeFloat},
							{Name: "id", Type: prql.TypeInt},
						},
						Rows: [][]prql.Expr{
							{
								&prql.Literal{Value: "hi", Type: prql.TypeText},
								&prql.Literal{Value: 2.5, Type: prql.TypeFloat},
								&prql.Literal{Value: int64(2), Type: prql.TypeInt},
							},
						},
					},
					Columns: []prql.Column{
						{Name: "extra", Type: prql.TypeText},
						{Name: "v", Type: prql.TypeFloat},
						{Name: "id", Type: prql.TypeInt},
					},
				},
			},
		},
	}
	bnRows, _ := runPipeline(t, pByName, db.cat, nil, nil)
	if len(bnRows) != 2 {
		t.Fatalf("by:name rows = %d, want 2", len(bnRows))
	}
	if bnRows[0][0].Int64() != 1 || bnRows[0][1].Float64() != 10.0 || !bnRows[0][2].IsNull() {
		t.Fatalf("by:name row 0 = %+v", bnRows[0])
	}
	if bnRows[1][0].Int64() != 2 || bnRows[1][1].Float64() != 2.5 || bnRows[1][2].Text() != "hi" {
		t.Fatalf("by:name row 1 = %+v", bnRows[1])
	}
}

func TestExecSetOp_RemoveAndIntersectMultiset(t *testing.T) {
	cat := buildExecTestDB(t, 64*4096, 0, false).cat
	colsI := []prql.Column{{Name: "x", Type: prql.TypeInt}}
	colsF := []prql.Column{{Name: "x", Type: prql.TypeFloat}}
	litI := func(n int64) prql.Expr { return &prql.Literal{Value: n, Type: prql.TypeInt} }
	litF := func(f float64) prql.Expr { return &prql.Literal{Value: f, Type: prql.TypeFloat} }
	litN := func() prql.Expr { return &prql.Literal{Value: nil, Type: prql.TypeNull} }

	leftRows := [][]prql.Expr{
		{litI(1)},
		{litI(1)},
		{litI(1)},
		{litI(2)},
		{litN()},
		{litN()},
	}
	rightRows := [][]prql.Expr{
		{litF(1.0)},
		{litF(1.0)},
		{litF(3.0)},
		{litN()},
	}

	// Remove: [1,1,1,2,NULL,NULL] EXCEPT ALL [1.0,1.0,3.0,NULL] -> [1.0, 2.0, NULL]
	pRem := &prql.Pipeline{
		Relation: &prql.Relation{Columns: colsI, Rows: leftRows},
		Columns:  colsF,
		Transforms: []prql.Transform{
			&prql.SetOp{
				Kind: "remove",
				Relation: &prql.Pipeline{
					Relation: &prql.Relation{Columns: colsF, Rows: rightRows},
					Columns:  colsF,
				},
			},
		},
	}
	remRows, _ := runPipeline(t, pRem, cat, nil, nil)
	if len(remRows) != 3 {
		t.Fatalf("remove rows = %+v, want 3 rows [1, 2, NULL]", remRows)
	}

	// Intersect: [1,1,1,2,NULL,NULL] INTERSECT ALL [1.0,1.0,3.0,NULL] -> [1.0, 1.0, NULL]
	pInt := &prql.Pipeline{
		Relation: &prql.Relation{Columns: colsI, Rows: leftRows},
		Columns:  colsF,
		Transforms: []prql.Transform{
			&prql.SetOp{
				Kind: "intersect",
				Relation: &prql.Pipeline{
					Relation: &prql.Relation{Columns: colsF, Rows: rightRows},
					Columns:  colsF,
				},
			},
		},
	}
	intRows, _ := runPipeline(t, pInt, cat, nil, nil)
	if len(intRows) != 3 {
		t.Fatalf("intersect rows = %+v, want 3 rows [1, 1, NULL]", intRows)
	}

	// -0.0 == +0.0 and NaN == NaN multiset matching.
	negZero := math.Copysign(0, -1)
	nanVal := math.NaN()
	pFloat := &prql.Pipeline{
		Relation: &prql.Relation{
			Columns: colsF,
			Rows:    [][]prql.Expr{{litF(negZero)}, {litF(nanVal)}, {litF(nanVal)}},
		},
		Columns: colsF,
		Transforms: []prql.Transform{
			&prql.SetOp{
				Kind: "remove",
				Relation: &prql.Pipeline{
					Relation: &prql.Relation{
						Columns: colsF,
						Rows:    [][]prql.Expr{{litF(+0.0)}, {litF(nanVal)}},
					},
					Columns: colsF,
				},
			},
		},
	}
	fRows, _ := runPipeline(t, pFloat, cat, nil, nil)
	if len(fRows) != 1 || !math.IsNaN(fRows[0][0].Float64()) {
		t.Fatalf("-0.0/NaN remove rows = %+v, want [NaN]", fRows)
	}
}

func TestExecWinSetOp_WorkMemCloseRebindAndRace(t *testing.T) {
	db := buildExecTestDB(t, 64*4096, 200, false)
	pr := openReadTx(t, db.pager)

	// 1. WorkMem exhaustion releases 100% on Window, Remove, Intersect.
	queries := []string{
		`from users | sort { id } | derive { rn = row_number, s = sum age }`,
		`from users | select { id, bio } | remove (from users | select { id, bio })`,
		`from users | select { id, bio } | intersect (from users | select { id, bio })`,
	}
	for _, q := range queries {
		p, err := prql.CompileQuery(q, db.cat)
		if err != nil {
			t.Fatalf("CompileQuery(%q): %v", q, err)
		}
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("Build(%q): %v", q, err)
		}
		mem := exec.NewMemoryAccount(8192, nil)
		op, err := cp.NewExecution(&exec.ExecContext{PageReader: pr, Catalog: db.cat, Mem: mem})
		if err != nil {
			t.Fatalf("NewExecution(%q): %v", q, err)
		}
		if err := op.Open(t.Context()); err != nil {
			t.Fatalf("Open(%q): %v", q, err)
		}
		for {
			_, err = op.Next(t.Context())
			if err != nil {
				break
			}
		}
		if !errors.Is(err, exec.ErrMemoryLimitExceeded) {
			t.Fatalf("%q: Next err = %v, want ErrMemoryLimitExceeded", q, err)
		}
		if err := op.Close(); err != nil {
			t.Fatalf("Close(%q): %v", q, err)
		}
		if mem.Used() != 0 {
			t.Fatalf("%q: Mem.Used() = %d after OOM+Close, want 0", q, mem.Used())
		}
	}

	// 2. Rebind with $param and concurrent -race shared *CompiledPlan.
	pParam, err := prql.CompileQuery(
		`from users | filter id <= $1 | group { org_id } (sort { id } | derive { rn = row_number })`,
		db.cat,
	)
	if err != nil {
		t.Fatalf("CompileQuery param: %v", err)
	}
	physP, err := plan.OptimizeQuery(pParam, plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}})
	if err != nil {
		t.Fatalf("OptimizeQuery param: %v", err)
	}
	cpP, err := exec.Build(physP)
	if err != nil {
		t.Fatalf("Build param: %v", err)
	}

	// Rebind test.
	memR := exec.NewMemoryAccount(4<<20, nil)
	opR, err := cpP.NewExecution(&exec.ExecContext{
		PageReader: pr,
		Catalog:    db.cat,
		Mem:        memR,
		Params:     exec.Params{record.IntValue(10)},
	})
	if err != nil {
		t.Fatalf("NewExecution rebind: %v", err)
	}
	rows1 := collectAllRows(t, opR)
	if len(rows1) != 10 {
		t.Fatalf("run 1 rows = %d, want 10", len(rows1))
	}
	if err := opR.Rebind(exec.Params{record.IntValue(25)}); err != nil {
		t.Fatalf("Rebind: %v", err)
	}
	rows2 := collectAllRows(t, opR)
	if len(rows2) != 25 {
		t.Fatalf("run 2 rows = %d, want 25", len(rows2))
	}
	if memR.Used() != 0 {
		t.Fatalf("Mem.Used() = %d after Rebind, want 0", memR.Used())
	}

	// Concurrent -race shared *CompiledPlan across 4 goroutines (each with its own ReadTx).
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for g := range 4 {
		wg.Add(1)
		go func(limit int64) {
			defer wg.Done()
			rtx, err := db.pager.BeginRead()
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = rtx.Close() }()
			mem := exec.NewMemoryAccount(4<<20, nil)
			op, err := cpP.NewExecution(&exec.ExecContext{
				PageReader: rtx,
				Catalog:    db.cat,
				Mem:        mem,
				Params:     exec.Params{record.IntValue(limit)},
			})
			if err != nil {
				errs <- err
				return
			}
			if err := op.Open(context.Background()); err != nil {
				errs <- err
				return
			}
			count := 0
			for {
				ch, err := op.Next(context.Background())
				if err != nil {
					errs <- err
					_ = op.Close()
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
			if int64(count) != limit {
				errs <- fmt.Errorf("got %d rows, want %d", count, limit)
				return
			}
			if mem.Used() != 0 {
				errs <- fmt.Errorf("leaked %d bytes", mem.Used())
			}
		}(int64(20 + g*10))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent execution failed: %v", err)
		}
	}

	// 3. Early Close after 1st chunk releases 100% of memory for Window, Append, Remove, Intersect.
	dbBig := buildExecTestDB(t, 64*4096, 1200, false)
	prBig := openReadTx(t, dbBig.pager)
	for _, q := range []string{
		`from users | sort { id } | derive { rn = row_number }`,
		`from users | select { id } | append (from users | select { id })`,
		`from users | select { id } | remove (from users | filter id <= 10 | select { id })`,
		`from users | select { id } | intersect (from users | select { id })`,
	} {
		p, err := prql.CompileQuery(q, dbBig.cat)
		if err != nil {
			t.Fatalf("CompileQuery(%q): %v", q, err)
		}
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: dbBig.cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("Build(%q): %v", q, err)
		}
		mem := exec.NewMemoryAccount(16<<20, nil)
		op, err := cp.NewExecution(&exec.ExecContext{PageReader: prBig, Catalog: dbBig.cat, Mem: mem})
		if err != nil {
			t.Fatalf("NewExecution(%q): %v", q, err)
		}
		if err := op.Open(t.Context()); err != nil {
			t.Fatalf("Open(%q): %v", q, err)
		}
		ch, err := op.Next(t.Context())
		if err != nil || ch == nil || ch.LogicalLen() == 0 {
			t.Fatalf("%q: first Next = (%v, %v)", q, ch, err)
		}
		if err := op.Close(); err != nil {
			t.Fatalf("Close(%q): %v", q, err)
		}
		if mem.Used() != 0 {
			t.Fatalf("%q: Mem.Used() = %d after early Close, want 0", q, mem.Used())
		}
	}

	// 4. End-to-end PRQL expanding, rolling, rank, and 0-col count over Window and Append.
	for _, tc := range []struct {
		query string
		want  int64
	}{
		{`from users | derive { rn = row_number } | aggregate { n = count }`, 1200},
		{`from users | select { id } | append (from users | select { id }) | aggregate { n = count }`, 2400},
	} {
		p, err := prql.CompileQuery(tc.query, dbBig.cat)
		if err != nil {
			t.Fatalf("CompileQuery(%q): %v", tc.query, err)
		}
		rows, _ := runPipeline(t, p, dbBig.cat, prBig, nil)
		if len(rows) != 1 || rows[0][0].Int64() != tc.want {
			t.Fatalf("%q: rows = %+v, want [[%d]]", tc.query, rows, tc.want)
		}
	}

	// 5. Rebind + Explain/Children/Stats on Append, Remove, Intersect.
	for _, opName := range []string{"append", "remove", "intersect"} {
		p, err := prql.CompileQuery(
			`from users | filter id <= $1 | select { id } | `+opName+` (from users | filter id <= 5 | select { id })`,
			dbBig.cat,
		)
		if err != nil {
			t.Fatalf("CompileQuery(%s): %v", opName, err)
		}
		phys, err := plan.OptimizeQuery(p, plan.OptimizeOptions{Catalog: dbBig.cat, Folder: execPlanFolder{}})
		if err != nil {
			t.Fatalf("OptimizeQuery(%s): %v", opName, err)
		}
		cp, err := exec.Build(phys)
		if err != nil {
			t.Fatalf("Build(%s): %v", opName, err)
		}
		op, err := cp.NewExecution(&exec.ExecContext{
			PageReader: prBig,
			Catalog:    dbBig.cat,
			Params:     exec.Params{record.IntValue(8)},
		})
		if err != nil {
			t.Fatalf("NewExecution(%s): %v", opName, err)
		}
		if len(op.Children()) != 2 {
			t.Fatalf("%s Children() = %d, want 2", opName, len(op.Children()))
		}
		r1 := collectAllRows(t, op)
		if err := op.Rebind(exec.Params{record.IntValue(3)}); err != nil {
			t.Fatalf("Rebind(%s): %v", opName, err)
		}
		r2 := collectAllRows(t, op)
		_ = op.Explain().Format(true)
		_ = op.Stats()
		if len(r1) == len(r2) && opName != "intersect" {
			t.Fatalf("%s rebind did not change row count (%d vs %d)", opName, len(r1), len(r2))
		}
	}
}
