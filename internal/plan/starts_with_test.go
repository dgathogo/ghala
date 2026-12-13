package plan_test

import (
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
)

func buildStartsWithCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "stations",
		RootPageID:  page.ID(2),
		ClusteredPK: false,
		PKColumns:   []string{"stationuuid"},
		Columns: []catalog.ColumnDef{
			{Name: "stationuuid", Type: prql.TypeText, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: true},
			{Name: "country", Type: prql.TypeText, Nullable: false},
			{Name: "votes", Type: prql.TypeInt, Nullable: false},
			{Name: "meta", Type: prql.TypeJSON, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable stations: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:        "pk_stations",
			TableName:   "stations",
			RootPageID:  page.ID(3),
			Unique:      true,
			IsPKBacking: true,
			Keys:        []catalog.IndexKeyDef{{ColumnName: "stationuuid"}},
		},
		{
			Name:       "idx_stations_name",
			TableName:  "stations",
			RootPageID: page.ID(4),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "name"}},
			Include:    []string{"stationuuid"},
		},
		{
			Name:       "idx_stations_country_name",
			TableName:  "stations",
			RootPageID: page.ID(5),
			Keys: []catalog.IndexKeyDef{
				{ColumnName: "country"},
				{ColumnName: "name"},
			},
			Include: []string{"stationuuid"},
		},
		{
			Name:       "idx_stations_lower_name",
			TableName:  "stations",
			RootPageID: page.ID(6),
			Keys: []catalog.IndexKeyDef{{
				Expr: &prql.Call{
					Func: "std.text.lower",
					Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText}}},
					Type: prql.TypeText,
				},
				ExprText: "text.lower name",
			}},
		},
		{
			Name:       "idx_stations_meta_tag",
			TableName:  "stations",
			RootPageID: page.ID(7),
			Keys: []catalog.IndexKeyDef{{
				Expr: &prql.Call{
					Func: "std.json.get",
					Args: []prql.CallArg{
						{Value: &prql.ColumnRef{Index: 4, Name: "meta", Type: prql.TypeJSON}},
						{Value: &prql.Literal{Type: prql.TypeText, Value: "$.tag"}},
					},
					Type: prql.TypeUnknown,
				},
				ExprText: `json.get meta "$.tag"`,
			}},
		},
		{
			Name:       "idx_stations_votes",
			TableName:  "stations",
			RootPageID: page.ID(8),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "votes"}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build catalog: %v", err)
	}
	return cat
}

func TestStartsWith_PlanLowering(t *testing.T) {
	cat := buildStartsWithCatalog(t)
	tblCols, err := cat.Schema("stations")
	if err != nil {
		t.Fatal(err)
	}
	opts := plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}}
	opt := func(q string) *plan.PhysicalPlan {
		t.Helper()
		p, err := plan.OptimizeQuery(compilePipeline(t, cat, q), opts)
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		return p
	}
	optPipe := func(p *prql.Pipeline) *plan.PhysicalPlan {
		t.Helper()
		phys, err := plan.OptimizeQuery(p, opts)
		if err != nil {
			t.Fatalf("OptimizeQuery(ast): %v", err)
		}
		return phys
	}
	pipeWithCall := func(prefix, target prql.Expr) *prql.Pipeline {
		return &prql.Pipeline{
			Source:  "stations",
			Columns: tblCols,
			Transforms: []prql.Transform{
				&prql.Filter{
					Predicate: &prql.Call{
						Func: "std.text.starts_with",
						Args: []prql.CallArg{{Value: prefix}, {Value: target}},
						Type: prql.TypeBool,
					},
				},
				&prql.Select{
					Fields: []prql.Expr{&prql.ColumnRef{Index: 0, Name: "stationuuid", Type: prql.TypeText}},
					Names:  []string{"stationuuid"},
				},
			},
		}
	}

	t.Run("ascii prefix lowers to half-open IndexScan and elides Filter", func(t *testing.T) {
		p := opt(`from stations | filter (text.starts_with "Station 1" name) | select { stationuuid, name }`)
		if _, hasFlt := findNode[*plan.PhysicalFilter](p.Root); hasFlt {
			t.Fatalf("expected PhysicalFilter elided, got:\n%s", p.Explain())
		}
		is, ok := findNode[*plan.PhysicalIndexScan](p.Root)
		if !ok || is.Index == nil || is.Index.Name != "idx_stations_name" || len(is.KeyBounds) != 1 {
			t.Fatalf("expected IndexScan on idx_stations_name with 1 bound, got:\n%s", p.Explain())
		}
		kr := is.KeyBounds[0]
		if !kr.Lower.IsSet || !kr.Lower.Inclusive || kr.Lower.Value.Text() != "Station 1" {
			t.Fatalf("lower = %+v, want >= \"Station 1\"", kr.Lower)
		}
		if !kr.Upper.IsSet || kr.Upper.Inclusive || kr.Upper.Value.Text() != "Station 2" {
			t.Fatalf("upper = %+v, want < \"Station 2\"", kr.Upper)
		}
	})

	t.Run("UTF-8 boundary increments and NUL byte", func(t *testing.T) {
		cases := []struct {
			name      string
			prefix    string
			wantUpper string
		}{
			{"ascii_to_2byte", "a\x7f", "a\u0080"},
			{"2byte_to_3byte", "a\u07ff", "a\u0800"},
			{"skip_surrogates", "a\ud7ff", "a\ue000"},
			{"3byte_to_4byte", "a\uffff", "a\U00010000"},
			{"carry_from_max_rune", "a\U0010ffff", "b"},
			{"nul_byte", "a\x00", "a\x01"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pipe := pipeWithCall(
					&prql.Literal{Type: prql.TypeText, Value: tc.prefix},
					&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				)
				p := optPipe(pipe)
				if _, hasFlt := findNode[*plan.PhysicalFilter](p.Root); hasFlt {
					t.Fatalf("expected PhysicalFilter elided for %s:\n%s", tc.name, p.Explain())
				}
				is, ok := findNode[*plan.PhysicalIndexScan](p.Root)
				if !ok || is.Index == nil || is.Index.Name != "idx_stations_name" || len(is.KeyBounds) != 1 {
					t.Fatalf("expected IndexScan for %s:\n%s", tc.name, p.Explain())
				}
				kr := is.KeyBounds[0]
				if !kr.Lower.IsSet || !kr.Lower.Inclusive || kr.Lower.Value.Text() != tc.prefix {
					t.Fatalf("lower = %q (incl=%v), want %q (incl=true)",
						kr.Lower.Value.Text(), kr.Lower.Inclusive, tc.prefix)
				}
				if !kr.Upper.IsSet || kr.Upper.Inclusive || kr.Upper.Value.Text() != tc.wantUpper {
					t.Fatalf("upper = %q (incl=%v), want %q (incl=false)",
						kr.Upper.Value.Text(), kr.Upper.Inclusive, tc.wantUpper)
				}
			})
		}
	})

	t.Run("all U+10FFFF uses lower bound and retains residual Filter", func(t *testing.T) {
		prefix := "\U0010ffff\U0010ffff"
		pipe := pipeWithCall(
			&prql.Literal{Type: prql.TypeText, Value: prefix},
			&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
		)
		p := optPipe(pipe)
		if _, hasFlt := findNode[*plan.PhysicalFilter](p.Root); !hasFlt {
			t.Fatalf("expected residual PhysicalFilter retained for all-U+10FFFF prefix:\n%s", p.Explain())
		}
		is, ok := findNode[*plan.PhysicalIndexScan](p.Root)
		if !ok || is.Index == nil || is.Index.Name != "idx_stations_name" || len(is.KeyBounds) != 1 {
			t.Fatalf("expected IndexScan on idx_stations_name:\n%s", p.Explain())
		}
		kr := is.KeyBounds[0]
		if !kr.Lower.IsSet || !kr.Lower.Inclusive || kr.Lower.Value.Text() != prefix || kr.Upper.IsSet {
			t.Fatalf("expected open [prefix, +inf), got %+v", kr)
		}
	})

	t.Run("non-lowered cases retain residual Filter and do not pick bounds", func(t *testing.T) {
		nonLowered := []struct {
			name string
			pipe *prql.Pipeline
		}{
			{
				"empty_prefix",
				pipeWithCall(
					&prql.Literal{Type: prql.TypeText, Value: ""},
					&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				),
			},
			{
				"null_prefix",
				pipeWithCall(
					&prql.Literal{Type: prql.TypeNull, Value: nil},
					&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				),
			},
			{
				"invalid_utf8",
				pipeWithCall(
					&prql.Literal{Type: prql.TypeText, Value: "a\xff"},
					&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				),
			},
			{
				"non_text_literal",
				pipeWithCall(
					&prql.Literal{Type: prql.TypeInt, Value: int64(42)},
					&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				),
			},
			{
				"non_text_column",
				pipeWithCall(
					&prql.Literal{Type: prql.TypeText, Value: "1"},
					&prql.ColumnRef{Index: 3, Name: "votes", Type: prql.TypeInt},
				),
			},
			{
				"param_prefix",
				pipeWithCall(
					&prql.Param{Index: 1, Type: prql.TypeText},
					&prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText},
				),
			},
			{
				"dynamic_json_index",
				pipeWithCall(
					&prql.Literal{Type: prql.TypeText, Value: "go"},
					&prql.Call{
						Func: "std.json.get",
						Args: []prql.CallArg{
							{Value: &prql.ColumnRef{Index: 4, Name: "meta", Type: prql.TypeJSON}},
							{Value: &prql.Literal{Type: prql.TypeText, Value: "$.tag"}},
						},
						Type: prql.TypeUnknown,
					},
				),
			},
		}
		for _, tc := range nonLowered {
			t.Run(tc.name, func(t *testing.T) {
				p := optPipe(tc.pipe)
				if _, hasFlt := findNode[*plan.PhysicalFilter](p.Root); !hasFlt {
					t.Fatalf("%s: expected PhysicalFilter retained, got:\n%s", tc.name, p.Explain())
				}
				if is, ok := findNode[*plan.PhysicalIndexScan](p.Root); ok && len(is.KeyBounds) > 0 {
					t.Fatalf("%s: expected no KeyBounds, got %+v", tc.name, is.KeyBounds)
				}
			})
		}
	})

	t.Run("expression index and composite index and mixed param orders and OR union", func(t *testing.T) {
		pExpr := opt(`from stations | filter (text.starts_with "sta" (text.lower name)) | select { stationuuid }`)
		if _, hasFlt := findNode[*plan.PhysicalFilter](pExpr.Root); hasFlt {
			t.Fatalf("expected Filter elided on expression index (text.lower name):\n%s", pExpr.Explain())
		}
		isExpr, ok := findNode[*plan.PhysicalIndexScan](pExpr.Root)
		if !ok || isExpr.Index == nil || isExpr.Index.Name != "idx_stations_lower_name" {
			t.Fatalf("expected idx_stations_lower_name, got:\n%s", pExpr.Explain())
		}

		pComp := opt(`from stations | filter country == "US" && (text.starts_with "Sta" name) | select { stationuuid }`)
		if _, hasFlt := findNode[*plan.PhysicalFilter](pComp.Root); hasFlt {
			t.Fatalf("expected Filter elided on composite index:\n%s", pComp.Explain())
		}
		isComp, ok := findNode[*plan.PhysicalIndexScan](pComp.Root)
		if !ok || isComp.Index == nil || isComp.Index.Name != "idx_stations_country_name" ||
			len(isComp.KeyBounds) != 2 {
			t.Fatalf("expected idx_stations_country_name with 2 bounds, got:\n%s", pComp.Explain())
		}

		for _, q := range []string{
			`from stations | filter (text.starts_with "Sta" name) && name == $1 | select { stationuuid }`,
			`from stations | filter name == $1 && (text.starts_with "Sta" name) | select { stationuuid }`,
		} {
			pMix := opt(q)
			if _, hasFlt := findNode[*plan.PhysicalFilter](pMix.Root); !hasFlt {
				t.Fatalf("mixed starts_with + param must keep residual Filter (%s):\n%s", q, pMix.Explain())
			}
			if _, ok := findNode[*plan.PhysicalIndexScan](pMix.Root); !ok {
				t.Fatalf("expected IndexScan for %s:\n%s", q, pMix.Explain())
			}
		}

		pOr := opt(`from stations | filter (text.starts_with "Sta" name) || country == "FR" | select { stationuuid }`)
		iu, ok := findNode[*plan.PhysicalIndexUnion](pOr.Root)
		if !ok || len(iu.Branches) != 2 {
			t.Fatalf("expected IndexUnion with 2 branches for starts_with OR:\n%s", pOr.Explain())
		}

		// Overlapping starts_with tightens bounds cleanly and elides Filter.
		pOverlap := opt(
			`from stations | filter (text.starts_with "St" name) && (text.starts_with "Sta" name) | select { stationuuid }`,
		)
		if _, hasFlt := findNode[*plan.PhysicalFilter](pOverlap.Root); hasFlt {
			t.Fatalf("expected Filter elided on overlapping starts_with:\n%s", pOverlap.Explain())
		}
		isOverlap, ok := findNode[*plan.PhysicalIndexScan](pOverlap.Root)
		if !ok || isOverlap.KeyBounds[0].Lower.Value.Text() != "Sta" ||
			isOverlap.KeyBounds[0].Upper.Value.Text() != "Stb" {
			t.Fatalf("expected tightened bounds [Sta, Stb), got %+v", isOverlap.KeyBounds)
		}

		// Contradictory starts_with + equality preserves safe evaluation without Filter elision.
		pEmpty := opt(
			`from stations | filter (text.starts_with "Sta" name) && name == "Other" | select { stationuuid }`,
		)
		if _, hasEmpty := findNode[*plan.PhysicalEmpty](pEmpty.Root); !hasEmpty {
			if _, hasFlt := findNode[*plan.PhysicalFilter](pEmpty.Root); !hasFlt {
				t.Fatalf("contradictory non-empty plan must keep PhysicalFilter:\n%s", pEmpty.Explain())
			}
		}

		// starts_with combined with static equality matching prefix yields exact point lookup.
		pStaticEq := opt(
			`from stations | filter (text.starts_with "Sta" name) && name == "Station 1" | select { stationuuid }`,
		)
		if _, hasFlt := findNode[*plan.PhysicalFilter](pStaticEq.Root); hasFlt {
			t.Fatalf("expected Filter elided on starts_with + matching eq:\n%s", pStaticEq.Explain())
		}
		isStaticEq, ok := findNode[*plan.PhysicalIndexScan](pStaticEq.Root)
		if !ok || isStaticEq.KeyBounds[0].Lower.Value.Text() != "Station 1" ||
			isStaticEq.KeyBounds[0].Upper.Value.Text() != "Station 1" || !isStaticEq.KeyBounds[0].Upper.Inclusive {
			t.Fatalf("expected point bounds [Station 1, Station 1], got %+v", isStaticEq.KeyBounds)
		}
	})
}
