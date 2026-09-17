package exec

import "testing"

func BenchmarkResolveFieldFlat(b *testing.B) {
	schema := []string{"id", "address.city", "address.zip"}
	tuple := &Tuple{
		Values: []any{int64(1), "San Francisco", int64(94105)},
	}

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, _ = ResolveField(tuple, schema, "address.city")
	}
}

func BenchmarkResolveFieldNested(b *testing.B) {
	schema := []string{"id", "profile"}
	tuple := &Tuple{
		Values: []any{
			int64(1),
			UserProfile{
				Address: Address{
					Street: "Market St",
					City:   "Austin",
					Zip:    78701,
				},
				Score: 99.0,
			},
		},
	}

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, _ = ResolveField(tuple, schema, "profile.address.city")
	}
}
