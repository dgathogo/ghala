package exec

import (
	"context"
	"testing"

	"zenithdb/catalog"
	"zenithdb/prql"
)

func BenchmarkInfoSchemaTables(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: catalog.TypeInt, IsNullable: false},
	})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.tables | filter table_type == "BASE TABLE" | select { table_name }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}

func BenchmarkInfoSchemaColumns(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddTable("users", 10, []catalog.ColumnDef{
		{Name: "id", TypeID: catalog.TypeInt, IsNullable: false},
		{Name: "name", TypeID: catalog.TypeVarchar, IsNullable: false},
	})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.columns | filter table_name == "users" | select { column_name, data_type }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}

func BenchmarkInfoSchemaEnums(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddEnumType("UserRole", []string{"admin", "member", "guest"})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.enums | filter enum_name == "UserRole" | select { value_string }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}

func BenchmarkInfoSchemaAttributes(b *testing.B) {
	cat := catalog.NewCatalog()
	_, _ = cat.AddCompositeType("Address", []catalog.ColumnDef{
		{Name: "street", TypeID: catalog.TypeVarchar, IsNullable: false},
		{Name: "zip", TypeID: catalog.TypeInt, IsNullable: false},
	})
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.attributes | filter udt_name == "Address" | select { attribute_name, data_type }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}

func BenchmarkInfoSchemaTelemetry(b *testing.B) {
	cat := catalog.NewCatalog()
	provider := NewCatalogTableProvider(cat)
	input := `from information_schema.telemetry | filter metric_name == "pages_read_total" | select { value }`
	stmt, err := prql.ParsePipeline(input)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		plan, err := BuildPlan(stmt, provider, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := plan.Init(ctx); err != nil {
			b.Fatal(err)
		}
		for {
			tup, err := plan.Next(ctx)
			if err != nil || tup == nil {
				break
			}
		}
		_ = plan.Close()
	}
}
