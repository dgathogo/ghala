package plan_test

import (
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/page"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
)

func buildCoveringAndElisionCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddEnum(catalog.EnumDef{
		ID:   1,
		Name: "Region",
		Members: []prql.EnumMember{
			{Name: "us", Value: 1},
			{Name: "eu", Value: 2},
		},
	}); err != nil {
		t.Fatalf("AddEnum: %v", err)
	}
	if err := b.AddTable(catalog.TableDef{
		Name:        "stations",
		RootPageID:  page.ID(2),
		ClusteredPK: false,
		PKColumns:   []string{"stationuuid"},
		Columns: []catalog.ColumnDef{
			{Name: "stationuuid", Type: prql.TypeText, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: false},
			{Name: "country", Type: prql.TypeText, Nullable: true},
			{Name: "clickcount", Type: prql.TypeInt, Nullable: true},
			{Name: "votes", Type: prql.TypeInt, Nullable: true},
			{Name: "score", Type: prql.TypeFloat, Nullable: true},
			{Name: "region", Type: prql.TypeEnum, TypeName: "Region", EnumID: 1, Nullable: false},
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
			Name:       "idx_stations_country",
			TableName:  "stations",
			RootPageID: page.ID(4),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "country"}},
		},
		{
			Name:       "idx_stations_country_cov",
			TableName:  "stations",
			RootPageID: page.ID(5),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "country"}},
			Include:    []string{"stationuuid"},
		},
		{
			Name:       "idx_stations_cc",
			TableName:  "stations",
			RootPageID: page.ID(6),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "clickcount"}},
		},
		{
			Name:       "idx_stations_score",
			TableName:  "stations",
			RootPageID: page.ID(7),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
		},
		{
			Name:       "idx_stations_region",
			TableName:  "stations",
			RootPageID: page.ID(8),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "region"}},
		},
		{
			Name:       "idx_stations_lower_name",
			TableName:  "stations",
			RootPageID: page.ID(9),
			Keys: []catalog.IndexKeyDef{{
				Expr: &prql.Call{
					Func: "text.lower",
					Args: []prql.CallArg{{Value: &prql.ColumnRef{Index: 1, Name: "name", Type: prql.TypeText}}},
					Type: prql.TypeText,
				},
				ExprText: "text.lower name",
			}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "items",
		RootPageID:  page.ID(10),
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "score", Type: prql.TypeInt, Nullable: false},
			{Name: "val", Type: prql.TypeFloat, Nullable: false},
			{Name: "label", Type: prql.TypeText, Nullable: false},
		},
	}); err != nil {
		t.Fatalf("AddTable items: %v", err)
	}
	for _, idx := range []catalog.IndexDef{
		{
			Name:       "idx_items_score",
			TableName:  "items",
			RootPageID: page.ID(11),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "score"}},
		},
		{
			Name:       "idx_items_val",
			TableName:  "items",
			RootPageID: page.ID(12),
			Keys:       []catalog.IndexKeyDef{{ColumnName: "val"}},
		},
	} {
		if err := b.AddIndex(idx); err != nil {
			t.Fatalf("AddIndex %s: %v", idx.Name, err)
		}
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return cat
}

func TestPlan_CoveringExpansionAndSafeFilterElision(t *testing.T) {
	cat := buildCoveringAndElisionCatalog(t)
	opt := func(q string) *plan.PhysicalPlan {
		t.Helper()
		p, err := plan.OptimizeQuery(
			compilePipeline(t, cat, q),
			plan.OptimizeOptions{Catalog: cat, Folder: execFolder{}},
		)
		if err != nil {
			t.Fatalf("OptimizeQuery(%q): %v", q, err)
		}
		return p
	}

	t.Run("unbounded group count chooses covering IndexOnlyScan", func(t *testing.T) {
		p := opt(`from stations | group { country } (aggregate { n = count })`)
		is, ok := findNode[*plan.PhysicalIndexScan](p.Root)
		if !ok || !is.IndexOnly || is.Index == nil ||
			!strings.HasPrefix(is.Index.Name, "idx_stations_country") {
			t.Fatalf("expected IndexOnlyScan on idx_stations_country*, got:\n%s", p.Explain())
		}
	})

	t.Run("unbounded count_distinct PK chooses IndexOnlyScan", func(t *testing.T) {
		p := opt(`from stations | aggregate { n = count_distinct stationuuid }`)
		is, ok := findNode[*plan.PhysicalIndexScan](p.Root)
		if !ok || !is.IndexOnly || is.Index == nil || is.Index.Name != "pk_stations" {
			t.Fatalf("expected IndexOnlyScan on pk_stations, got:\n%s", p.Explain())
		}
	})

	t.Run("narrowest covering index wins for zero-column count(*)", func(t *testing.T) {
		p := opt(`from stations | aggregate { n = count }`)
		is, ok := findNode[*plan.PhysicalIndexScan](p.Root)
		if !ok || !is.IndexOnly || is.Index == nil {
			t.Fatalf("expected IndexOnlyScan for count(*), got:\n%s", p.Explain())
		}
		// 1-col indexes have narrowness score > 2-col idx_stations_country_cov; alphabetical tie picks idx_stations_cc.
		if len(is.Index.Keys)+len(is.Index.Include) != 1 || is.Index.Name != "idx_stations_cc" {
			t.Fatalf("expected narrowest 1-col covering index idx_stations_cc, got %s:\n%s",
				is.Index.Name, p.Explain())
		}
	})

	t.Run("unbounded float scan without INCLUDE stays non-covering TableScan or IndexScan", func(t *testing.T) {
		p := opt(`from stations | select { score }`)
		if is, ok := findNode[*plan.PhysicalIndexScan](p.Root); ok && is.IndexOnly {
			t.Fatalf("float key without INCLUDE must NOT be IndexOnlyScan:\n%s", p.Explain())
		}
	})

	t.Run("bounded scan beats unbounded covering scan", func(t *testing.T) {
		p2 := opt(`from stations | filter clickcount > 100 | select { clickcount, votes }`)
		is2, ok := findNode[*plan.PhysicalIndexScan](p2.Root)
		if !ok || is2.Index.Name != "idx_stations_cc" || is2.IndexOnly {
			t.Fatalf("expected bounded non-covering idx_stations_cc over unbounded covering scan:\n%s", p2.Explain())
		}
	})

	t.Run("safe param Filter elision on IndexOnlyScan propagates LimitHint", func(t *testing.T) {
		p1 := opt(`from stations | filter country == $1 | select { stationuuid } | take 20`)
		if _, hasFlt := findNode[*plan.PhysicalFilter](p1.Root); hasFlt {
			t.Fatalf("expected PhysicalFilter elided on single country == $1:\n%s", p1.Explain())
		}
		is1, ok := findNode[*plan.PhysicalIndexScan](p1.Root)
		if !ok || !is1.IndexOnly || is1.Index.Name != "idx_stations_country_cov" {
			t.Fatalf("expected IndexOnlyScan on idx_stations_country_cov, got:\n%s", p1.Explain())
		}
		if is1.LimitHint != 20 {
			t.Fatalf("expected LimitHint=20 after Filter elision, got %d:\n%s", is1.LimitHint, p1.Explain())
		}

		p2 := opt(`from items | filter score >= $1 && score <= $2 | take 25 | select { id, score }`)
		if _, hasFlt := findNode[*plan.PhysicalFilter](p2.Root); hasFlt {
			t.Fatalf("expected PhysicalFilter elided on score >= $1 && score <= $2:\n%s", p2.Explain())
		}
		is2, ok := findNode[*plan.PhysicalIndexScan](p2.Root)
		if !ok || !is2.IndexOnly || is2.LimitHint != 25 {
			t.Fatalf("expected IndexOnlyScan with LimitHint=25, got:\n%s", p2.Explain())
		}

		p3 := opt(`from items | filter id == $1 | select { label }`)
		if _, hasFlt := findNode[*plan.PhysicalFilter](p3.Root); hasFlt {
			t.Fatalf("expected PhysicalFilter elided on clustered PK id == $1:\n%s", p3.Explain())
		}
	})

	t.Run("unsafe parameterized filters MUST keep PhysicalFilter", func(t *testing.T) {
		unsafeQueries := []struct {
			name string
			q    string
		}{
			{"dup_eq_same_col", `from stations | filter country == $1 && country == $2 | select { stationuuid }`},
			{"dup_range_same_side", `from items | filter score >= $1 && score >= $2 | select { id }`},
			{"mixed_param_and_static", `from items | filter id == $1 && id >= 5 | select { id }`},
			{"float_param_range", `from items | filter val >= $1 && val <= $2 | select { id }`},
			{"expr_index_param", `from stations | filter (text.lower name) == $1 | select { stationuuid }`},
			{"std_in_param", `from items | filter (id | in 10..$1) | select { id }`},
			{"enum_param", `from stations | filter region == $1 | select { stationuuid }`},
		}
		for _, tc := range unsafeQueries {
			t.Run(tc.name, func(t *testing.T) {
				p := opt(tc.q)
				if _, ok := findNode[*plan.PhysicalFilter](p.Root); !ok {
					t.Fatalf("expected PhysicalFilter retained for %s:\n%s", tc.name, p.Explain())
				}
			})
		}
	})

	t.Run("Unordered flag set only on sortless forward IndexScan", func(t *testing.T) {
		pUnordered := opt(`from items | filter score >= $1 && score <= $2 | select { id, score }`)
		isUnord, ok := findNode[*plan.PhysicalIndexScan](pUnordered.Root)
		if !ok || !isUnord.Unordered {
			t.Fatalf("expected Unordered=true on sortless IndexScan, got:\n%s", pUnordered.Explain())
		}

		pSorted := opt(`from items | filter score >= $1 | sort { score } | select { id, score }`)
		isSorted, ok := findNode[*plan.PhysicalIndexScan](pSorted.Root)
		if !ok || isSorted.Unordered {
			t.Fatalf("expected Unordered=false on sort-eliminated IndexScan, got:\n%s", pSorted.Explain())
		}

		pRev := opt(`from items | filter score >= $1 | sort { -score } | select { id, score }`)
		isRev, ok := findNode[*plan.PhysicalIndexScan](pRev.Root)
		if !ok || !isRev.Reverse || isRev.Unordered {
			t.Fatalf("expected Reverse=true, Unordered=false, got:\n%s", pRev.Explain())
		}
	})
}
