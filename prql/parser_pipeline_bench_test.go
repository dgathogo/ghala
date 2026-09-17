package prql

import "testing"

func BenchmarkParsePipelineSimple(b *testing.B) {
	input := `from users | filter status == "active" | select { id, name } | take 10`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParsePipelineComplex(b *testing.B) {
	input := `
from orders
filter total > 100.0 and status != "canceled"
derive { discounted = total * 0.9, tax = total * 0.08 }
sort { id, -created_at }
take 20
`
	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		_, err := ParsePipeline(input)
		if err != nil {
			b.Fatal(err)
		}
	}
}
