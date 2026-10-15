package exec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
)

// Tests dot-notation resolution end to end: nested composite field access in a
// filter and projection, resolved by sema to durable field IDs and evaluated
// against materialized composite values.

func TestPipelineDotNotationEndToEnd(t *testing.T) {
	cat := catalog.NewCatalog()
	addrType, err := cat.AddCompositeType("address", []catalog.ColumnDef{
		{Name: "street", TypeID: encoding.TypeVarchar},
		{Name: "city", TypeID: encoding.TypeVarchar},
		{Name: "zip", TypeID: encoding.TypeInt},
	})
	if err != nil {
		t.Fatalf("AddCompositeType address: %v", err)
	}
	profileType, err := cat.AddCompositeType("profile", []catalog.ColumnDef{
		{Name: "address", TypeID: addrType.TypeID},
		{Name: "score", TypeID: encoding.TypeDouble},
	})
	if err != nil {
		t.Fatalf("AddCompositeType profile: %v", err)
	}

	mkProfile := func(city string, zip int64, score float64) *composite.Record {
		return &composite.Record{
			TypeID: profileType.TypeID,
			Fields: map[catalog.FieldID]any{
				profileType.Fields[0].ID: &composite.Record{
					TypeID: addrType.TypeID,
					Fields: map[catalog.FieldID]any{
						addrType.Fields[1].ID: city,
						addrType.Fields[2].ID: zip,
					},
				},
				profileType.Fields[1].ID: score,
			},
		}
	}

	// Nested composites are held in memory rather than serialized: the physical
	// encoder flattens a single composite level, so a composite-of-composite is
	// exercised through a virtual table.
	tbl := table.NewVirtualTable(
		[]string{"id", "profile"},
		[][]any{
			{int64(1), mkProfile("Austin", 78701, 95.0)},
			{int64(2), mkProfile("Denver", 80202, 80.0)},
			{int64(3), mkProfile("Austin", 78702, 70.0)},
		},
	)
	tbl.SetColumnMeta([]table.ColumnMeta{
		{Name: "id", TypeID: encoding.TypeInt},
		{Name: "profile", TypeID: profileType.TypeID, CompositeFields: profileType.Fields},
	})
	provider := &MockTableProvider{tables: map[string]*table.Table{"users": tbl}}

	input := `
from users
filter profile.address.city == "Austin" && profile.score >= 80.0
select { id, profile.address.zip }
`
	plan := mustPlan(t, input, provider, cat, nil)

	ctx := context.Background()
	if err := plan.Init(ctx); err != nil {
		t.Fatalf("init error: %v", err)
	}
	defer func() { _ = plan.Close() }()

	var results []*Tuple
	for {
		tuple, err := plan.Next(ctx)
		if errors.Is(err, io.EOF) || tuple == nil {
			break
		}
		if err != nil {
			t.Fatalf("next error: %v", err)
		}
		results = append(results, tuple)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Values[0] != int64(1) || results[0].Values[1] != int64(78701) {
		t.Errorf("unexpected tuple values: %v", results[0].Values)
	}
}
